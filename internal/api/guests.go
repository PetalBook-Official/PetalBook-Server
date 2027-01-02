package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Editing a page without signing in (Core's docs/api.md, "Editing without signing in";
// spaces/guests.go has the texts and their limits). A guest has the pass of a link, with
// an id in it that says nothing of them, and may change the text of the page and nothing
// else: the routes here and sharedGrounds ask for both each time.

const (
	guestStoreAfter    = 10 // seconds between two stores of a text
	guestStoreAfterMax = 60 // the same when many wait
	guestStoresAtOnce  = 32 // stores that wait for their turn, on the whole server
	guestStoresOfAddr  = 4
	guestStoreWait     = 2 * time.Second
	guestStoreGap      = 200 * time.Millisecond // between two stores
	guestQuestionsHour = 60                     // picture questions made for one address
	guestHeldShown     = 200
	guestLogPage       = 50
	guestPagesShown    = 200
)

// guestGate lets one text of a guest be stored at a time and five in a second, so that
// they never keep the database from the people who have an account.
type guestGate struct {
	turn  chan struct{}
	asked *ratelimit.Bucket // picture questions, by address

	mu     sync.Mutex
	all    int
	byAddr map[string]int
	last   time.Time
}

func newGuestGate(now func() time.Time) *guestGate {
	return &guestGate{asked: ratelimit.NewBudget(20_000, guestQuestionsHour, time.Hour, now), turn: make(chan struct{}, 1), byAddr: map[string]int{}}
}

// enter waits for a turn; ok is false when there is none soon.
func (g *guestGate) enter(ctx context.Context, addr string) (done func(), ok bool) {
	g.mu.Lock()
	if g.all >= guestStoresAtOnce || g.byAddr[addr] >= guestStoresOfAddr {
		g.mu.Unlock()
		return nil, false
	}
	g.all++
	g.byAddr[addr]++
	g.mu.Unlock()
	leave := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.all--
		if g.byAddr[addr]--; g.byAddr[addr] <= 0 {
			delete(g.byAddr, addr)
		}
	}
	t := time.NewTimer(guestStoreWait)
	defer t.Stop()
	select {
	case g.turn <- struct{}{}:
	case <-t.C:
		leave()
		return nil, false
	case <-ctx.Done():
		leave()
		return nil, false
	}
	g.mu.Lock()
	rest := guestStoreGap - time.Since(g.last)
	g.mu.Unlock()
	if rest > 0 {
		time.Sleep(rest)
	}
	return func() {
		g.mu.Lock()
		g.last = time.Now()
		g.mu.Unlock()
		<-g.turn
		leave()
	}, true
}

// storeAfter is how long a guest waits between two stores: longer the more of them store.
func (g *guestGate) storeAfter() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return min(guestStoreAfterMax, guestStoreAfter+2*g.all)
}

// --- answers ------------------------------------------------------------------------

func guestKeyOf(guest string) string { return "guest:" + guest }

// failGuest answers an error of a guest's request.
func (s *server) failGuest(c *call, err error) {
	var (
		le *spaces.GuestLimitError
		we *spaces.GuestWaitError
	)
	switch {
	case errors.As(err, &le):
		msg := "Too many people are editing this page right now; try again later."
		if le.Reason == spaces.GuestsPaused {
			msg = "Editing without an account is paused on this page until somebody has looked at what was written."
		}
		writeJSON(c.w, http.StatusTooManyRequests, errorBody{Error: "guest_limit", Message: msg, Reason: le.Reason})
	case errors.As(err, &we):
		s.tooOften(c, we.Wait)
	case errors.Is(err, spaces.ErrGuestQuestion):
		if wait, ok := s.guestGate.asked.Take(s.clientAddr(c.r)); !ok {
			s.tooOften(c, wait)
			return
		}
		ch, err := s.auth.GuestQuestion()
		if err != nil {
			s.fail(c.w, err)
			return
		}
		writeJSON(c.w, http.StatusForbidden, struct {
			errorBody
			Captcha map[string]any `json:"captcha"`
		}{errorBody{Error: "captcha_required", Message: "Answer the picture question first."},
			map[string]any{"required": true, "provider": auth.CaptchaImage, "siteKey": "", "id": ch.ID, "image": ch.Image}})
	case errors.Is(err, spaces.ErrForbidden):
		guestMayRead(c)
	default:
		s.failShared(c, err)
	}
}

func guestMayRead(c *call) {
	writeError(c.w, http.StatusForbidden, "no_permission", "This page is shared with you to read.")
}

// --- a guest's own routes --------------------------------------------------------------

