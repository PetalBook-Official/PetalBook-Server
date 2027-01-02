package api

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/filetypes"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/spaces"
)

// Editing a page by what the page is open to (Core's docs/api.md, "Editing a page
// that is shared", "Editing in the space").
//
// The page is written by the service every other save goes through (drafts), with
// the text as it is in the space: what stood for a hidden target is put back
// first (export.Hider.Back), and everything that is answered is hidden again.
// guardDraft is asked before a draft is written, by a commit or by the sweeper.

const (
	linkDraftsPerMinute = 12
	linkPageChanges     = 60  // an hour, one account on one page
	linkUserChanges     = 200 // one account on all pages
	linkSpaceChanges    = 600 // all such accounts in one space
	linkPageBytes       = 100 << 20
	linkUserBytes       = 200 << 20
	linkSpaceBytes      = 500 << 20

	sharedStoreAfter = 2 // seconds between two stores of a draft
	linkStoreAfter   = 6
	maxSharedUploads = 20_000
	// quotaRetry is when a draft that a quota keeps out is tried again.
	quotaRetry = time.Hour
)

// pageEditRoutes are the routes of a space that a page can open to somebody who
// only reads the space.
var pageEditRoutes = map[string]bool{
	"PUT /api/spaces/{space}/pages/{id}":         true,
	"PUT /api/spaces/{space}/pages/{id}/draft":   true,
	"POST /api/spaces/{space}/pages/{id}/commit": true,
	"POST /api/spaces/{space}/pages/{id}/assets": true,
}

// linkBudget is what the people who edit by a link only may change.
type linkBudget struct {
	drafts                   *ratelimit.Bucket
	page, user, space        *ratelimit.Bucket
	pageB, userB, spaceBytes *ratelimit.Bucket
}

func newLinkBudget(now func() time.Time) *linkBudget {
	day := 24 * time.Hour
	return &linkBudget{
		drafts: ratelimit.NewBudget(maxGateKeys, linkDraftsPerMinute, time.Minute, now),
		page:   ratelimit.NewBudget(maxGateKeys, linkPageChanges, time.Hour, now), pageB: ratelimit.NewBudget(maxGateKeys, linkPageBytes, day, now),
		user: ratelimit.NewBudget(maxGateKeys, linkUserChanges, time.Hour, now), userB: ratelimit.NewBudget(maxGateKeys, linkUserBytes, day, now),
		space: ratelimit.NewBudget(maxGateKeys, linkSpaceChanges, time.Hour, now), spaceBytes: ratelimit.NewBudget(maxGateKeys, linkSpaceBytes, day, now),
	}
}

type linkLimitError struct{ wait time.Duration }

func (*linkLimitError) Error() string { return "the budget of an editor by a link is used up" }

// spend takes changes and bytes from all the budgets, or from none. id is "" for
// who writes in the whole space by its link: the space takes the place of the page.
func (b *linkBudget) spend(user, spaceID, id string, drafts, changes, size int) error {
	type cost struct {
		b   *ratelimit.Bucket
		key string
		n   int
	}
	onPage := user + "/" + spaceID + "/" + id
	costs := []cost{{b.drafts, onPage, drafts}, {b.page, onPage, changes}, {b.user, user, changes}, {b.space, spaceID, changes},
		{b.pageB, onPage, size}, {b.userB, user, size}, {b.spaceBytes, spaceID, size}}
	for i, c := range costs {
		if c.n == 0 {
			continue
		}
		wait, ok := c.b.TakeN(c.key, c.n)
		if ok {
			continue
		}
		for _, t := range costs[:i] {
			if t.n > 0 {
				t.b.Give(t.key, t.n)
			}
		}
		return &linkLimitError{wait}
	}
	return nil
}

// mayAdd says whether somebody who edits by the page may add size bytes as one
// change: the quota for people from outside, and the budget.
func (s *server) mayAdd(ctx context.Context, g spaces.PageGrounds, user, spaceID, id string, size int64, attachment bool) error {
	return s.spendEdit(ctx, g, user, spaceID, id, 0, 1, size, attachment)
}

