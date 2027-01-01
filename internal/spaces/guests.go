package spaces

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Editing a page without an account (Core's docs/api.md, "Editing without signing
// in"). A guest's text is stored first (store.GuestDraft) and written into the page
// by SweepGuestTexts, through the save every other change goes through, which merges.
// Two things hold here:
//
//   - No text is lost. One that cannot be merged, or whose writer may not write any
//     more, is held for the people who can edit the page. Where there is no room, a
//     new text is refused and the browser keeps it; nothing stored makes room.
//   - Nobody writes who may not. The page's access is asked under the space's lock
//     right before a store and a write, and whatever changes it waits for that lock
//     (PageSharingChanged), so that after its answer nothing of a guest goes in.
//
// While nobody uses it, it costs no query: waiting says whether there can be a text.

const (
	guestIdle     = 30 * time.Second
	guestMax      = 2 * time.Minute
	guestTick     = 15 * time.Second
	guestTurn     = 10 // texts written in one pass
	guestPlaceFor = 5 * time.Minute

	maxGuestText = 256 << 10
	maxGuestGrow = 64 << 10 // a text may be longer than the page by this

	guestHeldOfPage  = 20
	guestHeldInSpace = 100
	guestHeldAll     = 2000
	guestHeldBytes   = 200 << 20
	guestSpaceDay    = 20 << 20
	guestSiteDay     = 200 << 20
	guestLogRows     = 200_000 // above it a guest's writes share a row

	guestPlacesHour   = 120 // of one address
	guestPlacesAtOnce = 40
	guestDraftsMinute = 12
	guestAddrDrafts   = 300 // of one address in a minute
	guestAddrBytes    = 20 << 20
	maxGuestKeys      = 20_000
	guestWroteKept    = 10 * time.Minute
	guestRetry        = time.Minute
	guestQuotaRetry   = time.Hour
)

// Why there is no place for a guest, or nothing more is taken from one.
const (
	GuestsFullPage   = "page" // as many edit the page as may at once
	GuestsFullSite   = "site"
	GuestsPaused     = "full"  // texts wait for a person, or guests wrote as much as they may
	GuestPausedHeld  = "held"  // too many of the page's texts are held
	GuestPausedSpace = "space" // of the space's
	GuestPausedSite  = "site"  // of the whole site's
	GuestPausedSize  = "size"  // guests wrote as much into the page as they may
	GuestPausedQuota = "quota"
)

// ErrGuestQuestion asks a guest for the answer to a picture question first.
var ErrGuestQuestion = errors.New("a picture question has to be answered first")

// GuestLimitError: there is no room for the guest. Reason is one of GuestsFull… and
// Paused the cause of GuestsPaused.
type GuestLimitError struct{ Reason, Paused string }

func (e *GuestLimitError) Error() string { return "no room for a guest: " + e.Reason + " " + e.Paused }

// GuestWaitError: the guest, or their address, is too fast.
type GuestWaitError struct{ Wait time.Duration }

func (*GuestWaitError) Error() string { return "a guest asks too often" }

type guestKey struct{ space, page, guest string }

func (k guestKey) pageKey() pageKey { return pageKey{k.space, k.page} }

type guestPlace struct {
	addr string
	used time.Time
}

// guestWrote is a text that went into its page a short while ago.
type guestWrote struct {
	drafts.Committed
	at time.Time
}

// guests is what the manager keeps in memory of the people who edit without an account.
// Its locks are taken before every other of the manager's.
type guests struct {
	locks   [64]sync.Mutex // by space: held through the last check and the write
	waiting atomic.Bool    // a stored text may be waiting

	mu      sync.Mutex
	places  map[guestKey]*guestPlace
	wrote   map[guestKey]guestWrote
	told    map[pageKey]time.Time // when it was last logged that the page is paused
	logged  int                   // rows of the log, -1 until they are counted
	took    *ratelimit.Bucket
	drafts  *ratelimit.Bucket
	byAddr  *ratelimit.Bucket
	bytes   *ratelimit.Bucket
	writes  *ratelimit.Bucket
	dayByte *ratelimit.Bucket // a space's, and under "" the site's
}

func newGuests(now func() time.Time) *guests {
	day := 24 * time.Hour
	g := &guests{places: map[guestKey]*guestPlace{}, wrote: map[guestKey]guestWrote{}, told: map[pageKey]time.Time{}, logged: -1,
		took:    ratelimit.NewBudget(maxGuestKeys, guestPlacesHour, time.Hour, now),
		drafts:  ratelimit.NewBudget(maxGuestKeys, guestDraftsMinute, time.Minute, now),
		byAddr:  ratelimit.NewBudget(maxGuestKeys, guestAddrDrafts, time.Minute, now),
		bytes:   ratelimit.NewBudget(maxGuestKeys, guestAddrBytes, time.Minute, now),
		writes:  ratelimit.NewBudget(maxGuestKeys, 1, time.Hour, now),
		dayByte: ratelimit.NewBudget(maxGuestKeys, guestSpaceDay, day, now)}
	g.waiting.Store(true) // until a pass found none
	return g
}

func (g *guests) lock(spaceID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(spaceID))
	return &g.locks[h.Sum32()%uint32(len(g.locks))]
}