// guestPage opens the page of the request for a guest who may change it. ok is false once
// it has answered.
func (s *server) guestPage(c *call, g spaces.PageGrounds) (sp *space.Space, p *space.Page, release func(), ok bool) {
	sp, p, release, err := s.spaces.SharedPage(c.r.Context(), g, c.r.PathValue("space"), c.r.PathValue("id"))
	if err != nil {
		s.failShared(c, err)
		return nil, nil, nil, false
	}
	if !s.spaces.GuestMayEdit(g, sp, p) {
		release()
		guestMayRead(c)
		return nil, nil, nil, false
	}
	return sp, p, release, true
}

// enterAsGuest is POST /api/shared/{space}/{id}/guest: a place among those who edit.
func (s *server) enterAsGuest(c *call) {
	g, ok := s.sharedGrounds(c)
	if !ok {
		return
	}
	var req struct {
		Captcha *auth.CaptchaAnswer `json:"captcha"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	if !g.GuestEdit {
		guestMayRead(c)
		return
	}
	sp, p, release, ok := s.guestPage(c, g)
	if !ok {
		return
	}
	defer release()
	spaceID := c.r.PathValue("space")
	_, guest := s.passOf(c, spaceID, p.ID)
	if err := s.spaces.TakeGuestPlace(c.r.Context(), g, spaceID, p.ID, guest, s.clientAddr(c.r), s.auth.GuestAnswered(req.Captcha)); err != nil {
		s.failGuest(c, err)
		return
	}
	s.spaces.KeepGuestBase(sp, spaceID, p.ID, p.Rev, guest)
	writeJSON(c.w, http.StatusOK, map[string]int{"storeAfter": s.guestGate.storeAfter()})
}

// putGuestDraft is PUT …/draft of somebody without an account.
func (s *server) putGuestDraft(c *call, g spaces.PageGrounds) {
	ctx, spaceID := c.r.Context(), c.r.PathValue("space")
	localapi.PatientBody(c.w, c.r, s.opt.BodyTimes)
	var req struct {
		Prev    string  `json:"prev"`
		BaseRev string  `json:"baseRev"`
		Body    *string `json:"body"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, 2<<20) {
		return
	}
	if req.Body == nil || req.BaseRev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "A save needs body and baseRev, the rev of the page it started from.")
		return
	}
	sp, p, release, ok := s.guestPage(c, g)
	if !ok {
		return
	}
	defer release()
	link, guest := s.passOf(c, spaceID, p.ID)
	addr := s.clientAddr(c.r)
	err := s.spaces.SpendGuestStore(spaceID, p.ID, guest, addr, len(*req.Body))
	if err == nil {
		err = s.spaces.TakeGuestPlace(ctx, g, spaceID, p.ID, guest, addr, false)
	}
	if err != nil {
		s.failGuest(c, err)
		return
	}
	done, ok := s.guestGate.enter(ctx, addr)
	if !ok {
		c.w.Header().Set("Retry-After", "5")
		writeError(c.w, http.StatusServiceUnavailable, "busy", "Many people are writing at the moment; try again shortly.")
		return
	}
	defer done()
	body, err := s.guestTyped(c, sp, p, spaceID, guest, req.BaseRev, *req.Body)
	if err != nil {
		s.failGuest(c, err)
		return
	}
	if body == nil {
		writeError(c.w, http.StatusBadRequest, "guest_content", "Only somebody with an account can add a picture from another site, or add or change a diagram.")
		return
	}
	d, err := s.spaces.PutGuestText(ctx, sp, spaces.GuestText{SpaceID: spaceID, PageID: p.ID, GuestID: guest, LinkID: link, Addr: addr, Prev: req.Prev, BaseRev: req.BaseRev, Body: *body})
	var gc *spaces.GuestConflict
	var ftl *space.FileTooLargeError
	switch {
	case errors.As(err, &gc):
		s.guestConflict(c, g, sp, spaceID, guest, gc)
	case errors.As(err, &ftl):
		tooLarge(c.w, ftl.Limit, max(ftl.Size, 0), p.Meta.Title())
	case err != nil:
		s.failGuest(c, err)
	default:
		writeJSON(c.w, http.StatusOK, struct {
			Version    string `json:"version"`
			BaseRev    string `json:"baseRev"`
			Updated    string `json:"updated"`
			Stale      bool   `json:"stale"`
			StoreAfter int    `json:"storeAfter"`
		}{d.Version, d.BaseRev, rfc3339(d.Updated), d.Stale, s.guestGate.storeAfter()})
	}
}