func (s *server) spendEdit(ctx context.Context, g spaces.PageGrounds, user, spaceID, id string, drafts, changes int, size int64, attachment bool) error {
	if g.Outside && changes > 0 {
		if err := s.spaces.CheckOutsideRoom(ctx, spaceID, g.Tenant, size, attachment); err != nil {
			return err
		}
	} else if ro := s.spaces.ReadOnlyOf(spaceID, g.Tenant); ro != nil && changes > 0 {
		return spaces.ReadOnlyErrorTo(ro, !g.Space)
	}
	if !g.Budget {
		return nil
	}
	return s.sharedPages.budget.spend(user, spaceID, id, drafts, changes, int(size))
}

// lockKey is the header field of a page that is locked against changes by mistake
// (Core's docs/api.md, "Locking a page"). The server refuses nothing for it: what was
// typed where the lock was not known yet would be lost.
const lockKey = "page_locked"

func locked(m page.Meta) bool {
	v, _ := m.Get(lockKey)
	on, _ := v.(bool)
	return on
}

// headerChange says how a header differs from another: in the title, and in
// anything else. The lock is no difference: whoever may change the page may lock and
// unlock it.
func headerChange(was, now page.Meta) (title, more bool) {
	seen := map[string]bool{}
	for _, f := range now {
		seen[f.Key] = true
		v, ok := was.Get(f.Key)
		if ok && page.ValuesEqual(v, f.Value) {
			continue
		}
		if f.Key == "title" {
			title = true
		} else if _, on := f.Value.(bool); f.Key != lockKey || !on {
			more = true
		}
	}
	for _, f := range was {
		if !seen[f.Key] && f.Key != lockKey {
			if f.Key == "title" {
				title = true
			} else {
				more = true
			}
		}
	}
	return title, more
}

// checkHeader refuses a header that changes more than the page lets them change.
func checkHeader(sp *space.Space, g spaces.PageGrounds, id, baseRev string, meta page.Meta) error {
	was, _, ok := sp.TextAt(id, baseRev)
	if !ok {
		p, err := sp.Get(id)
		if err != nil {
			return err
		}
		was = p.Meta
	}
	if title, more := headerChange(was, meta); more || title && !g.Title {
		return spaces.ErrForbidden
	}
	return nil
}

// guardDraft is the last question before a draft is written into its page
// (drafts.Service.SetGuard).
func (s *server) guardDraft(ctx context.Context, sp *space.Space, d drafts.Applying) error {
	if ok, err := s.spaces.WritesSpace(ctx, d.UserID, d.SpaceID); ok || err != nil {
		return err
	}
	g, err := s.spaces.PageAccess(ctx, spaces.AsUser(d.UserID), "", d.SpaceID, d.PageID)
	if errors.Is(err, spaces.ErrNotFound) || err == nil && !g.Edit && !g.LinkWrite {
		return spaces.ErrForbidden
	}
	if err != nil {
		return err
	}
	if !g.LinkWrite {
		if err := checkHeader(sp, g, d.PageID, d.BaseRev, d.Meta); err != nil {
			return err
		}
	}
	if g.Outside {
		// The sweeper judges by the person's own organisation alone.
		u, err := s.auth.CachedUser(ctx, d.UserID)
		if err != nil {
			return err
		}
		if err := sp.CheckSaveSize(space.Author{MaxFile: s.pageFileLimit(ctx, g, u)}, d.PageID, d.Meta, d.Body); err != nil {
			return err
		}
	}
	if g.LinkWrite {
		err = s.spendByLink(ctx, d.UserID, d.SpaceID, g.Tenant, 0, 1, 0, false)
	} else {
		err = s.spendEdit(ctx, g, d.UserID, d.SpaceID, d.PageID, 0, 1, 0, false)
	}
	var lle *linkLimitError
	var qe *spaces.QuotaError
	switch {
	case errors.As(err, &lle):
		return &drafts.WaitError{For: lle.wait, Err: err}
	case errors.As(err, &qe):
		return &drafts.WaitError{For: quotaRetry, Err: err}
	}
	return err
}

