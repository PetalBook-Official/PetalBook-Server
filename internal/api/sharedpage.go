package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/hostname"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A page read by somebody who has the page and not its space (Core's
// docs/api.md, "Sharing one page, and links").
//
// These are the only routes that give content of a space to a person who cannot
// read it, or to nobody in particular. They are of the kind "public" in the
// table, because the space is not entered: spaces.PageAccess is asked by each,
// first (sharedGrounds). What they answer is made here and holds the page and
// nothing around it: no folder, no path, no other page's name, no header field but
// the title and the cover, no name of a person.

const (
	linkOpensPerMinute  = 120 // for one address (an IPv6 /64), right or wrong
	sharedPerMinute     = 600 // requests without a full session, for one address
	sharedFilesAtOnce   = 8   // the same, files being sent
	maxSharedLinks      = 200 // links of one page looked up for whether the reader can open them
	maxSharedFileLists  = 2000
	sharedPollSeconds   = 30
	sharedListSize      = 50
	guestPassLifetime   = 12 * time.Hour
	guestCookie         = "pb_guest"
	sharedPagePrefix    = "/api/shared"
	sharedLinkKeyMaxLen = 100
)

// guestRoutes are the routes a session that is not full (held, of a disabled
// account, of a person who has not agreed to the terms) reaches as if nobody
// were signed in, instead of being refused.
var guestRoutes = map[string]bool{
	"POST /api/links/{link}/open":                  true,
	"GET /api/shared/{space}/{id}":                 true,
	"GET /api/shared/{space}/{id}/state":           true,
	"GET /api/shared/{space}/{id}/files/{path...}": true,
}

func ofSharedPages(pattern string) bool {
	return strings.HasPrefix(pattern, sharedPagePrefix) || strings.HasPrefix(pattern, "/api/links/")
}

// sharedHeaders keep an answer out of caches and search engines, and its address
// out of the next site's logs.
func sharedHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
}

type sharedPages struct {
	openGate, readGate *ratelimit.Bucket
	passKey, codeKey   []byte

	mu      sync.Mutex
	sending map[string]int
	files   map[string]map[string]string // space/page/rev: the page's file addresses
}

func newSharedPages(opt Options, now func() time.Time) *sharedPages {
	return &sharedPages{
		openGate: ratelimit.NewBucket(maxGateKeys, linkOpensPerMinute, linkOpensPerMinute, now).OnFull(ratelimit.Overflow),
		readGate: ratelimit.NewBucket(maxGateKeys, sharedPerMinute, sharedPerMinute, now).OnFull(ratelimit.Overflow),
		passKey:  keyFor(opt, "pass of a shared page"), codeKey: keyFor(opt, "targets in a shared page"),
		sending: map[string]int{}, files: map[string]map[string]string{},
	}
}

// keyFor is a key made from the server's secret key, so that passes and codes stay
// good across a restart and on every server that shares the state; a random one (for
// this run) without it, as cursorKey.
func keyFor(opt Options, purpose string) []byte {
	if box := boxOf(opt); box != nil {
		if k, err := box.Derive(purpose); err == nil {
			return k
		}
	}
	k := make([]byte, 32)
	_, _ = rand.Read(k) // does not fail
	return k
}

// startSending counts a file being sent to an address; ok is false at the limit.
func (p *sharedPages) startSending(addr string) (done func(), ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sending[addr] >= sharedFilesAtOnce {
		return nil, false
	}
	p.sending[addr]++
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.sending[addr]--; p.sending[addr] <= 0 {
			delete(p.sending, addr)
		}
	}, true
}

func (p *sharedPages) filesOf(key string) (map[string]string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l, ok := p.files[key]
	return l, ok
}

func (p *sharedPages) keepFiles(key string, l map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.files) >= maxSharedFileLists {
		clear(p.files)
	}
	p.files[key] = l
}

// --- who is asking -----------------------------------------------------------------

// guestInstead makes the request of a session that is not full one of nobody
// signed in, and keeps the refusal it is due in c.due.
func (s *server) guestInstead(c *call) {
	p := c.p
	if p == nil {
		return
	}
	switch {
	case p.Held && p.HeldBy == auth.HoldPassword:
		c.due = func() {
			writeError(c.w, http.StatusForbidden, "password_change_required", "Choose a new password to continue.")
		}
	case p.Held:
		c.due = func() {
			writeError(c.w, http.StatusForbidden, "passkey_required", "Register a passkey to continue.")
		}
	case p.Restricted:
		c.due = func() { refuseRestricted(c.w) }
	default:
		due, err := s.auth.TermsDue(c.r.Context(), p.User.ID, "")
		switch {
		case err != nil:
			c.due = func() { s.fail(c.w, err) }
		case due != nil:
			c.due = func() { writeTermsRequired(c.w, *due) }
		default:
			return
		}
	}
	c.p = nil
}

