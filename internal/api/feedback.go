package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"hash/fnv"
	"image"
	_ "image/jpeg" // registered for image.DecodeConfig: a header is read, never the picture
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// In-app feedback (item 7; Core's docs/api.md, "Feedback" and its "As built"): what a person writes to their
// organisation's administrators or to the site's, with the screenshot and the diagnostics they chose, and the
// administrators' list, detail, screenshot and closing. A token never reaches any of it (tokenAllowed), and none of
// it exists in single-user mode.

func init() { routeTable = append(routeTable, feedbackRoutes...) }

var feedbackRoutes = []route{
	{"POST", "/api/feedback", signedIn.on(settings.FeatureFeedback), true, false, false, (*server).sendFeedback},
	{"POST", "/api/feedback/uploads", signedIn.on(settings.FeatureFeedback), true, false, true, (*server).uploadFeedbackShot},
	// Reading stays open while the feature is off: what was sent is not out of reach. The handlers narrow the two keys
	// to what each shows (an organisation's, or the site's).
	{"GET", "/api/admin/feedback", needsOneOf(authz.TenantFeedbackRead, authz.SiteFeedbackRead), true, false, false, (*server).adminListFeedback},
	{"GET", "/api/admin/feedback/{id}", needsOneOf(authz.TenantFeedbackRead, authz.SiteFeedbackRead), true, false, false, (*server).adminGetFeedback},
	{"GET", "/api/admin/feedback/{id}/screenshot", needsOneOf(authz.TenantFeedbackRead, authz.SiteFeedbackRead), true, false, false, (*server).adminFeedbackShot},
	{"PATCH", "/api/admin/feedback/{id}", needsOneOf(authz.TenantFeedbackRead, authz.SiteFeedbackRead), true, false, false, (*server).adminCloseFeedback},
}

const (
	maxFeedbackText   = 5000
	maxFeedbackReply  = 2000
	maxFeedbackPage   = 300
	maxFeedbackAgent  = 300
	maxFeedbackShot   = 2 << 20
	maxFeedbackPixels = 40_000_000
	feedbackExcerpt   = 200
	feedbackPage      = 50
	feedbackBodyLimit = 64 << 10
	feedbackDir       = "feedback"
)

var (
	feedbackScreen   = regexp.MustCompile(`^[0-9]{1,5}x[0-9]{1,5}$`)
	feedbackLanguage = regexp.MustCompile(`^[A-Za-z0-9-]{1,35}$`)
	feedbackCursor   = regexp.MustCompile(`^[0-9a-f]{18}$`)
	feedbackFile     = regexp.MustCompile(`^[A-Za-z0-9]{1,32}\.(png|jpg)$`)
)

// feedbackLocks serialise one person's sending, so the day's count and the row it guards are one step (the
// transaction makes them atomic in the database; this keeps two requests of one person from both passing it).
var feedbackLocks [64]sync.Mutex

func feedbackLock(user string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(user))
	return &feedbackLocks[h.Sum32()%uint32(len(feedbackLocks))]
}

func (s *server) feedbackFiles() string { return filepath.Join(s.spaces.DataDir(), feedbackDir) }