// pageEditing wraps the routes of a space that take a whole page: for somebody
// whom the page lets edit, the header is checked and the budget spent first. (A
// commit is asked by guardDraft, an upload by serverHost.Room.)
func pageEditing(h func(*server, *call)) func(*server, *call) {
	return func(s *server, c *call) {
		if c.pageEdit == nil {
			h(s, c)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, s.opt.MaxBody))
		if err != nil {
			localapi.BodyFailed(c.w, err)
			return
		}
		// Read here as the handler reads it, and only what could be read goes on to it.
		again := func() { c.r.Body = io.NopCloser(bytes.NewReader(raw)) }
		again()
		var req struct {
			BaseRev string     `json:"baseRev"`
			Meta    *page.Meta `json:"meta"`
			Body    *string    `json:"body"`
		}
		if !s.readJSON(c.w, c.r, &req, false) {
			return
		}
		if req.Meta == nil || req.Body == nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "A save needs both meta and body; send the page's current values for the part that did not change.")
			return
		}
		again()
		id := c.r.PathValue("id")
		if err = s.askPageEdit(c); err == nil {
			err = checkHeader(c.sp.Space, *c.pageEdit, id, req.BaseRev, *req.Meta)
		}
		if err == nil {
			draft, change := 0, 1
			if strings.HasSuffix(c.r.URL.Path, "/draft") {
				draft, change = 1, 0
			}
			err = s.spendEdit(c.r.Context(), *c.pageEdit, c.user().ID, c.sp.Info.ID, id, draft, change, int64(len(*req.Body)), false)
		}
		if err != nil {
			s.fail(c.w, err)
			return
		}
		h(s, c)
	}
}

// --- the uploads of an editor -------------------------------------------------------

// sharedUploads are the files people have just uploaded to a page they do not
// reach through its space: they may name them in the text, and see them, before
// the page uses them. A restart forgets them; a stored draft names them then.
type sharedUploads struct {
	mu sync.Mutex
	m  map[string]map[string]bool // user/space/page: the files
	n  int
}

func (u *sharedUploads) add(key, rel string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.n >= maxSharedUploads || u.m == nil {
		u.m, u.n = map[string]map[string]bool{}, 0
	}
	if u.m[key] == nil {
		u.m[key] = map[string]bool{}
	}
	if !u.m[key][rel] {
		u.m[key][rel] = true
		u.n++
	}
}

func (u *sharedUploads) has(key, rel string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.m[key][rel]
}

// maxGiven and maxGivenEach are the bytes kept of what stands behind the texts people
// were given to edit, in all and for one person's page.
const (
	maxGiven     = 32 << 20
	maxGivenEach = 4 << 20
)

// givenTargets is what the texts of a page hid that an editor was given: they may put
// back what they cut, also when it was saved without it since. Whoever comes back
// last is kept longest; a restart forgets it.
type givenTargets struct {
	mu   sync.Mutex
	m    map[string]*list.Element // user/space/page
	lru  *list.List               // of *givenEntry
	size int
}

type givenEntry struct {
	key string
	g   export.Given
}

func (t *givenTargets) add(key string, g export.Given) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m, t.lru = map[string]*list.Element{}, list.New()
	}
	if el := t.m[key]; el != nil {
		had := el.Value.(*givenEntry).g
		if all := had.With(g); all.Size() <= maxGivenEach {
			g = all
		}
		t.remove(el)
	}
	if g.Size() == 0 || g.Size() > maxGivenEach {
		return
	}
	t.m[key] = t.lru.PushFront(&givenEntry{key, g})
	for t.size += givenCost + g.Size(); t.size > maxGiven; {
		t.remove(t.lru.Back())
	}
}