// readerOf is who the request reads as in an organisation: a session made for one
// organisation only is nobody's in every other.
func (s *server) readerOf(c *call) spaces.Reader {
	return func(tenant string) (string, bool) {
		if c.p == nil {
			return "", false
		}
		if only := auth.ScopedTo(c.p); only != "" && only != tenant {
			return "", false
		}
		return c.p.User.ID, !s.closed(c, tenant)
	}
}

// fullSession says whether the request has a session that is its person's own.
func fullSession(c *call) bool { return c.p != nil && auth.ScopedTo(c.p) == "" }

func (s *server) tooOften(c *call, wait time.Duration) {
	c.w.Header().Set("Retry-After", retrySeconds(wait))
	writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Asking too often; wait a moment.")
}

// noSuchShared is the one answer for everything that opens nothing.
func noSuchShared(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "not_found", "There is nothing here, or it is not shared with you.")
}

// failShared answers an error of reading a shared page. Only what is the server's
// own fault is told from a page that is not there.
func (s *server) failShared(c *call, err error) {
	if errors.Is(err, spaces.ErrNotFound) || errors.Is(err, space.ErrNotFound) || errors.Is(err, store.ErrNotFound) || errors.Is(err, spaces.ErrDisabled) {
		noSuchShared(c.w)
		return
	}
	s.fail(c.w, err)
}

// --- the link ------------------------------------------------------------------------

