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

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/publish"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/hostname"
	"petalbook.app/server/internal/perm"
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
	linkOpensPerMinute  = 120  // for one address (an IPv6 /64), right or wrong
	sharedPerMinute     = 3000 // requests without a full session, for one address
	sharedFilesAtOnce   = 8    // the same, files being sent
	maxSharedLinks      = 200  // links of one page looked up for whether the reader can open them
	maxSharedFileLists  = 2000
	sharedPollSeconds   = 30
	sharedListSize      = 50
	guestPassLifetime   = 12 * time.Hour
	guestCookie         = "pb_guest"
	sharedPagePrefix    = "/api/shared"
	sharedLinkKeyMaxLen = 100

	// Wrong passwords of a link: from one address at one link, from one address at
	// any, and at one link from anywhere.
	linkTriesWindow = 15 * time.Minute
	linkTriesPair   = 10
	linkTriesAddr   = 30
	linkTriesLink   = 100
)

// guestRoutes are the routes a session that is not full (held, of a disabled
// account, of a person who has not agreed to the terms) reaches as if nobody
// were signed in, instead of being refused.
var guestRoutes = map[string]bool{
	"POST /api/links/{link}/open":                  true,
	"GET /api/shared/{space}/{id}":                 true,
	"GET /api/shared/{space}/{id}/state":           true,
	"GET /api/shared/{space}/{id}/files/{path...}": true,
	"PUT /api/shared/{space}/{id}":                 true,
	"PUT /api/shared/{space}/{id}/draft":           true,
	"DELETE /api/shared/{space}/{id}/draft":        true,
	"POST /api/shared/{space}/{id}/commit":         true,
	"PUT /api/shared/{space}/{id}/lock":            true,
	"POST /api/shared/{space}/{id}/assets":         true,
	"POST /api/shared/{space}/{id}/guest":          true,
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
	wrongPass          *ratelimit.Lockout // wrong passwords of links
	newPeople          *ratelimit.Bucket
	newPeopleDay       *ratelimit.Bucket
	newMu              sync.Mutex // takes of both are one
	asked              *askedKeys
	budget             *linkBudget
	uploads            sharedUploads
	given              givenTargets
	passKey, codeKey   []byte

	mu      sync.Mutex
	sending map[string]int
	files   map[string]map[string]string // space/page/rev: the page's file addresses
}

func newSharedPages(opt Options, now func() time.Time) *sharedPages {
	return &sharedPages{
		openGate:  ratelimit.NewBucket(maxGateKeys, linkOpensPerMinute, linkOpensPerMinute, now).OnFull(ratelimit.Overflow),
		wrongPass: ratelimit.NewLockout(maxGateKeys, now).OnFull(ratelimit.Overflow),
		readGate:  ratelimit.NewBucket(maxGateKeys, sharedPerMinute, sharedPerMinute, now).OnFull(ratelimit.Overflow),
		newPeople: ratelimit.NewBudget(maxGateKeys, 1, time.Hour, now), newPeopleDay: ratelimit.NewBudget(maxGateKeys, 1, 24*time.Hour, now), asked: newAskedKeys(now), budget: newLinkBudget(now),
		passKey: keyFor(opt, "pass of a shared page"), codeKey: keyFor(opt, "targets in a shared page"),
		sending: map[string]int{}, files: map[string]map[string]string{},
	}
}

// tryPassword counts a try at the password of a link before it is checked, so that
// many at once are not more than the limits; right takes it back.
func (p *sharedPages) tryPassword(link, addr string) (right func(), wait time.Duration, ok bool) {
	keys := []struct {
		key string
		max int
	}{{"both " + link + " " + addr, linkTriesPair}, {"from " + addr, linkTriesAddr}, {"link " + link, linkTriesLink}}
	back := func(n int) {
		for _, k := range keys[:n] {
			p.wrongPass.Refund(k.key)
		}
	}
	for i, k := range keys {
		if wait, ok, _ := p.wrongPass.Reserve(k.key, k.max, linkTriesWindow); !ok {
			back(i)
			return nil, wait, false
		}
	}
	return func() { back(len(keys)) }, 0, true
}