// validFeedbackPage says whether p is an app path as the contract has it: one slash first, then no query, fragment,
// backslash, space or control character.
func validFeedbackPage(p string) bool {
	if p == "" {
		return true
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || utf8.RuneCountInString(p) > maxFeedbackPage {
		return false
	}
	return !strings.ContainsFunc(p, func(r rune) bool {
		return r == '?' || r == '#' || r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

type feedbackReq struct {
	To          string `json:"to"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	Page        string `json:"page"`
	Diagnostics bool   `json:"diagnostics"`
	Screen      string `json:"screen"`
	Language    string `json:"language"`
	Screenshot  string `json:"screenshot"`
}

// sendFeedback is POST /api/feedback.
func (s *server) sendFeedback(c *call) {
	var req feedbackReq
	if !s.readJSONMax(c.w, c.r, &req, false, feedbackBodyLimit) {
		return
	}
	bad := func(msg string) { writeError(c.w, http.StatusBadRequest, "invalid", msg) }
	text := strings.TrimSpace(req.Text)
	switch {
	case req.To != store.FeedbackToOrganisation && req.To != store.FeedbackToSite:
		bad(`"to" is "organisation" or "site".`)
		return
	case req.Kind != "problem" && req.Kind != "idea" && req.Kind != "question":
		bad(`"kind" is "problem", "idea" or "question".`)
		return
	case text == "" || utf8.RuneCountInString(text) > maxFeedbackText || strings.ContainsRune(text, 0):
		bad("The text is 1 to 5,000 characters.")
		return
	case !validFeedbackPage(req.Page):
		bad(`"page" is a path of the app, with no query or fragment.`)
		return
	case !req.Diagnostics && (req.Screen != "" || req.Language != ""):
		bad(`"screen" and "language" go with "diagnostics".`)
		return
	case req.Screen != "" && !feedbackScreen.MatchString(req.Screen):
		bad(`"screen" is the size as WIDTHxHEIGHT.`)
		return
	case req.Language != "" && !feedbackLanguage.MatchString(req.Language):
		bad(`"language" is a language tag.`)
		return
	}
	tenant := store.DefaultTenantID
	auditTenant := "-" // the site's own row: an organisation's administrators do not see it
	if req.To == store.FeedbackToOrganisation {
		if s.single || c.tenant() == "" || c.tenant() == store.DefaultTenantID {
			bad("Feedback to an organization is sent from inside one; from your own spaces, send it to the site.")
			return
		}
		tenant = c.tenant()
		auditTenant = tenant
	}
	now := s.now().UTC()
	f := store.Feedback{ID: store.NewFeedbackID(now), UserID: c.user().ID, To: req.To, Tenant: tenant, Kind: req.Kind, Text: text, Page: req.Page, Created: now}
	if req.Diagnostics {
		agent := c.r.UserAgent()
		if len(agent) > maxFeedbackAgent {
			agent = agent[:maxFeedbackAgent]
		}
		facts := map[string]any{"userAgent": strings.ToValidUTF8(agent, ""), "screen": req.Screen, "language": req.Language,
			"client": clientOf(auth.ClientInfoFrom(c.r.Context()))}
		// The build's version is for site administrators (GET /api/meta): feedback to an organisation is read by its
		// administrators, who are not, so it is stamped on feedback to the site only.
		if req.To == store.FeedbackToSite {
			facts["version"] = s.opt.Version
		}
		raw, _ := json.Marshal(facts)
		f.Diagnostics = string(raw)
	}
	ctx := c.r.Context()
	mu := feedbackLock(f.UserID)
	mu.Lock()
	defer mu.Unlock()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.AddFeedback(ctx, q, f, req.Screenshot, now); err != nil {
			return err
		}
		readers, err := store.FeedbackReaders(ctx, q, req.To, tenant, f.UserID)
		if err != nil {
			return err
		}
		ref, notifyTenant := "site", store.DefaultTenantID
		if req.To == store.FeedbackToOrganisation {
			ref, notifyTenant = tenant, tenant
		}
		if err := store.NotifyFeedbackReaders(ctx, q, notifyTenant, req.To, ref, readers, now); err != nil {
			return err
		}
		return notify.WithAudit(ctx, q, notify.FeedbackSent, notify.Entry{Actor: f.UserID, User: f.UserID, IP: s.clientAddr(c.r), Tenant: auditTenant, Now: now,
			Detail: map[string]any{"id": f.ID, "to": req.To, "kind": req.Kind, "tenant": c.tenant(), "screenshot": req.Screenshot != "", "diagnostics": req.Diagnostics}})
	})
	var limit *store.FeedbackLimitError
	switch {
	case errors.As(err, &limit):
		secs := int((limit.Retry.Sub(now) + time.Second - 1) / time.Second)
		c.w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "You have sent as much feedback as you may today; try again later.")
	case errors.Is(err, store.ErrFeedbackUpload):
		bad("That screenshot is not available: upload it again.")
	case err != nil:
		s.fail(c.w, err)
	default:
		writeJSON(c.w, http.StatusCreated, map[string]string{"id": f.ID})
	}
}

// uploadFeedbackShot is POST /api/feedback/uploads: the image is judged by its bytes, kept as a file under a name of
// the server's own, and waits for the feedback that takes it (or an hour).
func (s *server) uploadFeedbackShot(c *call) {
	if c.r.ContentLength > maxFeedbackShot {
		s.feedbackShotTooLarge(c, "bytes", maxFeedbackShot)
		return
	}
	b, err := io.ReadAll(io.LimitReader(c.r.Body, maxFeedbackShot+1))
	if err != nil {
		localapi.BodyFailed(c.w, err)
		return
	}
	if len(b) > maxFeedbackShot {
		s.feedbackShotTooLarge(c, "bytes", maxFeedbackShot)
		return
	}
	var ext, mime string
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		ext, mime = "png", "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		ext, mime = "jpg", "image/jpeg"
	default:
		writeError(c.w, http.StatusUnsupportedMediaType, "image_type", "Send a PNG or JPEG image.")
		return
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 {
		writeError(c.w, http.StatusUnprocessableEntity, "image_invalid", "That image cannot be read.")
		return
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxFeedbackPixels {
		s.feedbackShotTooLarge(c, "pixels", maxFeedbackPixels)
		return
	}
	ctx := c.r.Context()
	now := s.now().UTC()
	user := c.user().ID
	u := store.FeedbackUpload{ID: store.NewRowID(now), UserID: user, Ext: ext, Bytes: int64(len(b)), Created: now}
	dir := s.feedbackFiles()
	if err := writeFeedbackFile(dir, u.File(), b); err != nil {
		s.fail(c.w, err)
		return
	}
	// The person's uploads are one step: their stale ones go first (so a day of nothing taken does not keep them
	// out), then the count of those waiting and the insert (the store holds the person's row for the same reason,
	// across the database's connections).
	mu := feedbackLock(user)
	mu.Lock()
	stale, err := store.DeleteStaleFeedbackUploads(ctx, s.opt.Store.Q(), user, now.Add(-store.FeedbackUploadKeep), 20)
	if err == nil {
		err = store.AddFeedbackUpload(ctx, s.opt.Store.Q(), u)
	}
	mu.Unlock()
	s.removeFeedbackFiles(uploadFiles(stale))
	switch {
	case errors.Is(err, store.ErrFeedbackUploads):
		_ = os.Remove(filepath.Join(dir, u.File()))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many screenshots are waiting: send the feedback they are for first.")
	case err != nil:
		_ = os.Remove(filepath.Join(dir, u.File()))
		s.fail(c.w, err)
	default:
		writeJSON(c.w, http.StatusCreated, map[string]any{"id": u.ID, "bytes": u.Bytes, "type": mime})
	}
}

func (s *server) feedbackShotTooLarge(c *call, reason string, limit int64) {
	what := "larger than 2 MiB"
	if reason == "pixels" {
		what = "more than 40 million pixels"
	}
	writeJSON(c.w, http.StatusRequestEntityTooLarge, errorBody{Error: "image_too_large", Message: "The image is " + what + ".", Limit: &limit, Reason: reason})
}

func uploadFiles(us []store.FeedbackUpload) []string {
	out := make([]string, len(us))
	for i, u := range us {
		out[i] = u.File()
	}
	return out
}

// writeFeedbackFile writes a file whole under a temporary name and renames it, so no reader or sweep sees half of it.
func writeFeedbackFile(dir, name string, b []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".up-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// removeFeedbackFiles deletes files of the feedback directory by name (a name that is not one the server makes is left).
func (s *server) removeFeedbackFiles(names []string) {
	for _, n := range names {
		if feedbackFile.MatchString(n) {
			_ = os.Remove(filepath.Join(s.feedbackFiles(), n))
		}
	}
}

// --- reading ------------------------------------------------------------------------------------------

type feedbackPerson struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

type feedbackItem struct {
	ID            string         `json:"id"`
	To            string         `json:"to"`
	Kind          string         `json:"kind"`
	State         string         `json:"state"`
	Excerpt       string         `json:"excerpt"`
	Page          string         `json:"page"`
	From          feedbackPerson `json:"from"`
	Created       string         `json:"created"`
	HasScreenshot bool           `json:"hasScreenshot"`
	Replied       bool           `json:"replied"`
}

type feedbackClosed struct {
	At string         `json:"at"`
	By feedbackPerson `json:"by"`
}

type feedbackDetail struct {
	feedbackItem
	Text        string          `json:"text"`
	Diagnostics json.RawMessage `json:"diagnostics"`
	Reply       string          `json:"reply"`
	Closed      *feedbackClosed `json:"closed"`
	Screenshot  *string         `json:"screenshot"`
}

func excerptOf(text string) string {
	if utf8.RuneCountInString(text) <= feedbackExcerpt {
		return text
	}
	return string([]rune(text)[:feedbackExcerpt])
}

func toFeedbackItem(r store.FeedbackRow) feedbackItem {
	return feedbackItem{ID: r.ID, To: r.To, Kind: r.Kind, State: r.State, Excerpt: excerptOf(r.Text), Page: r.Page,
		From: feedbackPerson{r.UserID, r.Username, r.Name}, Created: rfc3339(r.Created), HasScreenshot: r.Screenshot != "", Replied: r.Reply != ""}
}

func toFeedbackDetail(r store.FeedbackRow) feedbackDetail {
	d := feedbackDetail{feedbackItem: toFeedbackItem(r), Text: r.Text, Reply: r.Reply, Diagnostics: json.RawMessage("null")}
	if r.Diagnostics != "" {
		d.Diagnostics = json.RawMessage(r.Diagnostics)
	}
	if r.State == store.FeedbackClosed {
		d.Closed = &feedbackClosed{At: rfc3339(r.Closed), By: feedbackPerson{r.ClosedBy, r.ClosedUsername, r.ClosedName}}
	}
	if r.Screenshot != "" {
		a := "/api/admin/feedback/" + r.ID + "/screenshot"
		d.Screenshot = &a
	}
	return d
}

// feedbackTarget is the target a list reads, from ?to= and the keys the caller holds in the scope they act in. An
// organisation's feedback is read in that organisation's console, a site administrator's entry to it included
// (audited as every entry is); the site's scope has no organisation's.
func (s *server) feedbackTarget(c *call, to string) (tenant string, ok bool) {
	switch to {
	case store.FeedbackToSite:
		if !c.siteWide(authz.SiteFeedbackRead) {
			writeError(c.w, http.StatusForbidden, "forbidden", "Only the site's administrators read the feedback sent to the site.")
			return "", false
		}
		return store.DefaultTenantID, true
	case store.FeedbackToOrganisation:
		if c.tenant() == "" || c.tenant() == store.DefaultTenantID {
			writeError(c.w, http.StatusBadRequest, "invalid", "An organization's feedback is read in its console: act in the organization.")
			return "", false
		}
		if !c.can(authz.TenantFeedbackRead) {
			writeError(c.w, http.StatusForbidden, "forbidden", "Only an organization's administrators read its feedback.")
			return "", false
		}
		return c.tenant(), true
	}
	writeError(c.w, http.StatusBadRequest, "invalid", `"to" is "organisation" or "site".`)
	return "", false
}

func (s *server) adminListFeedback(c *call) {
	q := c.r.URL.Query()
	to := q.Get("to")
	state := q.Get("state")
	if state != "" && state != store.FeedbackOpen && state != store.FeedbackClosed {
		writeError(c.w, http.StatusBadRequest, "invalid", `"state" is "open" or "closed".`)
		return
	}
	cursor := q.Get("cursor")
	if cursor != "" && !feedbackCursor.MatchString(cursor) {
		writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
		return
	}
	tenant, ok := s.feedbackTarget(c, to)
	if !ok {
		return
	}
	rows, err := store.ListFeedback(c.r.Context(), s.opt.Store.Q(), store.FeedbackFilter{To: to, Tenant: tenant, State: state, After: cursor, Limit: feedbackPage + 1})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var next any
	if len(rows) > feedbackPage {
		rows = rows[:feedbackPage]
		next = rows[feedbackPage-1].ID
	}
	items := make([]feedbackItem, len(rows))
	for i, r := range rows {
		items[i] = toFeedbackItem(r)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []feedbackItem `json:"items"`
		Next  any            `json:"next"`
	}{items, next})
}

// feedbackRow finds the row of the path's id among what the caller reads in the scope they act in: the site's when
// they hold site.feedback.read across the site, else the organisation's they act in. Anything else is not found.
func (s *server) feedbackRow(c *call) (*store.FeedbackRow, bool) {
	id := c.r.PathValue("id")
	ctx := c.r.Context()
	tries := [][2]string{}
	if c.siteWide(authz.SiteFeedbackRead) {
		tries = append(tries, [2]string{store.FeedbackToSite, store.DefaultTenantID})
	}
	if t := c.tenant(); t != "" && t != store.DefaultTenantID && c.can(authz.TenantFeedbackRead) {
		tries = append(tries, [2]string{store.FeedbackToOrganisation, t})
	}
	for _, t := range tries {
		r, err := store.GetFeedback(ctx, s.opt.Store.Q(), id, t[0], t[1])
		if err == nil {
			return r, true
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.fail(c.w, err)
			return nil, false
		}
	}
	writeError(c.w, http.StatusNotFound, "not_found", "No such feedback.")
	return nil, false
}

func (s *server) adminGetFeedback(c *call) {
	r, ok := s.feedbackRow(c)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, toFeedbackDetail(*r))
}

func (s *server) adminFeedbackShot(c *call) {
	r, ok := s.feedbackRow(c)
	if !ok {
		return
	}
	if r.Screenshot == "" || !feedbackFile.MatchString(r.Screenshot) {
		writeError(c.w, http.StatusNotFound, "not_found", "That feedback has no screenshot.")
		return
	}
	b, err := os.ReadFile(filepath.Join(s.feedbackFiles(), r.Screenshot))
	if err != nil {
		writeError(c.w, http.StatusNotFound, "not_found", "That feedback has no screenshot.")
		return
	}
	mime, ext := "image/png", "png"
	if strings.HasSuffix(r.Screenshot, ".jpg") {
		mime, ext = "image/jpeg", "jpg"
	}
	h := c.w.Header()
	h.Set("Content-Type", mime)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Disposition", `inline; filename="feedback-`+r.ID+`.`+ext+`"`)
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, no-store")
	c.w.WriteHeader(http.StatusOK)
	if c.r.Method != http.MethodHead {
		c.w.Write(b)
	}
}

func (s *server) adminCloseFeedback(c *call) {
	var req struct {
		State string `json:"state"`
		Reply string `json:"reply"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, feedbackBodyLimit) {
		return
	}
	reply := strings.TrimSpace(req.Reply)
	if req.State != store.FeedbackClosed || utf8.RuneCountInString(reply) > maxFeedbackReply || strings.ContainsRune(reply, 0) {
		writeError(c.w, http.StatusBadRequest, "invalid", `"state" is "closed", with a reply of at most 2,000 characters.`)
		return
	}
	r, ok := s.feedbackRow(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	now := s.now().UTC()
	auditTenant := "-"
	if r.To == store.FeedbackToOrganisation {
		auditTenant = r.Tenant
	}
	ev := notify.FeedbackClosed
	entry := notify.Entry{Actor: c.user().ID, User: r.UserID, IP: s.clientAddr(c.r), Tenant: auditTenant, Now: now,
		Detail: map[string]any{"id": r.ID, "to": r.To, "replied": reply != ""}}
	if reply != "" {
		ev = notify.FeedbackReplied
		entry.To, entry.Ref, entry.Payload = []string{r.UserID}, r.ID, map[string]any{"kind": r.Kind, "reply": reply}
	}
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.CloseFeedback(ctx, q, r.ID, r.To, r.Tenant, c.user().ID, reply, now); err != nil {
			return err
		}
		return notify.WithAudit(ctx, q, ev, entry)
	})
	switch {
	case errors.Is(err, store.ErrFeedbackClosed):
		writeError(c.w, http.StatusConflict, "conflict", "That feedback is closed already.")
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such feedback.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	nr, err := store.GetFeedback(ctx, s.opt.Store.Q(), r.ID, r.To, r.Tenant)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toFeedbackDetail(*nr))
}