const givenCost = 200 // of an entry itself

func (t *givenTargets) remove(el *list.Element) {
	e := el.Value.(*givenEntry)
	t.lru.Remove(el)
	delete(t.m, e.key)
	t.size -= givenCost + e.g.Size()
}

func (t *givenTargets) of(key string) export.Given {
	t.mu.Lock()
	defer t.mu.Unlock()
	if el := t.m[key]; el != nil {
		t.lru.MoveToFront(el)
		return el.Value.(*givenEntry).g
	}
	return export.Given{}
}

func editorKey(user, spaceID, id string) string { return user + "/" + spaceID + "/" + id }

// --- the routes ----------------------------------------------------------------------

// sharedEdit is a page opened for somebody it lets edit.
type sharedEdit struct {
	g           spaces.PageGrounds
	spaceID, id string
	user        string
	sp          *space.Space
	p           *space.Page
	by          space.Author
	release     func()
}

func (e *sharedEdit) key() string { return editorKey(e.user, e.spaceID, e.id) }

// stillEdits asks again whether the page lets them edit it: before a write whose body
// took its time to arrive.
func (s *server) stillEdits(c *call, e *sharedEdit) error {
	g, err := s.spaces.PageAccess(c.r.Context(), s.readerOf(c), "", e.spaceID, e.id)
	if err == nil && !g.Edit {
		err = spaces.ErrForbidden
	}
	if err == nil {
		e.g = g
	}
	return err
}

// editShared opens the page of the request for a change; it answers the refusal
// and returns nil otherwise.
func (s *server) editShared(c *call) *sharedEdit {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return nil
	}
	return s.editSharedBy(c, g)
}

func (s *server) editSharedBy(c *call, g spaces.PageGrounds) *sharedEdit {
	refuse := func() {
		writeError(c.w, http.StatusForbidden, "no_permission", "This page is shared with you to read.")
	}
	if !g.Edit {
		refuse()
		return nil
	}
	e := &sharedEdit{g: g, spaceID: c.r.PathValue("space"), id: c.r.PathValue("id"), user: c.user().ID}
	sp, p, release, err := s.spaces.SharedPage(c.r.Context(), g, e.spaceID, e.id)
	if err != nil {
		s.failShared(c, err)
		return nil
	}
	e.sp, e.p, e.release = sp, p, release
	localapi.PatientBody(c.w, c.r, s.opt.BodyTimes)
	limit := s.pageFileLimit(c.r.Context(), g, &c.p.User)
	c.r = c.r.WithContext(space.ContextWithMaxFile(c.r.Context(), limit))
	e.by = s.spaces.AuthorOf(c.user())
	e.by.MaxFile = limit
	return e
}

type sharedTyped struct {
	Prev    string  `json:"prev"`
	Mark    string  `json:"mark"`
	Chosen  bool    `json:"chosen"`
	BaseRev string  `json:"baseRev"`
	Title   *string `json:"title"`
	Body    *string `json:"body"`
}