// forgetTries forgets the tries at a password that is another one now.
func (p *sharedPages) forgetTries(link string) {
	p.wrongPass.ResetWhere(func(key string) bool {
		return key == "link "+link || strings.HasPrefix(key, "both "+link+" ")
	})
}

// newPeopleADay is how many hours' worth of new people a day allows.
const newPeopleADay = 4

// takeNew spends n of the caller's new people and addresses, of which there are
// limit in an hour and newPeopleADay times that in a day.
func (p *sharedPages) takeNew(user string, n, limit int) (time.Duration, bool) {
	p.newMu.Lock()
	defer p.newMu.Unlock()
	if wait, ok := p.newPeopleDay.TakeOf(user, n, newPeopleADay*limit, 24*time.Hour); !ok {
		return wait, false
	}
	wait, ok := p.newPeople.TakeOf(user, n, limit, time.Hour)
	if !ok {
		p.newPeopleDay.GiveOf(user, n, newPeopleADay*limit)
	}
	return wait, ok
}

// leftNew is how many of them takeNew would grant now.
func (p *sharedPages) leftNew(user string, limit int) int {
	p.newMu.Lock()
	defer p.newMu.Unlock()
	return min(p.newPeople.LeftOf(user, limit, time.Hour), p.newPeopleDay.LeftOf(user, newPeopleADay*limit, 24*time.Hour))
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
		Key      *string `json:"key"`
		Password string  `json:"password"`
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
	l, err := s.spaces.OpenLink(c.r.Context(), s.readerOf(c), c.r.PathValue("link"), spaces.LinkTry{Key: *req.Key,
		Pass: func(spaceID, pageID string) string {
			pass, _ := s.passOf(c, spaceID, pageID)
			return pass
		},
		Password: func(ctx context.Context, link, hash string) error { return s.linkPassword(c, link, hash, req.Password) },
	})
	var wait *linkWaitError
	switch {
	case errors.As(err, &wait):
		s.tooOften(c, wait.wait)
		return
	case errors.Is(err, spaces.ErrLinkPassword):
		writeError(c.w, http.StatusForbidden, "link_password_required", "This link needs its password.")
		return
	}
	if errors.Is(err, spaces.ErrSignInRequired) {
		switch {
		case c.due != nil:
			c.due()
		case c.p != nil: // for one organisation only, and not this one
			e := auth.Gate{Code: auth.GateScoped}.Error()
			writeError(c.w, e.Status, e.Code, e.Msg)
		default:
			writeError(c.w, http.StatusUnauthorized, "sign_in_required", "This link is for people with an account: sign in to open it.")
		}
		return
	}
	if err != nil {
		s.failShared(c, err)
		return
	}
	// edits: guests may change pages opened like this one; mayEdit: this one, as it is now.
	edits, mayEdit := false, false
	if l.Guest {
		if g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), l.Pass, l.SpaceID, l.PageID); err == nil && g.GuestEdit {
			edits = true
			if sp, p, release, err := s.spaces.SharedPage(c.r.Context(), g, l.SpaceID, l.PageID); err == nil {
				mayEdit = s.spaces.GuestMayEdit(g, sp, p)
				release()
			}
		}
		for _, ck := range s.guestPass(c, l, edits) {
			http.SetCookie(c.w, ck)
		}
	}
	kind, access := "page", "read"
	switch {
	case l.PageID == "":
		kind, access = "space", accessWord(l.Edit)
	case l.Guest:
		access = accessWord(mayEdit)
	default:
		g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), "", l.SpaceID, l.PageID)
		if err != nil {
			s.failShared(c, err)
			return
		}
		access = accessWord(g.Edit || g.Write)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Kind   string `json:"kind"`
		Space  string `json:"space"`
		Page   string `json:"page"`
		Access string `json:"access"`
		Guest  bool   `json:"guest"`
	}{kind, l.SpaceID, l.PageID, access, l.Guest})
}

type linkWaitError struct{ wait time.Duration }

func (*linkWaitError) Error() string { return "too many tries at the password of a link" }