// guestTyped is a text a guest typed, as it is stored: every target it was given put back.
// nil for one with a picture from another host or a diagram (addsFarPicture) that the
// page does not have.
func (s *server) guestTyped(c *call, sp *space.Space, p *space.Page, spaceID, guest, baseRev, typed string) (*string, error) {
	if len(typed) > 2*spaces.MaxGuestText { // what was hidden from the guest takes less than that
		return nil, &space.FileTooLargeError{Limit: spaces.MaxGuestText, Size: int64(len(typed))}
	}
	_, base, known := sp.TextAt(p.ID, baseRev)
	if !known {
		base = p.Body
	}
	h, _, err := s.hiderOf(c.r.Context(), nil, sp, p, spaceID)
	if err != nil {
		return nil, err
	}
	h.Own = func(host string) bool { return s.hostOfApp(c, host) }
	others := []string{p.Body}
	d, err := store.GetGuestDraft(c.r.Context(), s.opt.Store.Q(), spaceID, p.ID, guest)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if d != nil {
		others = append(others, d.Body)
	}
	body, err := h.Back(export.Typed{Body: typed, Folder: p.Folder, Base: base, Others: others, Given: s.sharedPages.given.of(editorKey(guestKeyOf(guest), spaceID, p.ID))})
	if err != nil {
		return nil, err
	}
	// Only what the page shows, or did at its base, is not new: the guest's own text has passed here.
	if addsFarPicture(body, base, p.Body) {
		return nil, nil
	}
	return &body, nil
}

func (s *server) guestConflict(c *call, g spaces.PageGrounds, sp *space.Space, spaceID, guest string, gc *spaces.GuestConflict) {
	p, err := sp.Get(c.r.PathValue("id"))
	if err != nil {
		s.failShared(c, err)
		return
	}
	out := struct {
		Error     string                  `json:"error"`
		Message   string                  `json:"message"`
		Current   sharedPageResp          `json:"current"`
		Draft     *sharedDraftResp        `json:"draft,omitempty"`
		Committed *localapi.CommittedResp `json:"committed,omitempty"`
	}{Error: "conflict", Message: "The page changed since you opened it; here is the current version.", Committed: localapi.ToCommittedResp(gc.Committed)}
	if out.Current, err = s.sharedTextOf(c, g, sp, p, spaceID); err == nil && gc.Draft != nil {
		out.Draft, err = s.guestDraftResp(c, sp, p, spaceID, guest, gc.Draft)
	}
	if err != nil {
		s.failShared(c, err)
		return
	}
	writeJSON(c.w, http.StatusConflict, out)
}

func (s *server) guestDraftResp(c *call, sp *space.Space, p *space.Page, spaceID, guest string, d *spaces.StoredGuestText) (*sharedDraftResp, error) {
	h, _, err := s.hiderOf(c.r.Context(), c, sp, p, spaceID)
	if err != nil {
		return nil, err
	}
	shown := h.Show(d.Shown, p.Folder)
	s.sharedPages.given.add(editorKey(guestKeyOf(guest), spaceID, p.ID), shown.Given())
	return &sharedDraftResp{Version: d.Version, BaseRev: d.Base, Title: p.Meta.Title(), Body: shown.Body, Updated: rfc3339(d.Updated), Stale: d.Stale || !d.Held.IsZero(), Merged: d.Merged, TextRev: d.TextRev}, nil
}

// keptOfGuest is the text that the guest of the request has of a page they can only read by
// now, nil when there is none. The database is not asked while no guest ever wrote.
func (s *server) keptOfGuest(c *call, sp *space.Space, p *space.Page, spaceID string) (*sharedDraftResp, error) {
	_, guest := s.passOf(c, spaceID, p.ID)
	if guest == "" {
		return nil, nil
	}
	if known, err := s.spaces.GuestsKnown(c.r.Context()); err != nil || !known {
		return nil, err
	}
	d, _, err := s.spaces.GuestTextOf(c.r.Context(), sp, p, spaceID, guest)
	if err != nil || d == nil {
		return nil, err
	}
	return s.guestDraftResp(c, sp, p, spaceID, guest, d)
}