// typedShared reads a text typed on a shared page, as it is saved: the header of
// its base with the title that was sent, and the body with every target put back.
func (s *server) typedShared(c *call, e *sharedEdit) (req sharedTyped, meta page.Meta, body string, ok bool) {
	if !s.readJSON(c.w, c.r, &req, false) {
		return req, nil, "", false
	}
	if req.Body == nil || req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A save needs body and baseRev, the rev of the page it started from.")
		return req, nil, "", false
	}
	if err := s.stillEdits(c, e); err != nil {
		s.failShared(c, err)
		return req, nil, "", false
	}
	meta, base, known := e.sp.TextAt(e.id, req.BaseRev)
	if !known {
		meta, base = e.p.Meta, e.p.Body
	}
	meta = meta.Clone()
	if req.Title != nil && strings.TrimSpace(*req.Title) != meta.Title() {
		if !e.g.Title {
			writeError(c.w, http.StatusForbidden, "no_permission", "Only people this page is shared with by name can change its title.")
			return req, nil, "", false
		}
		if i := meta.Index("title"); i >= 0 {
			meta[i].Value = strings.TrimSpace(*req.Title)
		} else {
			meta = append(meta, page.Field{Key: "title", Value: strings.TrimSpace(*req.Title)})
		}
	}
	h, _, err := s.hiderOf(c.r.Context(), c, e.sp, e.p, e.spaceID)
	if err != nil {
		s.failShared(c, err)
		return req, nil, "", false
	}
	others := []string{e.p.Body}
	d, err := s.drafts.Get(c.r.Context(), e.sp, e.spaceID, e.id, e.user, e.p.Rev)
	if err != nil {
		s.failShared(c, err)
		return req, nil, "", false
	}
	if d != nil {
		others = append(others, d.Body)
	}
	body, err = h.Back(export.Typed{Body: *req.Body, Folder: e.p.Folder, Base: base, Others: others, Given: s.sharedPages.given.of(e.key()),
		Uploads: func(rel string) bool { return s.sharedPages.uploads.has(e.key(), rel) }})
	if err != nil {
		s.failShared(c, err)
		return req, nil, "", false
	}
	return req, meta, body, true
}

func (s *server) putSharedPage(c *call) {
	e := s.editShared(c)
	if e == nil {
		return
	}
	defer e.release()
	req, meta, body, ok := s.typedShared(c, e)
	if !ok {
		return
	}
	if err := s.mayAdd(c.r.Context(), e.g, e.user, e.spaceID, e.id, int64(len(body)), false); err != nil {
		s.failShared(c, err)
		return
	}
	p, err := s.drafts.SaveFile(c.r.Context(), e.sp, e.spaceID, e.user, e.id, req.BaseRev, meta, body)
	s.answerSaved(c, e, p, err)
}