// settle returns once no write of a guest into the space is under way that began
// before it was called.
func (g *guests) settle(spaceID string) {
	l := g.lock(spaceID)
	l.Lock()
	l.Unlock() //nolint:staticcheck // waiting is all it is for
}

// GuestsSettled is called after the commit of a change of the settings that may keep
// guests out: when it returns, nothing of theirs is on its way into a page any more.
func (m *Manager) GuestsSettled() {
	for i := range m.guests.locks {
		m.guests.locks[i].Lock()
		m.guests.locks[i].Unlock() //nolint:staticcheck // as settle
	}
}

func asGuest(string) (string, bool) { return "", false }

// guestsKeptOut says whether the page itself keeps guests from changing it: its space
// follows a repository of somebody's, or it is on the public site.
func guestsKeptOut(sp *space.Space, p *space.Page) bool {
	on, _ := space.Public(p.Meta)
	return on || sp.IsRemote() || p.Meta.Newer()
}

// GuestMayEdit says whether the holder of a pass may change the page now.
func (m *Manager) GuestMayEdit(g PageGrounds, sp *space.Space, p *space.Page) bool {
	return g.GuestEdit && !guestsKeptOut(sp, p)
}

// guestEntry asks the access of a guest again. Hold the space's lock.
func (m *Manager) guestEntry(ctx context.Context, sp *space.Space, link, spaceID, pageID string) (PageGrounds, *space.Page, error) {
	g, err := m.PageAccess(ctx, asGuest, link, spaceID, pageID)
	if err != nil {
		return g, nil, err
	}
	p, err := sp.Get(pageID)
	if errors.Is(err, space.ErrNotFound) {
		return g, nil, ErrNotFound
	}
	if err != nil {
		return g, nil, err
	}
	if !m.GuestMayEdit(g, sp, p) {
		return g, p, ErrForbidden
	}
	return g, p, nil
}

// --- places ------------------------------------------------------------------------

// freePlaces gives back the places nobody used for a while. Hold g.mu.
func (g *guests) freePlaces(now time.Time) {
	for k, p := range g.places {
		if now.Sub(p.used) >= guestPlaceFor {
			delete(g.places, k)
		}
	}
}

// GuestsEditing is how many guests change the page now.
func (m *Manager) GuestsEditing(spaceID, pageID string) int {
	g := m.guests
	g.mu.Lock()
	defer g.mu.Unlock()
	n, now := 0, m.opt.Now()
	for k, p := range g.places {
		if k.space == spaceID && k.page == pageID && now.Sub(p.used) < guestPlaceFor {
			n++
		}
	}
	return n
}