// linkPassword checks what was typed as the password of a link. None and a wrong one
// have the same answer after the same work; only a wrong one counts.
func (s *server) linkPassword(c *call, link, hash, typed string) error {
	right := func() {}
	if typed != "" {
		var wait time.Duration
		var ok bool
		if right, wait, ok = s.sharedPages.tryPassword(link, s.clientAddr(c.r)); !ok {
			return &linkWaitError{wait}
		}
	}
	ok, err := s.auth.LinkPasswordIs(c.r.Context(), hash, typed)
	if err != nil {
		right() // it was not tried
		return err
	}
	if !ok {
		return spaces.ErrLinkPassword
	}
	right()
	return nil
}

// A pass is what a browser without an account keeps of a link it opened: the
// link's id with the state of its password (store.LinkPass), an end, and where guests may change pages a random id for what they write
// (guests.go), with a MAC over them and the page. It says that the key was right once; whether the link still opens
// the page is asked each time.
func (s *server) passMAC(spaceID, pageID string, parts ...string) string {
	m := hmac.New(sha256.New, s.sharedPages.passKey)
	m.Write([]byte(strings.Join(append([]string{spaceID, pageID}, parts...), "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// guestPass is the pass where the page is read. One with an id is given a second time where
// the link is opened, so that who opens it again is who they were; and so is that of a link
// with a password, which is not asked again meanwhile.
func (s *server) guestPass(c *call, l spaces.OpenedLink, edits bool) []*http.Cookie {
	parts := []string{l.Pass, strconv.FormatInt(s.now().Add(guestPassLifetime).Unix(), 10)}
	paths := []string{sharedPagePrefix + "/" + l.SpaceID + "/" + l.PageID}
	_, guest := s.passOf(c, l.SpaceID, l.PageID)
	if guest == "" && edits {
		guest = rand.Text()
	}
	if guest != "" {
		parts = append(parts, guest)
	}
	if guest != "" || l.Password {
		paths = append(paths, "/api/links/"+l.LinkID)
	}
	v := strings.Join(append(parts, s.passMAC(l.SpaceID, l.PageID, parts...)), ".")
	var out []*http.Cookie
	for _, path := range paths {
		out = append(out, s.auth.PathCookie(guestCookie, v, path, guestPassLifetime))
	}
	return out
}

// passOf is the pass (store.LinkPass) the request holds for the page, and the id of the guest;
// "" for none. A pass without one only reads.
func (s *server) passOf(c *call, spaceID, pageID string) (pass, guest string) {
	for _, ck := range c.r.CookiesNamed(guestCookie) {
		parts := strings.Split(ck.Value, ".")
		n := len(parts) - 1
		if n != 2 && n != 3 || !hmac.Equal([]byte(parts[n]), []byte(s.passMAC(spaceID, pageID, parts[:n]...))) {
			continue
		}
		if end, err := strconv.ParseInt(parts[1], 10, 64); err == nil && s.now().Unix() < end {
			if n == 3 {
				guest = parts[2]
			}
			return parts[0], guest
		}
	}
	return "", ""
}

// namedIn says whether the request is somebody's in the organisation of the page.
func (s *server) namedIn(c *call, g spaces.PageGrounds) bool {
	id, _ := s.readerOf(c)(g.Tenant)
	return id != ""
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
	link, guest := s.passOf(c, spaceID, id)
	g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), link, spaceID, id)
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
	if g.NeedsProof() && !s.enter(c, g.Tenant) {
		return g, false
	}
	g.GuestEdit = g.GuestEdit && guest != ""
	asOutsider(c)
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
	CanExport bool            `json:"canExport"`
	// Of somebody who may edit it (sharededit.go).
	ReadOnly   string `json:"readOnly,omitempty"`
	EditTitle  *bool  `json:"editTitle,omitempty"`
	Locked     bool   `json:"locked,omitempty"`
	StoreAfter int    `json:"storeAfter,omitempty"`
	MaxUpload  int64  `json:"maxUpload,omitempty"`
	// AttachmentTypes is what somebody who may edit may attach here.
	AttachmentTypes []string                `json:"attachmentTypes,omitempty"`
	Draft           *sharedDraftResp        `json:"draft,omitempty"`
	Committed       *localapi.CommittedResp `json:"committed,omitempty"`
	TextRev         string                  `json:"textRev,omitempty"`
	Merged          bool                    `json:"merged,omitempty"`
	// NewerFormat: the page is of a format this version does not know, and read only.
	NewerFormat bool `json:"newerFormat,omitempty"`
	// GuestEdit is for a guest: whether they may change the page (guests.go).
	GuestEdit string `json:"guestEdit,omitempty"`
}

type sharedSpaceRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (s *server) getSharedPage(c *call) {
	if s.answerInvited(c) {
		return
	}
	ctx, spaceID, id := c.r.Context(), c.r.PathValue("space"), c.r.PathValue("id")
	if fullSession(c) {
		if _, err := s.spaces.PageAccess(ctx, s.readerOf(c), "", spaceID, id); errors.Is(err, spaces.ErrNotFound) && s.answerKeptDraft(c) {
			return
		}
	}
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	sp, p, release, err := s.spaces.SharedPage(ctx, g, spaceID, id)
	if errors.Is(err, spaces.ErrNotFound) && s.answerKeptDraft(c) {
		return
	}
	if err != nil {
		s.failShared(c, err)
		return
	}
	defer release()
	out, err := s.sharedPageOf(c, g, sp, p, spaceID)
	if err != nil {
		s.failShared(c, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// keptDraft is the draft the caller has of the page of the request when that is gone
// and its sharing let them in to the end (spaces.DraftOfGonePage), nil when there is
// none. done says that a refusal was answered: their organisation's proof.
func (s *server) keptDraft(c *call) (d *drafts.Draft, by spaces.KeptDraft, done bool) {
	if !fullSession(c) || c.viewAs != nil || s.drafts == nil {
		return nil, by, false
	}
	ctx, spaceID, id := c.r.Context(), c.r.PathValue("space"), c.r.PathValue("id")
	by, err := s.spaces.DraftOfGonePage(ctx, s.readerOf(c), spaceID, id)
	if err == nil {
		d, err = s.drafts.Get(ctx, nil, spaceID, id, c.user().ID, "")
	}
	if err != nil {
		if !errors.Is(err, spaces.ErrNotFound) {
			s.log.Warn("could not read the draft of a shared page that is gone", "space", spaceID, "page", id, "error", err)
		}
		return nil, by, false
	}
	if d != nil && by.NeedsProof && !s.enter(c, by.Tenant) {
		return nil, by, true
	}
	return d, by, false
}

// answerKeptDraft answers the 404 of a shared page that is gone with the caller's own
// text, and says whether it answered. Nothing else is told of the page: its title only to
// who could change it, as it may be theirs, and what the text names of the space is
// hidden as ever.
func (s *server) answerKeptDraft(c *call) bool {
	d, by, done := s.keptDraft(c)
	if d == nil {
		return done
	}
	out := &sharedDraftResp{Version: d.Version, BaseRev: d.BaseRev, Updated: rfc3339(d.Updated), Stale: true}
	if by.Title {
		out.Title = d.Meta.Title()
	}
	// The folder is not known any more: a relative target is hidden whole.
	out.Body, _ = export.Hider{Page: func(string, string) string { return "" }, Own: func(host string) bool { return s.hostOfApp(c, host) },
		Code: s.targetCode(c.r.PathValue("space"))}.Targets(d.Body, "")
	writeJSON(c.w, http.StatusNotFound, struct {
		errorBody
		Draft *sharedDraftResp `json:"draft"`
	}{errorBody{Error: "not_found", Message: "The page is gone; the text you had not saved is kept."}, out})
	return true
}

// endKeptDraft is DELETE …/draft of a shared page that is gone; it says whether it
// answered.
func (s *server) endKeptDraft(c *call) bool {
	d, _, done := s.keptDraft(c)
	if d == nil {
		return done
	}
	q := c.r.URL.Query()
	if v := q.Get("version"); v != "" && v != d.Version || q.Get("rev") != "" {
		noSuchShared(c.w)
		return true
	}
	// That version and no other: the page may be coming back.
	if _, err := store.DeleteDraftVersion(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("space"), c.r.PathValue("id"), c.user().ID, d.Version); err != nil {
		s.fail(c.w, err)
		return true
	}
	c.w.WriteHeader(http.StatusNoContent)
	return true
}

// answerInvited answers for a person whom nothing but an invitation leads to the
// page: with the invitation alone.
func (s *server) answerInvited(c *call) bool {
	if !fullSession(c) {
		return false
	}
	ctx, spaceID, id := c.r.Context(), c.r.PathValue("space"), c.r.PathValue("id")
	link, _ := s.passOf(c, spaceID, id)
	if _, err := s.spaces.PageAccess(ctx, s.readerOf(c), link, spaceID, id); !errors.Is(err, spaces.ErrNotFound) {
		return false
	}
	i, err := s.spaces.InviteToPage(ctx, c.p.User.ID, spaceID, id)
	if errors.Is(err, spaces.ErrNotFound) {
		return false
	}
	if err != nil {
		s.fail(c.w, err)
		return true
	}
	writeJSON(c.w, http.StatusOK, struct {
		Invited invitedResp `json:"invited"`
	}{invitedOf(i)})
	return true
}

// accessNow is what the page lets the caller do now, and why it is less than they
// were given: "text" for a page that cannot be given whole, "quota" while it
// takes nothing of theirs. h is nil when it is to be made here.
func (s *server) accessNow(c *call, g spaces.PageGrounds, h *export.Hider, p *space.Page, sp *space.Space, spaceID string) (access, why string, err error) {
	if !g.Edit || p.Meta.Newer() {
		return "read", "", nil
	}
	if h == nil {
		made, _, err := s.hiderOf(c.r.Context(), nil, sp, p, spaceID)
		if err != nil {
			return "", "", err
		}
		h = &made
	}
	if !h.Whole(p.Body, p.Folder) {
		return "read", "text", nil
	}
	if g.Outside {
		err = s.spaces.CheckOutsideRoom(c.r.Context(), spaceID, g.Tenant, 1, false)
	} else if ro := s.spaces.ReadOnlyOf(spaceID, g.Tenant); ro != nil {
		err = spaces.ReadOnlyError(ro)
	}
	var qe *spaces.QuotaError
	if errors.As(err, &qe) {
		return "read", "quota", nil
	}
	return "edit", "", err
}

// sharedPageOf is the page as the caller has it, with their draft when they may
// edit it; a guest has theirs also afterwards.
func (s *server) sharedPageOf(c *call, g spaces.PageGrounds, sp *space.Space, p *space.Page, spaceID string) (sharedPageResp, error) {
	out, err := s.sharedTextOf(c, g, sp, p, spaceID)
	if err == nil && (out.GuestEdit == "on" || out.GuestEdit == "full") {
		_, guest := s.passOf(c, spaceID, p.ID)
		s.spaces.KeepGuestBase(sp, spaceID, p.ID, p.Rev, guest)
		d, done, err := s.spaces.GuestTextOf(c.r.Context(), sp, p, spaceID, guest)
		if err != nil {
			return out, err
		}
		out.Committed = localapi.ToCommittedResp(done)
		if d != nil {
			out.Draft, err = s.guestDraftResp(c, sp, p, spaceID, guest, d)
		}
		return out, err
	}
	if err == nil && g.Guest && !s.namedIn(c, g) {
		// Who may change nothing any more is still given what they typed and was not written.
		out.Draft, err = s.keptOfGuest(c, sp, p, spaceID)
		return out, err
	}
	if err != nil || out.Access != "edit" {
		return out, err
	}
	d, err := s.drafts.Get(c.r.Context(), sp, spaceID, p.ID, c.user().ID, p.Rev)
	if err != nil {
		return out, err
	}
	if d == nil {
		out.Committed = localapi.ToCommittedResp(s.drafts.Committed(spaceID, p.ID, c.user().ID))
		return out, nil
	}
	out.Draft, err = s.sharedDraft(c, sp, p, spaceID, d)
	return out, err
}

func (s *server) sharedTextOf(c *call, g spaces.PageGrounds, sp *space.Space, p *space.Page, spaceID string) (sharedPageResp, error) {
	t, err := s.sharedText(c.r.Context(), c, sp, p, spaceID)
	if err != nil {
		return sharedPageResp{}, err
	}
	var access, why, guests string
	if g.Guest && !s.namedIn(c, g) {
		access, guests, err = s.guestAccess(c, g, &t.hider, sp, p, spaceID)
	} else {
		access, why, err = s.accessNow(c, g, &t.hider, p, sp, spaceID)
	}
	if err != nil {
		return sharedPageResp{}, err
	}
	out := sharedPageResp{ID: p.ID, Title: p.Meta.Title(), Body: t.body, Cover: t.cover, Updated: p.Updated.UTC().Format(time.RFC3339), Rev: p.Rev,
		Access: access, ReadOnly: why, Guest: !g.Link && !g.Named && !(g.Org && g.Entered), OpenLinks: t.open,
		CanExport: s.canExportPage(c.r.Context(), g), NewerFormat: p.Meta.Newer(), GuestEdit: guests}
	if !g.Outside && g.Entered && !out.Guest {
		out.Space = &sharedSpaceRef{spaceID, sp.Name()}
	}
	out.Locked = access == "edit" && locked(p.Meta)
	if access == "edit" && guests != "" {
		_, guest := s.passOf(c, spaceID, p.ID)
		s.sharedPages.given.add(editorKey(guestKeyOf(guest), spaceID, p.ID), t.shown.Given())
		out.EditTitle, out.StoreAfter = new(bool), s.guestGate.storeAfter()
	} else if access == "edit" {
		s.sharedPages.given.add(editorKey(c.user().ID, spaceID, p.ID), t.shown.Given())
		out.EditTitle, out.StoreAfter = &g.Title, sharedStoreAfter
		out.MaxUpload = s.pageFileLimit(c.r.Context(), g, &c.p.User)
		out.AttachmentTypes = s.attachmentTypes(c.r.Context(), g.Tenant)
		if g.Budget {
			out.StoreAfter = linkStoreAfter
		}
	}
	return out, nil
}

// canExportPage is whether somebody who has the page and not its space may take a copy of it:
// what the space says to one who reads it and does nothing else there, signed in or not, and
// also when they edit the page.
func (s *server) canExportPage(ctx context.Context, g spaces.PageGrounds) bool {
	return s.canExport(ctx, spaces.Info{TenantID: g.Tenant, Perms: perm.Of(perm.Read)})
}

type sharedText struct {
	body, cover string
	open        []string
	files       map[string]string
	hider       export.Hider
	shown       export.Shown
}

// sharedText is the text of a page with nothing in it that names the rest of the
// space (export.Hider), and the files it uses by the addresses it gives them. c is
// nil when only the files are asked for.
func (s *server) sharedText(ctx context.Context, c *call, sp *space.Space, p *space.Page, spaceID string) (sharedText, error) {
	h, open, err := s.hiderOf(ctx, c, sp, p, spaceID)
	if err != nil {
		return sharedText{}, err
	}
	out := sharedText{open: open, hider: h, shown: h.Show(p.Body, p.Folder)}
	out.body, out.files = out.shown.Body, out.shown.Files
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

// hiderOf hides what a page's text names of its space, for the caller (nil: for
// nobody in particular); open are the pages it links to that they can open.
func (s *server) hiderOf(ctx context.Context, c *call, sp *space.Space, p *space.Page, spaceID string) (h export.Hider, open []string, err error) {
	open = []string{}
	opens := map[string]bool{}
	targets := map[string]string{} // the path a link has: the page it leads to
	if c != nil && c.p != nil {
		links, err := sp.Links(p.ID)
		if err != nil {
			return h, nil, err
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
				return h, nil, err
			}
			if opens[t] = !g.Space && (!g.NeedsProof() || g.Entered); opens[t] {
				open = append(open, t)
			}
		}
	}
	h = export.Hider{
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
		Own:  func(host string) bool { return s.hostOfApp(c, host) },
		Code: s.targetCode(spaceID),
	}
	return h, open, nil
}

// targetCode is what stands for a target in a text of the space.
func (s *server) targetCode(spaceID string) func(target string) string {
	return func(target string) string {
		m := hmac.New(sha256.New, s.sharedPages.codeKey)
		m.Write([]byte(spaceID + "\x00" + target))
		return hex.EncodeToString(m.Sum(nil)[:8])
	}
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
	spaceID := c.r.PathValue("space")
	sp, p, release, err := s.spaces.SharedPage(c.r.Context(), g, spaceID, c.r.PathValue("id"))
	if err != nil {
		s.failShared(c, err)
		return
	}
	var access, guests string
	if g.Guest && !s.namedIn(c, g) {
		access, guests, err = s.guestAccess(c, g, nil, sp, p, spaceID)
	} else {
		access, _, err = s.accessNow(c, g, nil, p, sp, spaceID)
	}
	release()
	if err != nil {
		s.failShared(c, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Rev       string `json:"rev"`
		Access    string `json:"access"`
		PollAfter int    `json:"pollAfter"`
		CanExport bool   `json:"canExport"`
		GuestEdit string `json:"guestEdit,omitempty"`
		Guests    int    `json:"guests,omitempty"`
	}{p.Rev, access, sharedPollSeconds, s.canExportPage(c.r.Context(), g), guests, s.spaces.GuestsEditing(spaceID, p.ID)})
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
	if rel == "" {
		if rel, err = s.ownFile(c, g, sp, p, spaceID, c.r.PathValue("path")); err != nil {
			s.failShared(c, err)
			return
		}
	}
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
	By     string `json:"by"`
	// Of a space that has one: the caller can open it.
	Icon *localapi.SpaceIcon `json:"icon,omitempty"`
}

func (s *server) listShared(c *call) {
	at, after, ok := readPlaceCursor(c, 2)
	if !ok {
		return
	}
	ctx := c.r.Context()
	rows, err := store.ListSharedWith(ctx, s.opt.Store.Q(), c.user().ID, at, after[0], after[1], sharedListSize+1)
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
		if r.PageID == "" {
			if !s.countsLink(c) {
				continue
			}
			in, ok, err := s.spaces.ReadableSpace(spaces.WithLink(ctx), c.user().ID, r.SpaceID)
			if err != nil {
				s.fail(c.w, err)
				return
			}
			if ok && in.ViaLink {
				items = append(items, sharedItemResp{"space", r.SpaceID, "", in.Name, rfc3339(time.UnixMilli(r.Opened)), accessWord(in.Perms.Has(perm.Write)), "", localapi.SpaceIconOf(in.ID, s.spaces.IconOf(ctx, in.ID))})
			}
			continue
		}
		g, err := s.spaces.PageAccess(ctx, who, "", r.SpaceID, r.PageID)
		if errors.Is(err, spaces.ErrNotFound) || err == nil && g.NeedsProof() && !g.Entered { // its title waits for the organisation's proof
			continue
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		items = append(items, sharedItemResp{"page", r.SpaceID, r.PageID, r.Title, rfc3339(time.UnixMilli(r.Opened)), accessWord(g.Edit || g.Write), r.By, nil})
	}
	out := struct {
		Items   []sharedItemResp  `json:"items"`
		Next    string            `json:"next"`
		Invited []invitedItemResp `json:"invited,omitzero"`
	}{Items: items, Next: next}
	if at == 0 {
		if out.Invited, err = s.waitingInvites(c); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	writeJSON(c.w, http.StatusOK, out)
}

// leaveSharedSpace is DELETE /api/shared/{space}/me.
func (s *server) leaveSharedSpace(c *call) {
	if err := s.spaces.LeaveSpaceLink(c.r.Context(), c.user().ID, c.r.PathValue("space")); err != nil {
		s.failShared(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) leaveSharedPage(c *call) {
	spaceID, id, ok := s.sharedIDs(c)
	if !ok {
		return
	}
	gone, err := s.spaces.LeavePage(c.r.Context(), c.user().ID, spaceID, id)
	if err != nil {
		s.failShared(c, err)
		return
	}
	if gone.ID != "" {
		s.auditOwn(c, spaceID, id, "page_person_removed", map[string]any{"user": gone.ID, "access": accessWord(gone.WasEdit), "outside": gone.Outside})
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