func (s *server) deleteGuestDraft(c *call) {
	version := c.r.URL.Query().Get("version")
	if version == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say which text: version.")
		return
	}
	// Their own text, which they may take back also when the page takes nothing any more.
	_, guest := s.passOf(c, c.r.PathValue("space"), c.r.PathValue("id"))
	if err := s.spaces.DropGuestText(c.r.Context(), c.r.PathValue("space"), c.r.PathValue("id"), guest, version); err != nil {
		s.failGuest(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// guestAccess is what the page lets a guest do now, and the word for guestEdit: "", full
// (paused) or on.
func (s *server) guestAccess(c *call, g spaces.PageGrounds, h *export.Hider, sp *space.Space, p *space.Page, spaceID string) (access, state string, err error) {
	if !s.spaces.GuestMayEdit(g, sp, p) {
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
		return "read", "", nil
	}
	_, why, err := s.spaces.GuestPaused(c.r.Context(), g.Tenant, spaceID, p.ID)
	if err != nil {
		return "", "", err
	}
	if why != "" {
		return "read", "full", nil
	}
	return "edit", "on", nil
}

// --- for the people who can edit the page -----------------------------------------------

type heldTextResp struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	At      string `json:"at"`
	Until   string `json:"until"`
	Why     string `json:"why"`
	BaseRev string `json:"baseRev"`
	Body    string `json:"body"`
	// Base is the text the guest started from; nil when it is not known any more.
	Base *string `json:"base,omitempty"`
}

type guestMarkResp struct {
	Before string `json:"before"`
	Since  string `json:"since"`
	Last   string `json:"last"`
}

// getPageGuests is GET /api/spaces/{space}/pages/{id}/guests. It answers for a page that
// is gone too, whose texts are still there.
func (s *server) getPageGuests(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	ctx, q, spaceID := c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID
	mark, err := store.GetGuestMark(ctx, q, spaceID, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	room, paused, err := s.spaces.GuestPaused(ctx, c.sp.Info.TenantID, spaceID, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	held, err := store.HeldGuestDrafts(ctx, q, spaceID, id, guestHeldShown)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := struct {
		Mark    *guestMarkResp `json:"mark"`
		Paused  string         `json:"paused"`
		Waiting int            `json:"waiting"`
		Held    []heldTextResp `json:"held"`
	}{Paused: paused, Waiting: room.PageWaiting, Held: []heldTextResp{}}
	if mark.Before != "" {
		out.Mark = &guestMarkResp{mark.Before, rfc3339(mark.Since), rfc3339(mark.Last)}
	}
	for _, d := range held {
		h := heldTextResp{ID: d.GuestID, Version: d.Version, At: rfc3339(d.Held), Until: rfc3339(d.Held.Add(store.GuestHeldKeep)), Why: d.Why, BaseRev: d.BaseRev, Body: d.Body}
		if _, base, ok := c.sp.Space.TextAt(id, d.BaseRev); ok {
			h.Base = &base
		}
		out.Held = append(out.Held, h)
	}
	writeJSON(c.w, http.StatusOK, out)
}

// checkPageGuests takes the mark away for somebody who looked at the page at rev.
func (s *server) checkPageGuests(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	var req struct {
		Rev string `json:"rev"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Rev == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say which version you looked at: rev.")
		return
	}
	ctx, q, spaceID := c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID
	mark, err := store.GetGuestMark(ctx, q, spaceID, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if mark.Before == "" {
		c.w.WriteHeader(http.StatusNoContent)
		return
	}
	// The mark first and the page after: what a guest writes in between is in the page then.
	p, err := c.sp.Space.Get(id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	cleared := false
	if p.Rev == req.Rev {
		if cleared, err = store.ClearGuestMark(ctx, q, spaceID, id, mark); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if !cleared {
		writeError(c.w, http.StatusConflict, "conflict", "The page changed since; look at it again.")
		return
	}
	s.auditPage(c, id, "guest_changes_checked", map[string]any{})
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) allowMoreGuests(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	if err := store.AllowMoreGuests(c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID, id); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) deleteHeldGuestText(c *call) {
	id, ok := s.pageID(c)
	if !ok {
		return
	}
	version := c.r.URL.Query().Get("version")
	if version == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say which text: version.")
		return
	}
	// Only the text the caller saw: its guest may have put another in its place since.
	gone, err := store.DeleteHeldGuestDraft(c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID, id, c.r.PathValue("guest"), version)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if !gone {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such text.")
		return
	}
	s.auditPage(c, id, "guest_texts_deleted", map[string]any{"count": 1})
	c.w.WriteHeader(http.StatusNoContent)
}

type heldPlaceResp struct {
	Space  string `json:"space,omitempty"`
	Page   string `json:"page,omitempty"`
	Count  int    `json:"count"`
	Bytes  int64  `json:"bytes"`
	Oldest string `json:"oldest,omitempty"`
	// Paused is where no more of them are kept, "" for nowhere.
	Paused string `json:"paused,omitempty"`
}

func heldPlaces(l []store.HeldGuestTexts) []heldPlaceResp {
	out := []heldPlaceResp{}
	for _, h := range l {
		r := heldPlaceResp{Page: h.PageID, Count: h.Count, Bytes: h.Bytes}
		if !h.Oldest.IsZero() {
			r.Oldest = rfc3339(h.Oldest)
		}
		if h.PageID == "" {
			r.Space, r.Paused = h.SpaceID, spaces.GuestsPausedIn(h)
		} else {
			r.Paused = spaces.GuestsPausedOn(h)
		}
		out = append(out, r)
	}
	return out
}

// getSpaceGuests is the pages of the space that have held texts, also deleted ones, and
// those that guests wrote as much into as they may.
func (s *server) getSpaceGuests(c *call) {
	l, err := store.HeldGuestPages(c.r.Context(), s.opt.Store.Q(), c.sp.Info.ID, guestPagesShown)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"items": heldPlaces(l)})
}

// --- for administrators -----------------------------------------------------------------

// adminHeldGuests is the spaces with held texts, the fullest first: how many, and never
// what is in them; and when that was, for clearing no more than was seen.
func (s *server) adminHeldGuests(c *call) {
	at := s.now()
	l, err := store.HeldGuestSpaces(c.r.Context(), s.opt.Store.Q(), guestPagesShown)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	full, err := s.spaces.GuestsPausedAll(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"items": heldPlaces(l), "full": full, "at": at.UTC().Format("2006-01-02T15:04:05.000Z07:00")})
}

// adminDeleteHeldGuests deletes the held texts of a space up to a time the caller saw.
func (s *server) adminDeleteHeldGuests(c *call) {
	q := c.r.URL.Query()
	spaceID := q.Get("space")
	until, err := time.Parse(time.RFC3339, q.Get("until"))
	if spaceID == "" || err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say which space, and until when: space and until.")
		return
	}
	n, err := store.DeleteHeldGuestTexts(c.r.Context(), s.opt.Store.Q(), spaceID, until)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	tenant := "-"
	if t, err := store.SpaceTenantAny(c.r.Context(), s.opt.Store.Q(), spaceID); err == nil {
		tenant = t
	}
	s.audit(c, auth.AuditEvent{Kind: "guest_texts_deleted", Actor: c.user().ID, Tenant: tenant, Detail: map[string]any{"space": spaceID, "count": n}})
	writeJSON(c.w, http.StatusOK, map[string]int64{"deleted": n})
}

type guestLogResp struct {
	ID     string `json:"id"`
	At     string `json:"at"`
	Tenant string `json:"tenant"`
	Space  string `json:"space"`
	Page   string `json:"page"`
	Link   string `json:"link"`
	Guest  string `json:"guest"`
	Rev    string `json:"rev"`
	Bytes  int    `json:"bytes"`
	// IP is there for administrators of the site only.
	IP *string `json:"ip,omitempty"`
}

// adminGuestLog is the log of guests: of the whole site with the addresses for its own
// administrators, of one organisation without them for that one's.
func (s *server) adminGuestLog(c *call) {
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	before := c.r.URL.Query().Get("cursor")
	if len(before) > 64 || strings.ContainsFunc(before, func(r rune) bool { return r < '!' || r > '~' }) {
		writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
		return
	}
	rows, err := store.ListGuestLog(c.r.Context(), s.opt.Store.Q(), sc, before, guestLogPage+1)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	next := ""
	if len(rows) > guestLogPage {
		rows = rows[:guestLogPage]
		next = rows[guestLogPage-1].ID
	}
	site := c.siteWide(authz.TenantAuditRead)
	items := []guestLogResp{}
	for _, r := range rows {
		it := guestLogResp{ID: r.ID, At: rfc3339(r.At()), Tenant: r.TenantID, Space: r.SpaceID, Page: r.PageID, Link: r.LinkID, Guest: r.GuestID, Rev: r.Rev, Bytes: r.Bytes}
		if site {
			it.IP = &r.IP
		}
		items = append(items, it)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"items": items, "next": next})
}

// guestFile is a file that only the guest's own text of the page uses.
func (s *server) guestFile(c *call, sp *space.Space, p *space.Page, spaceID, addr string) (string, error) {
	_, guest := s.passOf(c, spaceID, p.ID)
	d, err := store.GetGuestDraft(c.r.Context(), s.opt.Store.Q(), spaceID, p.ID, guest)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	h, _, err := s.hiderOf(c.r.Context(), c, sp, p, spaceID)
	if err != nil {
		return "", err
	}
	_, files := h.Targets(d.Body, p.Folder)
	return files[addr], nil
}