// lockSharedPage locks or unlocks the page, and changes nothing else of it.
func (s *server) lockSharedPage(c *call) {
	e := s.editShared(c)
	if e == nil {
		return
	}
	defer e.release()
	var req struct {
		Locked *bool `json:"locked"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Locked == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say with locked whether the page is to be locked: true or false.")
		return
	}
	err := s.stillEdits(c, e)
	if err == nil {
		err = s.mayAdd(c.r.Context(), e.g, e.user, e.spaceID, e.id, 0, false)
	}
	if err != nil {
		s.failShared(c, err)
		return
	}
	p, err := e.sp.Update(e.by, e.id, "", func(meta page.Meta, body string) (page.Meta, string, error) {
		i := meta.Index(lockKey)
		switch {
		case i >= 0 && *req.Locked:
			meta[i].Value = true
		case i >= 0:
			meta = append(meta[:i:i], meta[i+1:]...)
		case *req.Locked:
			meta = append(meta, page.Field{Key: lockKey, Value: true})
		}
		return meta, body, nil
	})
	s.answerSaved(c, e, p, err)
}

func (s *server) commitSharedDraft(c *call) {
	e := s.editShared(c)
	if e == nil {
		return
	}
	defer e.release()
	var req struct {
		Version string `json:"version"`
	}
	if !s.readJSON(c.w, c.r, &req, false) {
		return
	}
	if req.Version == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A commit needs version, the version of the draft to commit.")
		return
	}
	p, err := s.drafts.Commit(c.r.Context(), e.sp, e.spaceID, e.user, e.id, req.Version)
	s.answerSaved(c, e, p, err)
}

func (s *server) answerSaved(c *call, e *sharedEdit, p *space.Page, err error) {
	if err != nil {
		s.failEdit(c, e, err)
		return
	}
	s.countEdit(e.g.Tenant)
	if s.pub != nil {
		s.pub.Touch(e.spaceID)
	}
	out, err := s.sharedPageOf(c, e.g, e.sp, p, e.spaceID)
	if err != nil {
		s.failShared(c, err)
		return
	}
	out.TextRev, out.Merged = p.TextRev, p.Merged
	if out.TextRev == "" {
		out.TextRev = p.Rev
	}
	writeJSON(c.w, http.StatusOK, out)
}

func (s *server) putSharedDraft(c *call) {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	if g.GuestEdit {
		s.putGuestDraft(c, g)
		return
	}
	e := s.editSharedBy(c, g)
	if e == nil {
		return
	}
	defer e.release()
	req, meta, body, ok := s.typedShared(c, e)
	if !ok {
		return
	}
	ctx := c.r.Context()
	err := e.sp.CheckSaveSize(e.by, e.id, meta, body)
	if err == nil {
		err = s.spendEdit(ctx, e.g, e.user, e.spaceID, e.id, 1, 0, int64(len(body)), false)
	}
	if err != nil {
		s.failEdit(c, e, err)
		return
	}
	st, err := s.drafts.PutText(ctx, e.sp, e.spaceID, e.user, e.id, drafts.Text{Prev: req.Prev, BaseRev: req.BaseRev, Meta: meta, Body: body, Mark: req.Mark, Chosen: req.Chosen})
	if err != nil {
		s.failEdit(c, e, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Version string `json:"version"`
		BaseRev string `json:"baseRev"`
		Updated string `json:"updated"`
		Stale   bool   `json:"stale"`
	}{st.Version, st.BaseRev, rfc3339(st.Updated), st.Stale})
}

func (s *server) deleteSharedDraft(c *call) {
	if s.endKeptDraft(c) {
		return
	}
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	if g.GuestEdit {
		s.deleteGuestDraft(c)
		return
	}
	e := s.editSharedBy(c, g)
	if e == nil {
		return
	}
	defer e.release()
	q := c.r.URL.Query()
	if err := s.drafts.Delete(c.r.Context(), e.sp, e.spaceID, e.id, e.user, q.Get("version"), q.Get("rev")); err != nil {
		s.failEdit(c, e, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) postSharedAsset(c *call) {
	e := s.editShared(c)
	if e == nil {
		return
	}
	defer e.release()
	name := c.r.URL.Query().Get("name")
	if strings.TrimSpace(name) == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the file's name in the name parameter.")
		return
	}
	// The type first, by the rule of the page's space, then whether the server takes attachments at all.
	types := s.attachmentTypes(c.r.Context(), e.g.Tenant)
	if err := filetypes.Check(types, name); err != nil {
		s.fail(c.w, err)
		return
	}
	if s.refuseCritical(c, "upload_attachment") {
		return
	}
	ctx, limit := c.r.Context(), e.by.MaxFile
	if n := c.r.ContentLength; n > limit {
		tooLarge(c.w, limit, n, name)
		return
	}
	rc := http.NewResponseController(c.w)
	_ = rc.SetReadDeadline(time.Now().Add(sharedUploadTimeout))
	_ = rc.SetWriteDeadline(time.Now().Add(sharedUploadTimeout + time.Minute))
	body, err := filetypes.CheckReader(types, name, http.MaxBytesReader(c.w, c.r.Body, limit))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !s.mayAddAttachments(c, e.spaceID) {
		return
	}
	a, err := e.sp.PutAssetFrom(e.by, e.id, name, body, limit, func(size int64) error {
		if err := s.stillEdits(c, e); err != nil {
			return err
		}
		return s.mayAdd(ctx, e.g, e.user, e.spaceID, e.id, size, true)
	})
	if err != nil {
		var re *space.UploadReadError
		var big *http.MaxBytesError
		switch {
		case errors.As(err, &big):
			tooLarge(c.w, limit, 0, name)
		case errors.As(err, &re):
			localapi.BodyFailed(c.w, err)
		default:
			s.failEdit(c, e, err)
		}
		return
	}
	s.sharedPages.uploads.add(e.key(), a.Rel)
	s.countEdit(e.g.Tenant)
	status := http.StatusOK
	if a.Created {
		status = http.StatusCreated
	}
	writeJSON(c.w, status, struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}{"/" + a.Rel, a.Name, a.Size})
}

const sharedUploadTimeout = 10 * time.Minute

// failEdit answers an error of a change of a shared page. What the engine's
// answers would tell of the space (the page's header and folder in a conflict,
// the name of its file, its remote) is not said.
func (s *server) failEdit(c *call, e *sharedEdit, err error) {
	var (
		dc  *drafts.Conflict
		ce  *space.ConflictError
		ftl *space.FileTooLargeError
		ue  *space.UnavailableError
	)
	conflict := func(cur *space.Page, d *drafts.Draft, done *drafts.Committed) {
		out := struct {
			Error     string                  `json:"error"`
			Message   string                  `json:"message"`
			Current   sharedPageResp          `json:"current"`
			Draft     *sharedDraftResp        `json:"draft,omitempty"`
			Committed *localapi.CommittedResp `json:"committed,omitempty"`
		}{Error: "conflict", Message: "The page changed since you opened it; here is the current version.", Committed: localapi.ToCommittedResp(done)}
		var ferr error
		if out.Current, ferr = s.sharedTextOf(c, e.g, e.sp, cur, e.spaceID); ferr == nil && d != nil {
			out.Draft, ferr = s.sharedDraft(c, e.sp, cur, e.spaceID, d)
		}
		if ferr != nil {
			s.failShared(c, ferr)
			return
		}
		writeJSON(c.w, http.StatusConflict, out)
	}
	switch {
	case errors.As(err, &dc):
		conflict(dc.Current, dc.Draft, dc.Committed)
	case errors.As(err, &ce):
		conflict(ce.Current, nil, nil)
	case errors.As(err, &ftl):
		tooLarge(c.w, ftl.Limit, max(ftl.Size, 0), e.p.Meta.Title())
	case errors.As(err, &ue):
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The page cannot be changed right now; try again later.")
	default:
		s.failShared(c, err)
	}
}

type sharedDraftResp struct {
	Version string `json:"version"`
	BaseRev string `json:"baseRev"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Updated string `json:"updated"`
	Stale   bool   `json:"stale"`
	Merged  bool   `json:"merged,omitempty"`
	TextRev string `json:"textRev,omitempty"`
}

func (s *server) sharedDraft(c *call, sp *space.Space, p *space.Page, spaceID string, d *drafts.Draft) (*sharedDraftResp, error) {
	h, _, err := s.hiderOf(c.r.Context(), c, sp, p, spaceID)
	if err != nil {
		return nil, err
	}
	shown := h.Show(d.Body, p.Folder)
	s.sharedPages.given.add(editorKey(c.user().ID, spaceID, p.ID), shown.Given())
	return &sharedDraftResp{d.Version, d.BaseRev, d.Meta.Title(), shown.Body, rfc3339(d.Updated), d.Stale, d.Merged, d.TextRev}, nil
}

// ownFile is a file that only the caller's own text of the page uses: one they
// uploaded, or one their draft names.
func (s *server) ownFile(c *call, g spaces.PageGrounds, sp *space.Space, p *space.Page, spaceID, addr string) (string, error) {
	if g.GuestEdit {
		return s.guestFile(c, sp, p, spaceID, addr)
	}
	if !g.Edit {
		return "", nil
	}
	e := &sharedEdit{spaceID: spaceID, id: p.ID, user: c.user().ID}
	if strings.HasPrefix(addr, "assets/") && s.sharedPages.uploads.has(e.key(), addr) {
		return addr, nil
	}
	d, err := s.drafts.Get(c.r.Context(), sp, spaceID, p.ID, e.user, p.Rev)
	if err != nil || d == nil {
		return "", err
	}
	h, _, err := s.hiderOf(c.r.Context(), c, sp, p, spaceID)
	if err != nil {
		return "", err
	}
	_, files := h.Targets(d.Body, p.Folder)
	return files[addr], nil
}