// TakeGuestPlace gives a guest a place among those who edit the page, or keeps the one
// they have. answered: they answered a picture question. Refused with a
// *GuestLimitError, a *GuestWaitError or ErrGuestQuestion.
func (m *Manager) TakeGuestPlace(ctx context.Context, pg PageGrounds, spaceID, pageID, guest, addr string, answered bool) error {
	g, k, now := m.guests, guestKey{spaceID, pageID, guest}, m.opt.Now()
	g.mu.Lock()
	if p := g.places[k]; p != nil && now.Sub(p.used) < guestPlaceFor {
		p.used, p.addr = now, addr
		g.mu.Unlock()
		return nil
	}
	g.mu.Unlock()
	most, _, err := settings.Of(m.opt.Store).GuestLimits(ctx)
	if err != nil {
		return err
	}
	room, paused, err := m.guestPaused(ctx, pg, spaceID, pageID)
	if err != nil {
		return err
	}
	if paused != "" {
		m.tellPaused(ctx, pg.Tenant, k.pageKey(), paused)
		return &GuestLimitError{GuestsPaused, paused}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.freePlaces(now)
	if g.places[k] != nil {
		return nil // taken by another request of theirs meanwhile
	}
	onPage, ofAddr := 0, 0
	byAddr := map[string]int{}
	for o, p := range g.places {
		byAddr[p.addr]++
		if o.pageKey() == k.pageKey() {
			onPage++
		}
	}
	ofAddr = byAddr[addr]
	if ofAddr >= guestPlacesAtOnce {
		return &GuestWaitError{guestPlaceFor}
	}
	// Who waits to be written counts as one who edits: they come back to the same rows.
	all := max(len(g.places), room.Waiting)
	full := ""
	switch {
	case onPage >= pg.rule.GuestsPerPage:
		full = GuestsFullPage
	case all >= most:
		full = GuestsFullSite
	}
	if !answered && (2*onPage >= pg.rule.GuestsPerPage || 2*all >= most) {
		return ErrGuestQuestion
	}
	var out guestKey
	if full != "" {
		// Somebody new does not wait for an address that holds many.
		var ok bool
		if out, ok = g.givesWay(full, k.pageKey(), byAddr, ofAddr); !ok || room.Waiting >= most {
			return &GuestLimitError{Reason: full}
		}
	}
	if wait, ok := g.took.Take(addr); !ok {
		return &GuestWaitError{wait}
	}
	if full != "" {
		delete(g.places, out)
	}
	g.places[k] = &guestPlace{addr, now}
	return nil
}

// givesWay is the place that goes to a newcomer whose address has mine places when there
// is none left: the one longest unused of the address that holds the most, which has to
// hold two more. Only a place is lost: a stored text stays, and is written.
func (g *guests) givesWay(full string, page pageKey, byAddr map[string]int, mine int) (out guestKey, ok bool) {
	most, used := mine+1, time.Time{}
	for k, p := range g.places {
		if full == GuestsFullPage && k.pageKey() != page {
			continue
		}
		if n := byAddr[p.addr]; n > most || n == most && ok && p.used.Before(used) {
			out, most, used, ok = k, n, p.used, true
		}
	}
	return out, ok
}

// guestPaused says why nothing more is taken from guests on the page, "" when it is. The
// page's own held texts stop it before the space's do, and those before the site's.
func (m *Manager) guestPaused(ctx context.Context, pg PageGrounds, spaceID, pageID string) (store.GuestRoom, string, error) {
	r, err := store.GetGuestRoom(ctx, m.opt.Store.Q(), spaceID, pageID)
	if err != nil {
		return r, "", err
	}
	why := pausedBy(r)
	if why == "" {
		var qe *QuotaError
		if err := m.CheckOutsideRoom(ctx, spaceID, pg.Tenant, maxGuestGrow, false); errors.As(err, &qe) {
			why = GuestPausedQuota
		} else if err != nil {
			return r, "", err
		}
	}
	return r, why, nil
}

func pausedBy(r store.GuestRoom) string {
	switch {
	case r.HeldOfPage >= guestHeldOfPage:
		return GuestPausedHeld
	case r.PageBytes >= r.PageBytesMax:
		return GuestPausedSize
	case r.HeldInSpace >= guestHeldInSpace:
		return GuestPausedSpace
	case r.Held >= guestHeldAll || r.HeldBytes >= guestHeldBytes:
		return GuestPausedSite
	}
	return ""
}

// GuestPaused is why guests are paused on a page of the space now, "" when they are not.
func (m *Manager) GuestPaused(ctx context.Context, tenant, spaceID, pageID string) (store.GuestRoom, string, error) {
	return m.guestPaused(ctx, PageGrounds{Tenant: tenant}, spaceID, pageID)
}

// tellPaused puts into the audit log that guests are paused on a page, once a day.
func (m *Manager) tellPaused(ctx context.Context, tenant string, k pageKey, why string) {
	g, now := m.guests, m.opt.Now()
	g.mu.Lock()
	for o, at := range g.told {
		if now.Sub(at) >= 24*time.Hour {
			delete(g.told, o)
		}
	}
	_, known := g.told[k]
	if !known {
		g.told[k] = now
	}
	g.mu.Unlock()
	if known {
		return
	}
	detail, _ := json.Marshal(map[string]any{"space": k.space, "page": k.page, "reason": why})
	if err := store.InsertAudit(context.WithoutCancel(ctx), m.opt.Store.Q(), []store.AuditRow{{ID: store.NewAuditID(now), At: now.UTC(),
		Kind: "guest_limit_reached", Detail: string(detail), TenantID: tenant}}); err != nil {
		m.log.Warn("could not log that guests are paused on a page", "space", k.space, "error", err)
	}
}

// --- a guest's own text ------------------------------------------------------------

// GuestText is a text a guest sends: with every target as it is in the space.
type GuestText struct {
	SpaceID, PageID, GuestID string
	LinkID, Addr             string
	Prev, BaseRev, Body      string
}

// StoredGuestText is the text of a guest as it is stored, and for a page that somebody
// else changed since.
type StoredGuestText struct {
	store.GuestDraft
	// Stale: it does not merge with the page as it is now.
	Stale bool
	// Shown is the text merged with what others saved since, at the rev Base.
	Shown, Base string
	Merged      bool
	TextRev     string
}

// GuestConflict: the stored text is not the one the guest meant to replace. Draft is what
// is stored, Committed what was written into the page; nil for none.
type GuestConflict struct {
	Draft     *StoredGuestText
	Committed *drafts.Committed
}

func (*GuestConflict) Error() string { return "the guest's text is another one" }

func (m *Manager) shownGuestText(sp *space.Space, p *space.Page, d *store.GuestDraft, show bool) *StoredGuestText {
	out := &StoredGuestText{GuestDraft: *d, Shown: d.Body, Base: d.BaseRev}
	if d.BaseRev == p.Rev {
		return out
	}
	meta, _, ok := sp.TextAt(d.PageID, d.BaseRev)
	if !ok {
		out.Stale = true
		return out
	}
	if rev, _, body, ok := sp.Rebase(d.PageID, d.BaseRev, meta, d.Body); ok && rev == p.Rev {
		out.Shown, out.Base = body, rev
		return out
	}
	mg := sp.MergeDraft(d.PageID, d.BaseRev, meta, d.Body, show)
	if mg == nil || mg.Rev != p.Rev {
		out.Stale = true
		return out
	}
	out.Shown, out.Base, out.Merged, out.TextRev = mg.Body, mg.Rev, true, mg.TextRev
	return out
}

// GuestTextOf is the text the guest has of the page p, or what was written of theirs a
// short while ago; both nil for neither.
func (m *Manager) GuestTextOf(ctx context.Context, sp *space.Space, p *space.Page, spaceID, guest string) (*StoredGuestText, *drafts.Committed, error) {
	d, err := store.GetGuestDraft(ctx, m.opt.Store.Q(), spaceID, p.ID, guest)
	if errors.Is(err, store.ErrNotFound) {
		return nil, m.guests.wroteOf(guestKey{spaceID, p.ID, guest}, m.opt.Now()), nil
	}
	if err != nil {
		return nil, nil, err
	}
	return m.shownGuestText(sp, p, d, true), nil, nil
}

func (g *guests) wroteOf(k guestKey, now time.Time) *drafts.Committed {
	g.mu.Lock()
	defer g.mu.Unlock()
	if w, ok := g.wrote[k]; ok && now.Sub(w.at) < guestWroteKept {
		return &w.Committed
	}
	return nil
}

func (g *guests) setWrote(k guestKey, c drafts.Committed, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for o, w := range g.wrote {
		if now.Sub(w.at) >= guestWroteKept {
			delete(g.wrote, o)
		}
	}
	g.wrote[k] = guestWrote{c, now}
}

// spend takes what a store of n bytes costs the guest and their address.
func (g *guests) spend(k guestKey, addr string, n int) error {
	one := k.space + "/" + k.page + "/" + k.guest
	if wait, ok := g.drafts.Take(one); !ok {
		return &GuestWaitError{wait}
	}
	if wait, ok := g.byAddr.Take(addr); !ok {
		g.drafts.Give(one, 1)
		return &GuestWaitError{wait}
	}
	if wait, ok := g.bytes.TakeN(addr, max(n, 1)); !ok {
		g.drafts.Give(one, 1)
		g.byAddr.Give(addr, 1)
		return &GuestWaitError{wait}
	}
	return nil
}

// PutGuestText stores a guest's text, to be written into the page by a later pass.
// The guest has a place (TakeGuestPlace). Errors: ErrNotFound, ErrForbidden (the page
// does not let them change it any more), *GuestConflict, *GuestLimitError,
// *GuestWaitError and the engine's own for a text it would not save.
func (m *Manager) PutGuestText(ctx context.Context, sp *space.Space, in GuestText) (*StoredGuestText, error) {
	g, k, q := m.guests, guestKey{in.SpaceID, in.PageID, in.GuestID}, m.opt.Store.Q()
	if err := g.spend(k, in.Addr, len(in.Body)); err != nil {
		return nil, err
	}
	l := g.lock(in.SpaceID)
	l.Lock()
	defer l.Unlock()
	pg, p, err := m.guestEntry(ctx, sp, in.LinkID, in.SpaceID, in.PageID)
	if err != nil {
		return nil, err
	}
	if n := len(in.Body); n > maxGuestText || n > len(p.Body)+maxGuestGrow {
		return nil, &space.FileTooLargeError{Limit: min(maxGuestText, int64(len(p.Body)+maxGuestGrow)), Size: int64(n)}
	}
	if _, err := sp.CheckDraft(in.PageID, p.Meta, in.Body); err != nil {
		if errors.Is(err, space.ErrNotFound) {
			err = ErrNotFound
		}
		return nil, err
	}
	if in.Prev == "" {
		most, _, err := settings.Of(m.opt.Store).GuestLimits(ctx)
		if err != nil {
			return nil, err
		}
		room, paused, err := m.guestPaused(ctx, pg, in.SpaceID, in.PageID)
		if err != nil {
			return nil, err
		}
		if paused != "" {
			m.tellPaused(ctx, pg.Tenant, k.pageKey(), paused)
			return nil, &GuestLimitError{GuestsPaused, paused}
		}
		if room.Waiting >= most {
			return nil, &GuestLimitError{Reason: GuestsFullSite}
		}
	}
	if in.Prev != "" {
		// One that may be in the page already is not simply replaced.
		switch had, err := store.GetGuestDraft(ctx, q, in.SpaceID, in.PageID, in.GuestID); {
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return nil, err
		case err == nil && had.Held.IsZero() && had.Due.UnixMilli() == 0:
			m.endMarked(ctx, sp, k, had)
			draft, done, err := m.GuestTextOf(ctx, sp, p, in.SpaceID, in.GuestID)
			if err != nil {
				return nil, err
			}
			return nil, &GuestConflict{draft, done}
		}
	}
	g.waiting.Store(true) // before the row is there, so that no pass misses it
	d, err := store.PutGuestDraft(ctx, q, store.GuestDraft{SpaceID: in.SpaceID, PageID: in.PageID, GuestID: in.GuestID, LinkID: in.LinkID,
		BaseRev: in.BaseRev, Body: in.Body, Updated: m.opt.Now().UTC().Truncate(time.Millisecond)}, in.Prev, guestIdle, guestMax)
	var dc *store.GuestDraftConflict
	if errors.As(err, &dc) {
		out := &GuestConflict{}
		if dc.Current != nil {
			out.Draft = m.shownGuestText(sp, p, dc.Current, true)
		} else {
			out.Committed = g.wroteOf(k, m.opt.Now())
		}
		return nil, out
	}
	if err != nil {
		return nil, err
	}
	if in.Prev == "" {
		m.logGuest(ctx, store.GuestLogRow{TenantID: pg.Tenant, SpaceID: in.SpaceID, PageID: in.PageID, LinkID: in.LinkID, GuestID: in.GuestID, IP: in.Addr})
	}
	return m.shownGuestText(sp, p, d, false), nil
}

// DropGuestText discards a guest's own text at that version; ErrNotFound when it is not
// what is stored.
func (m *Manager) DropGuestText(ctx context.Context, spaceID, pageID, guest, version string) error {
	l := m.guests.lock(spaceID)
	l.Lock()
	defer l.Unlock()
	ok, err := store.DeleteGuestDraft(ctx, m.opt.Store.Q(), spaceID, pageID, guest, version)
	if err == nil && !ok {
		err = ErrNotFound
	}
	return err
}

// logGuest adds a row to the log of guests; what fails is not worth a text.
func (m *Manager) logGuest(ctx context.Context, r store.GuestLogRow) {
	ctx, g := context.WithoutCancel(ctx), m.guests
	g.mu.Lock()
	n := g.logged
	g.mu.Unlock()
	if n < 0 {
		var err error
		if n, err = store.CountGuestLog(ctx, m.opt.Store.Q()); err != nil {
			m.log.Warn("could not count the log of guests", "error", err)
			n = 0
		}
		g.mu.Lock()
		if g.logged < 0 {
			g.logged = n
		}
		g.mu.Unlock()
	}
	added, err := store.LogGuest(ctx, m.opt.Store.Q(), r, n >= guestLogRows, m.opt.Now())
	if err != nil {
		m.log.Warn("could not log a guest", "space", r.SpaceID, "error", err)
	}
	if added {
		g.mu.Lock()
		g.logged++
		g.mu.Unlock()
	}
}

// --- writing them into their pages ---------------------------------------------------

// RunGuests writes the texts of guests into their pages until ctx ends.
func (m *Manager) RunGuests(ctx context.Context) {
	if m.single != nil {
		return
	}
	t := time.NewTicker(guestTick)
	defer t.Stop()
	for {
		if err := m.SweepGuestTexts(ctx); err != nil && ctx.Err() == nil {
			m.log.Warn("could not look for the texts of guests", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepGuestTexts writes the texts that are due, some of them in one pass: the spaces take
// turns, so that one with many keeps nobody else's waiting.
func (m *Manager) SweepGuestTexts(ctx context.Context) error {
	g := m.guests
	if m.single != nil || !g.waiting.Swap(false) {
		return nil
	}
	// There are at most as many as may wait; more only by several servers at once.
	l, err := store.WaitingGuestDrafts(ctx, m.opt.Store.Q(), 1000)
	if err != nil || len(l) > 0 {
		g.waiting.Store(true)
	}
	if err != nil {
		return err
	}
	now := m.opt.Now()
	var order []string
	of := map[string][]guestKey{}
	for _, d := range l {
		if d.Due.After(now) {
			break
		}
		if of[d.SpaceID] == nil {
			order = append(order, d.SpaceID)
		}
		of[d.SpaceID] = append(of[d.SpaceID], guestKey{d.SpaceID, d.PageID, d.GuestID})
	}
	for n := 0; n < guestTurn; {
		did := false
		for _, id := range order {
			if len(of[id]) == 0 || n >= guestTurn {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			m.writeGuestText(ctx, of[id][0])
			of[id], did = of[id][1:], true
			n++
		}
		if !did {
			break
		}
	}
	return nil
}

// writeGuestText writes one text into its page, holds it, or puts it off.
//
// The text is marked before the page is written (due 0) and deleted after. One that is
// found with the mark was on its way when a process ended: it is not written again, which
// could bring back what somebody took out since. It is done when the page has it, and
// held otherwise.
func (m *Manager) writeGuestText(ctx context.Context, k guestKey) {
	q, g := m.opt.Store.Q(), m.guests
	bk, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	sp, release, err := m.AcquireQuiet(ctx, k.space)
	gone := errors.Is(err, ErrNotFound) || errors.Is(err, ErrDisabled)
	if err != nil && !gone {
		if ctx.Err() == nil {
			m.log.Warn("could not open the space of a guest's text; it waits", "space", k.space, "error", err)
			m.delayGuest(bk, k, guestRetry)
		}
		return
	}
	if !gone {
		defer release()
	}
	l := g.lock(k.space)
	l.Lock()
	defer l.Unlock()
	d, err := store.GetGuestDraft(ctx, q, k.space, k.page, k.guest)
	if err != nil || !d.Held.IsZero() || d.Due.After(m.opt.Now()) {
		return // replaced, discarded or put off since
	}
	hold := func(why string) {
		if _, err := store.HoldGuestDraft(bk, q, *d, why, m.opt.Now()); err != nil {
			m.log.Warn("could not hold a guest's text; it waits", "space", k.space, "page", k.page, "error", err)
		}
	}
	later := func(wait time.Duration) {
		if err := store.DelayGuestDraft(bk, q, *d, m.opt.Now().Add(wait)); err != nil {
			m.log.Warn("could not put off a guest's text", "space", k.space, "page", k.page, "error", err)
		}
	}
	if gone {
		hold(store.GuestHeldAccess)
		return
	}
	if d.Due.UnixMilli() == 0 {
		m.endMarked(bk, sp, k, d)
		return
	}
	pg, p, err := m.guestEntry(ctx, sp, d.LinkID, k.space, k.page)
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrForbidden):
		hold(store.GuestHeldAccess)
		return
	case err != nil:
		if ctx.Err() == nil {
			m.log.Warn("could not ask whether a guest may still write; the text waits", "space", k.space, "error", err)
			later(guestRetry)
		}
		return
	}
	size := len(d.Body)
	var qe *QuotaError
	if err := m.CheckOutsideRoom(ctx, k.space, pg.Tenant, int64(size), false); errors.As(err, &qe) {
		later(guestQuotaRetry)
		return
	} else if err != nil {
		later(guestRetry)
		return
	}
	give, wait, ok := g.takeWrite(k.space, size, pg.rule.GuestWrites)
	if !ok {
		later(max(wait, guestTick))
		return
	}
	// A base nobody knows any more: the save says what becomes of the text.
	meta, _, known := sp.TextAt(k.page, d.BaseRev)
	if !known {
		meta = p.Meta
	}
	if err := store.DelayGuestDraft(bk, q, *d, time.UnixMilli(0)); err != nil {
		give()
		return
	}
	id := GuestIdentity()
	saved, err := sp.Save(space.Author{Name: id.Name, Email: id.Email, Via: viaLink}, k.page, d.BaseRev, meta, d.Body)
	var (
		ce  *space.ConflictError
		inv *space.InvalidError
		ue  *space.UnavailableError
		ftl *space.FileTooLargeError
	)
	if errors.As(err, &ce) {
		if cur, same, eerr := sp.Equivalent(k.page, d.BaseRev, meta, d.Body); eerr == nil && same {
			saved, err = cur, nil
		}
	}
	if err != nil {
		give()
	}
	switch {
	case err == nil:
		m.guestTextDone(bk, k, d, saved, p.Rev, &pg)
	case errors.As(err, &ce):
		hold(store.GuestHeldConflict)
	case errors.Is(err, space.ErrNotFound):
		hold(store.GuestHeldAccess)
	case errors.Is(err, space.ErrNewerFormat), errors.As(err, &inv), errors.As(err, &ftl):
		hold(store.GuestHeldContent)
	case errors.As(err, &ue):
		later(guestQuotaRetry)
	default:
		m.log.Warn("could not write a guest's text into its page; it is tried again", "space", k.space, "page", k.page, "error", err)
		later(guestRetry)
	}
}

// endMarked ends a text that has the mark (writeGuestText). Whether the page has it is asked
// whoever may write now: nothing is written. Hold the space's lock.
func (m *Manager) endMarked(ctx context.Context, sp *space.Space, k guestKey, d *store.GuestDraft) {
	if meta, _, ok := sp.TextAt(k.page, d.BaseRev); ok {
		if p, has, err := sp.HasText(k.page, d.BaseRev, meta, d.Body); err == nil && has {
			m.guestTextDone(ctx, k, d, p, "", nil)
			return
		}
	}
	if _, err := store.HoldGuestDraft(ctx, m.opt.Store.Q(), *d, store.GuestHeldConflict, m.opt.Now()); err != nil {
		m.log.Warn("could not hold a guest's text; it waits", "space", k.space, "page", k.page, "error", err)
	}
}

// viaLink is the Via of a change by somebody who has a link and no account.
const viaLink = "link"

// guestTextDone keeps what follows from a text that is in its page, and removes it. pg is
// nil when an earlier process wrote it.
func (m *Manager) guestTextDone(ctx context.Context, k guestKey, d *store.GuestDraft, p *space.Page, before string, pg *PageGrounds) {
	q, now := m.opt.Store.Q(), m.opt.Now()
	textRev := p.TextRev
	if textRev == "" {
		textRev = p.Rev
	}
	m.guests.setWrote(k, drafts.Committed{Version: d.Version, Rev: p.Rev, TextRev: textRev, Merged: p.Merged, MergedFrom: p.MergedFrom}, now)
	if pg != nil && p.Rev != before {
		if err := store.NoteGuestWrite(ctx, q, k.space, k.page, before, len(d.Body), now); err != nil {
			m.log.Warn("could not note that a guest changed a page", "space", k.space, "page", k.page, "error", err)
		}
		m.logGuest(ctx, store.GuestLogRow{TenantID: pg.Tenant, SpaceID: k.space, PageID: k.page, LinkID: d.LinkID, GuestID: k.guest, Rev: p.Rev, Bytes: len(d.Body), IP: m.guests.addrOf(k)})
	}
	if _, err := store.DeleteGuestDraft(ctx, q, k.space, k.page, k.guest, d.Version); err != nil {
		// It has the mark: the next pass finds it in the page.
		m.log.Warn("a guest's text is in its page and could not be removed; it is tried again", "space", k.space, "page", k.page, "error", err)
	}
}

func (g *guests) addrOf(k guestKey) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p := g.places[k]; p != nil {
		return p.addr
	}
	return ""
}

// delayGuest puts a text off that could not even be looked at.
func (m *Manager) delayGuest(ctx context.Context, k guestKey, wait time.Duration) {
	d, err := store.GetGuestDraft(ctx, m.opt.Store.Q(), k.space, k.page, k.guest)
	if err == nil && d.Held.IsZero() && d.Due.UnixMilli() != 0 {
		err = store.DelayGuestDraft(ctx, m.opt.Store.Q(), *d, m.opt.Now().Add(wait))
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		m.log.Warn("could not put off a guest's text", "space", k.space, "error", err)
	}
}

// takeWrite takes a write of size bytes from what guests may write into the space and on
// the whole site; give puts it back.
func (g *guests) takeWrite(spaceID string, size, perHour int) (give func(), wait time.Duration, ok bool) {
	size = max(size, 1)
	// Two hours' worth can be saved up.
	if wait, ok = g.writes.TakeOf(spaceID, 1, 2*perHour, 2*time.Hour); !ok {
		return nil, wait, false
	}
	if wait, ok = g.dayByte.TakeN(spaceID, size); !ok {
		g.writes.GiveOf(spaceID, 1, 2*perHour)
		return nil, wait, false
	}
	if wait, ok = g.dayByte.TakeOf("", size, guestSiteDay, 24*time.Hour); !ok {
		g.writes.GiveOf(spaceID, 1, 2*perHour)
		g.dayByte.Give(spaceID, size)
		return nil, wait, false
	}
	return func() {
		g.writes.GiveOf(spaceID, 1, 2*perHour)
		g.dayByte.Give(spaceID, size)
		g.dayByte.GiveOf("", size, guestSiteDay)
	}, 0, true
}

// --- once a day ------------------------------------------------------------------------

// sweepGuests deletes the old rows of the log and the held texts whose time is over.
func (m *Manager) sweepGuests(ctx context.Context) error {
	_, days, err := settings.Of(m.opt.Store).GuestLimits(ctx)
	if err != nil {
		return err
	}
	now := m.opt.Now()
	if err := store.SweepGuests(ctx, m.opt.Store.Q(), now.AddDate(0, 0, -days), now); err != nil {
		return err
	}
	m.guests.mu.Lock()
	m.guests.logged = -1 // counted again at the next guest
	m.guests.mu.Unlock()
	return nil
}