// openPageLink is POST /api/links/{link}/open. The key is in the body and
// nowhere else; nothing here writes it anywhere.
func (s *server) openPageLink(c *call) {
	if wait, ok := s.sharedPages.openGate.Take(s.clientAddr(c.r)); !ok {
		s.tooOften(c, wait)
		return
	}
	var req struct {
		Key *string `json:"key"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Key == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Key is what follows the # in the address of the link.")
		return
	}
	if len(*req.Key) > sharedLinkKeyMaxLen {
		noSuchShared(c.w)
		return
	}
	l, err := s.spaces.OpenLink(c.r.Context(), s.readerOf(c), c.r.PathValue("link"), *req.Key)
	if errors.Is(err, spaces.ErrSignInRequired) {
		switch {
		case c.due != nil:
			c.due()
		case c.p != nil: // for one organisation only, and not this one
			e := auth.Gate{Code: auth.GateScoped}.Error()
			writeError(c.w, e.Status, e.Code, e.Msg)
		default:
			writeError(c.w, http.StatusUnauthorized, "sign_in_required", "This page is for people with an account: sign in to open it.")
		}
		return
	}
	if err != nil {
		s.failShared(c, err)
		return
	}
	if l.Guest {
		http.SetCookie(c.w, s.guestPass(l))
	}
	writeJSON(c.w, http.StatusOK, struct {
		Kind   string `json:"kind"`
		Space  string `json:"space"`
		Page   string `json:"page"`
		Access string `json:"access"`
		Guest  bool   `json:"guest"`
	}{"page", l.SpaceID, l.PageID, "read", l.Guest})
}

// A pass is what a browser without an account keeps of a link it opened: the
// link's id and an end, with a MAC over them and the page. It says that the key
// was right once; whether the link still opens the page is asked each time.
func (s *server) passMAC(spaceID, pageID, link, end string) string {
	m := hmac.New(sha256.New, s.sharedPages.passKey)
	m.Write([]byte(strings.Join([]string{spaceID, pageID, link, end}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *server) guestPass(l spaces.OpenedLink) *http.Cookie {
	end := strconv.FormatInt(s.now().Add(guestPassLifetime).Unix(), 10)
	return s.auth.PathCookie(guestCookie, l.LinkID+"."+end+"."+s.passMAC(l.SpaceID, l.PageID, l.LinkID, end),
		sharedPagePrefix+"/"+l.SpaceID+"/"+l.PageID, guestPassLifetime)
}

// passOf is the link the request holds a pass of for the page, "" for none.
func (s *server) passOf(c *call, spaceID, pageID string) string {
	for _, ck := range c.r.CookiesNamed(guestCookie) {
		parts := strings.Split(ck.Value, ".")
		if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(s.passMAC(spaceID, pageID, parts[0], parts[1]))) {
			continue
		}
		if end, err := strconv.ParseInt(parts[1], 10, 64); err == nil && s.now().Unix() < end {
			return parts[0]
		}
	}
	return ""
}

// --- the page -----------------------------------------------------------------------

// sharedGrounds is the first thing every route about a shared page asks. ok is
// false once it has answered: a limit, a page that is not for the caller, their
// organisation's proof, or the address in the space for one who can read that.
func (s *server) sharedGrounds(c *call) (g spaces.PageGrounds, ok bool) {
	if !fullSession(c) {
		if wait, ok := s.sharedPages.readGate.Take(s.clientAddr(c.r)); !ok {
			s.tooOften(c, wait)
			return g, false
		}
	}
	spaceID, id := c.r.PathValue("space"), c.r.PathValue("id")
	if !page.ValidID(spaceID) || !page.ValidID(id) {
		noSuchShared(c.w)
		return g, false
	}
	g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), s.passOf(c, spaceID, id), spaceID, id)
	if err != nil {
		s.failShared(c, err)
		return g, false
	}
	if g.Space {
		writeJSON(c.w, http.StatusOK, struct {
			Redirect string `json:"redirect"`
		}{"/s/" + spaceID + "/p/" + id})
		return g, false
	}
	if !g.Link && !g.Guest && !s.enter(c, g.Tenant) {
		return g, false
	}
	return g, true
}

type sharedPageResp struct {
	ID        string          `json:"id"`
	Space     *sharedSpaceRef `json:"space"`
	Title     string          `json:"title"`
	Body      string          `json:"body"`
	Cover     string          `json:"cover"`
	Updated   string          `json:"updated"`
	Rev       string          `json:"rev"`
	Access    string          `json:"access"`
	Guest     bool            `json:"guest"`
	OpenLinks []string        `json:"openLinks"`
}

type sharedSpaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *server) getSharedPage(c *call) {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	ctx, spaceID, id := c.r.Context(), c.r.PathValue("space"), c.r.PathValue("id")
	sp, p, release, err := s.spaces.SharedPage(ctx, g, spaceID, id)
	if err != nil {
		s.failShared(c, err)
		return
	}
	defer release()
	t, err := s.sharedText(ctx, c, sp, p, spaceID)
	if err != nil {
		s.failShared(c, err)
		return
	}
	out := sharedPageResp{ID: id, Title: p.Meta.Title(), Body: t.body, Cover: t.cover, Updated: p.Updated.UTC().Format(time.RFC3339), Rev: p.Rev,
		Access: "read", Guest: !g.Link && !(g.Org && g.Entered), OpenLinks: t.open}
	if g.Org && g.Entered {
		out.Space = &sharedSpaceRef{spaceID, sp.Name()}
	}
	writeJSON(c.w, http.StatusOK, out)
}

type sharedText struct {
	body, cover string
	open        []string
	files       map[string]string
}

// sharedText is the text of a page with nothing in it that names the rest of the
// space (export.Hider), and the files it uses by the addresses it gives them. c is
// nil when only the files are asked for.
func (s *server) sharedText(ctx context.Context, c *call, sp *space.Space, p *space.Page, spaceID string) (sharedText, error) {
	out := sharedText{open: []string{}}
	opens := map[string]bool{}
	targets := map[string]string{} // the path a link has: the page it leads to
	if c != nil && c.p != nil {
		links, err := sp.Links(p.ID)
		if err != nil {
			return out, err
		}
		who := s.readerOf(c)
		for _, l := range links {
			if l.Target == nil || l.Target.ID == "" {
				continue
			}
			t := l.Target.ID
			targets[l.Path] = t
			if _, known := opens[t]; known || len(opens) >= maxSharedLinks {
				continue
			}
			g, err := s.spaces.PageAccess(ctx, who, "", spaceID, t)
			if err != nil && !errors.Is(err, spaces.ErrNotFound) {
				return out, err
			}
			if opens[t] = g.Link || g.Org && g.Entered; opens[t] {
				out.open = append(out.open, t)
			}
		}
	}
	h := export.Hider{
		Page: func(at, _ string) string {
			if t := targets[at]; opens[t] {
				return t
			}
			return ""
		},
		File: func(rel string) bool {
			f, _, err := sp.OpenFile(rel)
			if err != nil {
				return false
			}
			f.Close()
			return true
		},
		Own: func(host string) bool { return s.hostOfApp(c, host) },
		Code: func(target string) string {
			m := hmac.New(sha256.New, s.sharedPages.codeKey)
			m.Write([]byte(spaceID + "\x00" + target))
			return hex.EncodeToString(m.Sum(nil)[:8])
		},
	}
	out.body, out.files = h.Targets(p.Body, p.Folder)
	if rel := publish.CoverRel(p.Meta); rel != "" {
		if publish.ServableAsset(rel) {
			out.cover = h.FileLink(rel)
			out.files[h.FileAddress(rel)] = rel
		}
	} else if u := strings.TrimSpace(p.Meta.Cover()); strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
		if h.Inside(u) {
			u = ""
		}
		out.cover = u
	}
	s.sharedPages.keepFiles(spaceID+"/"+p.ID+"/"+p.Rev, out.files)
	return out, nil
}

// hostOfApp says whether a host is one the app is reached on: that of
// --public-url or of the request, or an organisation's, also one that no
// organisation has now.
func (s *server) hostOfApp(c *call, host string) bool {
	host = hostname.Norm(host)
	if host == "" {
		return false
	}
	if c != nil && host == hostname.Norm(c.r.Host) || host == s.hosts.AppHost() {
		return true
	}
	if base := s.hosts.BaseHost(); base != "" && strings.HasSuffix(host, "."+base) {
		return true
	}
	_, ok := s.hosts.Resolve(host)
	return ok
}

// getSharedPageState is what a client that shows the page asks now and then.
func (s *server) getSharedPageState(c *call) {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	_, p, release, err := s.spaces.SharedPage(c.r.Context(), g, c.r.PathValue("space"), c.r.PathValue("id"))
	if err != nil {
		s.failShared(c, err)
		return
	}
	release()
	writeJSON(c.w, http.StatusOK, struct {
		Rev       string `json:"rev"`
		Access    string `json:"access"`
		PollAfter int    `json:"pollAfter"`
	}{p.Rev, "read", sharedPollSeconds})
}

// getSharedFile sends a file the page's text or cover uses; any other path is
// answered as one that is not there.
func (s *server) getSharedFile(c *call) {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	if !fullSession(c) {
		done, ok := s.sharedPages.startSending(s.clientAddr(c.r))
		if !ok {
			s.tooOften(c, time.Second)
			return
		}
		defer done()
	}
	spaceID := c.r.PathValue("space")
	sp, p, release, err := s.spaces.SharedPage(c.r.Context(), g, spaceID, c.r.PathValue("id"))
	if err != nil {
		s.failShared(c, err)
		return
	}
	defer release()
	files, ok := s.sharedPages.filesOf(spaceID + "/" + p.ID + "/" + p.Rev)
	if !ok {
		t, err := s.sharedText(c.r.Context(), nil, sp, p, spaceID)
		if err != nil {
			s.failShared(c, err)
			return
		}
		files = t.files
	}
	rel := files[c.r.PathValue("path")]
	if rel == "" || !publish.ServableAsset(rel) {
		noSuchShared(c.w)
		return
	}
	s.nameReader(c)
	err = localapi.ServeFile(pubsite.Paced(c.w), c.r, sp, rel, func(err error) {
		s.log.Warn("could not pass an attachment of a shared page through", "space", spaceID, "error", err, "cause", errors.Unwrap(err))
	})
	switch {
	case err == nil:
	case c.r.Context().Err() != nil:
		panic(http.ErrAbortHandler) // the reader left
	default:
		s.failShared(c, err)
	}
}

// --- shared with me -------------------------------------------------------------------

type sharedItemResp struct {
	Kind   string `json:"kind"`
	Space  string `json:"space"`
	Page   string `json:"page"`
	Title  string `json:"title"`
	At     string `json:"at"`
	Access string `json:"access"`
}

func (s *server) listShared(c *call) {
	at, after, ok := readPlaceCursor(c, 2)
	if !ok {
		return
	}
	ctx := c.r.Context()
	rows, err := store.ListOpened(ctx, s.opt.Store.Q(), c.user().ID, at, after[0], after[1], sharedListSize+1)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > sharedListSize {
		rows = rows[:sharedListSize]
		last := rows[sharedListSize-1]
		next = placeCursor(last.Opened, last.SpaceID, last.PageID)
	}
	items := []sharedItemResp{}
	who := s.readerOf(c)
	for _, r := range rows {
		g, err := s.spaces.PageAccess(ctx, who, "", r.SpaceID, r.PageID)
		if errors.Is(err, spaces.ErrNotFound) || err == nil && !g.Link && !g.Entered { // its title waits for the organisation's proof
			continue
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		items = append(items, sharedItemResp{"page", r.SpaceID, r.PageID, r.Title, rfc3339(time.UnixMilli(r.Opened)), "read"})
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []sharedItemResp `json:"items"`
		Next  string           `json:"next"`
	}{items, next})
}

func (s *server) leaveSharedPage(c *call) {
	if err := s.spaces.LeavePage(c.r.Context(), c.user().ID, c.r.PathValue("space"), c.r.PathValue("id")); err != nil {
		s.failShared(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// --- the page of the web app ---------------------------------------------------------------

// LinkPage is what GET /l/{link} has beside the web app's page: the headers of a
// shared page, and on an organisation's own host the way to the app's address,
// where people sign in. The browser keeps the key, which it never sends. It
// reports true when it has answered.
func (h *Handler) LinkPage(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/l/") {
		return false
	}
	sharedHeaders(w.Header())
	r, ok := h.s.hostRoute(w, r)
	if !ok {
		return true
	}
	if hostTenantOf(r.Context()) == "" || h.s.opt.PublicURL == "" {
		return false
	}
	http.Redirect(w, r, strings.TrimRight(h.s.opt.PublicURL, "/")+r.URL.EscapedPath(), http.StatusFound)
	return true
}
