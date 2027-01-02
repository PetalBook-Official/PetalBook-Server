package spaces

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// One page open to more than its space, by its address (the organisation) or by
// a link (Core's docs/api.md, "Sharing one page, and links").
//
// Who may read such a page is decided here and nowhere else (PageAccess), from
// what is kept in memory: the standing of the page (store.PageStanding, one
// query on a miss, also for a page nobody shared) and, for a person, the link
// they opened it by. The settings' limit, a takedown, a disabled space and the
// end of the link are applied each time, never written. Whatever changes a row
// calls dropSpace, dropPage or dropUser after its commit; pageCache.gen keeps an answer
// read before such a change from being stored after it.

const (
	// maxPageStandings and maxPageOpeners bound the two caches.
	maxPageStandings = 200_000
	maxPageOpeners   = 200_000
	// MaxOpenersCounted is where the number of people who opened a link stops.
	MaxOpenersCounted = 1000
	// pageGoneDays is how long a page that is missing keeps its sharing, for a
	// history that comes back.
	pageGoneDays = 30
	// linkHoldDays is how long an opened link of a page for anyone keeps its
	// space on the server.
	linkHoldDays = 30
	// linkPurpose is what a link's key is sealed for.
	linkPurpose = "page-link:"
)

var (
	// ErrSignInRequired: the link is right and needs an account.
	ErrSignInRequired = errors.New("the link needs an account")
	// ErrLinkPassword: the link is right, asks for a password, and this was not it, or none.
	ErrLinkPassword = errors.New("the link needs its password")
	// ErrLinkPublic: a page on the public site and a password on its link exclude each other.
	ErrLinkPublic = errors.New("the page is on the public site")
	// ErrNoPermission: the change needs `manage` in the space.
	ErrNoPermission = errors.New("not allowed for this role")
)

type pageKey struct{ space, page string }

type pageEntry struct {
	key pageKey
	st  store.PageStanding
	at  uint64 // a number no other entry has
}

// opener is what a person has of a page themselves: the link they opened it by,
// and whether it is shared with them by name. It holds as long as the page's
// standing it was read beside is the one that is kept (at): whatever drops that
// drops it too, for everybody.
type opener struct {
	pass        string // store.LinkPass
	blocked     bool
	named, edit bool
	at          uint64
}

type openerSet struct {
	user  string
	pages map[pageKey]opener
}

// pageCache has a lock of its own, which is taken last (after Manager.mu).
type pageCache struct {
	mu       sync.Mutex
	gen      uint64
	entries  uint64                              // how many were made
	pages    map[string]map[string]*list.Element // space, page
	pageLRU  *list.List                          // of *pageEntry
	users    map[string]*list.Element
	userLRU  *list.List // of *openerSet
	openings int
}

func newPageCache() *pageCache {
	return &pageCache{pages: map[string]map[string]*list.Element{}, pageLRU: list.New(), users: map[string]*list.Element{}, userLRU: list.New()}
}

func (c *pageCache) page(k pageKey) (st store.PageStanding, gen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.pages[k.space][k.page]; el != nil {
		c.pageLRU.MoveToFront(el)
		return el.Value.(*pageEntry).st, c.gen, true
	}
	return store.PageStanding{}, c.gen, false
}

func (c *pageCache) putPage(k pageKey, st store.PageStanding, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen || c.pages[k.space][k.page] != nil {
		return
	}
	if c.pages[k.space] == nil {
		c.pages[k.space] = map[string]*list.Element{}
	}
	c.entries++
	c.pages[k.space][k.page] = c.pageLRU.PushFront(&pageEntry{k, st, c.entries})
	for c.pageLRU.Len() > maxPageStandings {
		c.removePage(c.pageLRU.Back())
	}
}

func (c *pageCache) removePage(el *list.Element) {
	k := el.Value.(*pageEntry).key
	c.pageLRU.Remove(el)
	delete(c.pages[k.space], k.page)
	if len(c.pages[k.space]) == 0 {
		delete(c.pages, k.space)
	}
}

func (c *pageCache) dropSpace(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for _, el := range c.pages[id] {
		c.pageLRU.Remove(el)
	}
	delete(c.pages, id)
}

func (c *pageCache) dropPage(k pageKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if el := c.pages[k.space][k.page]; el != nil {
		c.removePage(el)
	}
}

func (c *pageCache) opener(user string, k pageKey) (o opener, gen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.users[user]; el != nil {
		c.userLRU.MoveToFront(el)
		o, ok = el.Value.(*openerSet).pages[k]
	}
	of := c.pages[k.space][k.page]
	return o, c.gen, ok && of != nil && of.Value.(*pageEntry).at == o.at
}

func (c *pageCache) putOpener(user string, k pageKey, o opener, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	of := c.pages[k.space][k.page]
	if c.gen != gen || of == nil {
		return
	}
	o.at = of.Value.(*pageEntry).at
	el := c.users[user]
	if el == nil {
		el = c.userLRU.PushFront(&openerSet{user, map[pageKey]opener{}})
		c.users[user] = el
	}
	set := el.Value.(*openerSet)
	if _, had := set.pages[k]; !had {
		c.openings++
	}
	set.pages[k] = o
	for c.openings > maxPageOpeners {
		c.removeUser(c.userLRU.Back())
	}
}

func (c *pageCache) removeUser(el *list.Element) {
	set := el.Value.(*openerSet)
	c.userLRU.Remove(el)
	delete(c.users, set.user)
	c.openings -= len(set.pages)
}

func (c *pageCache) dropUser(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if el := c.users[id]; el != nil {
		c.removeUser(el)
	}
}

// PageSharingChanged forgets what is kept of a space's pages: after the commit
// of anything that changes who they are open to, the space's organisation or an
// administrator's takedown.
// When it returns, no text of a guest whom the change keeps out is on its way into a page any more.
func (m *Manager) PageSharingChanged(spaceID string) {
	m.pages.dropSpace(spaceID)
	m.guests.settle(spaceID)
}

func (m *Manager) pageStanding(ctx context.Context, k pageKey) (store.PageStanding, error) {
	st, gen, ok := m.pages.page(k)
	if ok {
		return st, nil
	}
	m.at("pages.miss")
	st, err := store.GetPageStanding(ctx, m.opt.Store.Q(), k.space, k.page)
	if errors.Is(err, store.ErrNotFound) {
		return st, ErrNotFound
	}
	if err != nil {
		return st, err
	}
	m.at("pages.read")
	m.pages.putPage(k, st, gen)
	return st, nil
}

func (m *Manager) openerOf(ctx context.Context, userID string, k pageKey) (opener, error) {
	o, gen, ok := m.pages.opener(userID, k)
	if ok {
		return o, nil
	}
	pass, blocked, err := store.GetOpener(ctx, m.opt.Store.Q(), k.space, k.page, userID)
	if err != nil {
		return opener{}, err
	}
	o = opener{pass: pass, blocked: blocked}
	if o.named, o.edit, err = store.GetPageShare(ctx, m.opt.Store.Q(), k.space, k.page, userID); err != nil {
		return opener{}, err
	}
	m.pages.putOpener(userID, k, o, gen)
	return o, nil
}

// hasOrg says whether the page's space belongs to an organisation whose people
// a page can be opened to.
func hasOrg(st store.PageStanding) bool {
	return !st.Personal && st.TenantID != store.DefaultTenantID
}

// clampStep is what a stored choice comes to under the settings' limit and a
// takedown.
func clampStep(stored, max settings.Step, st store.PageStanding) settings.Step {
	s := min(stored, max)
	if st.TakenDown {
		s = min(s, settings.StepOrganization)
	}
	if s == settings.StepOrganization && !hasOrg(st) {
		return settings.StepMembers
	}
	return s
}

// stepNow is the step in effect, and the rule of the settings; the zero rule
// (nothing opens, by name neither) for a page nobody shared, and for a space or an
// organisation that is disabled.
func (m *Manager) stepNow(ctx context.Context, k pageKey, st store.PageStanding) (settings.Step, settings.PageRule, error) {
	none := settings.PageRule{}
	if st.OpenTo == store.OpenToMembers && !st.Named && !st.Invited || m.opt.Store.TenantDisabled(st.TenantID) {
		return settings.StepMembers, none, nil
	}
	if err := m.loadDisabled(ctx); err != nil {
		return settings.StepMembers, none, err
	}
	m.mu.Lock()
	off := m.disabled[k.space]
	m.mu.Unlock()
	if off {
		return settings.StepMembers, none, nil
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, st.TenantID)
	if err != nil {
		return settings.StepMembers, none, err
	}
	return clampStep(settings.StepOf(st.OpenTo), rule.Max, st), rule, nil
}

func (m *Manager) linkOpen(st store.PageStanding) bool {
	return st.LinkID != "" && (st.Ends == 0 || m.opt.Now().UnixMilli() < st.Ends)
}

// Reader says who a request reads as in an organisation: the person ("" for one
// who is not signed in, or whose session counts for nothing there), and whether
// their session may act in it.
type Reader func(tenant string) (userID string, entered bool)

// PageGrounds is why somebody may read a page (at least one of Space, Named, Org,
// Link and Guest is set), and what more they may do.
type PageGrounds struct {
	Tenant string // the space's
	Space  bool   // they can read the space itself, as its people or by its link
	Write  bool   // and write in it
	Named  bool   // the page is shared with them by name
	Org    bool   // they stand in the space's organisation, which the page is open to
	Link   bool   // they opened it by the link it has
	// Entered: the session may act in the organisation. With Org alone the
	// caller asks the organisation's proof first.
	Entered bool
	Guest   bool // they hold a pass of the link, and it is open to anyone
	// Edit: the page, not the space, lets them change it; Title: the title too.
	Edit, Title bool
	// Outside: they are not of the space's organisation. Budget: from outside, and
	// editing by a link only.
	Outside, Budget bool
	// LinkWrite: Write is by the link of the whole space and by nothing else.
	LinkWrite bool
	// EditByPassword: they cannot edit the page, and could by its link with its password.
	EditByPassword bool
	// GuestEdit: they are nobody in particular, and the page lets such people change its text.
	// What the page itself says against it is asked beside this (guestsKeptOut).
	GuestEdit bool
	rule      settings.PageRule
	st        store.PageStanding
}

// NeedsProof says that the organisation's own proof is asked before the page is
// given.
func (g PageGrounds) NeedsProof() bool { return !g.Space && !g.Link && !g.Guest && !g.Outside }

// PageAccess says why the reader or the holder
// of the pass (store.LinkPass, "" for none) may read a page, ErrNotFound
// when nothing lets them. Warm it makes no query.
func (m *Manager) PageAccess(ctx context.Context, who Reader, pass, spaceID, pageID string) (PageGrounds, error) {
	if m.single != nil || !page.ValidID(spaceID) || !page.ValidID(pageID) {
		return PageGrounds{}, ErrNotFound
	}
	k := pageKey{spaceID, pageID}
	st, err := m.pageStanding(ctx, k)
	if err != nil {
		return PageGrounds{}, err
	}
	out := PageGrounds{Tenant: st.TenantID, st: st}
	userID, entered := who(st.TenantID)
	out.Entered = entered
	var u *userCells
	if userID != "" {
		if u, err = m.userOf(ctx, userID); err != nil {
			return PageGrounds{}, err
		}
		ps, _, _, err := m.effective(ctx, u, spaceID)
		if err != nil {
			return PageGrounds{}, err
		}
		linked, err := m.linked(ctx, u, spaceID)
		if err != nil {
			return PageGrounds{}, err
		}
		out.LinkWrite = linked.Has(perm.Write) && !ps.Has(perm.Write)
		ps |= linked
		out.Space, out.Write = ps.Has(perm.Read), ps.Has(perm.Write)
	}
	step, rule, err := m.stepNow(ctx, k, st)
	if err != nil {
		return PageGrounds{}, err
	}
	byLink := step >= settings.StepSignedIn && m.linkOpen(st)
	now := store.LinkPass(st.LinkID, st.PassRev)
	guest := true
	if u != nil && !slices.Contains(u.suspended, st.TenantID) {
		at, in := u.standing(st.TenantID)
		insider := in && hasOrg(st)
		out.Outside = !insider
		out.Org = insider && step >= settings.StepOrganization
		var o opener
		if byLink || st.Named {
			if o, err = m.openerOf(ctx, userID, k); err != nil {
				return PageGrounds{}, err
			}
		}
		if byLink {
			guest = !o.blocked
			out.Link = !o.blocked && o.pass == now
		}
		out.Named = o.named && rule.Opens(insider)
		if rule.Edits(insider) && (!insider || at.ceiling.Has(perm.Write)) {
			// One of the organisation who has not proved themselves to it edits only what anybody with the link could.
			inside := !insider || entered
			out.Title = out.Named && o.edit && inside
			out.Edit = out.Title || st.Edit && (out.Org && inside || out.Link)
			out.Budget = out.Edit && !out.Title && !insider
			out.EditByPassword = byLink && st.Password && st.Edit && !o.blocked && !out.Edit && !out.Write
		}
	} else if u != nil {
		guest = false // suspended there: nothing while signed in
	}
	out.Guest = guest && byLink && step == settings.StepAnyone && pass != "" && pass == now
	out.GuestEdit = out.Guest && userID == "" && st.Edit && rule.EditAt(settings.StepAnyone)
	out.rule = rule
	if !out.Space && !out.Named && !out.Org && !out.Link && !out.Guest {
		return PageGrounds{}, ErrNotFound
	}
	return out, nil
}

// SharedPage reads a page for somebody PageAccess let in: the last commit. The
// caller releases the space. ErrNotFound when the page is gone, which is noted
// so that its sharing goes too in the end.
func (m *Manager) SharedPage(ctx context.Context, g PageGrounds, spaceID, pageID string) (*space.Space, *space.Page, func(), error) {
	sp, release, err := m.Acquire(ctx, spaceID)
	if errors.Is(err, ErrDisabled) {
		err = ErrNotFound
	}
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := sp.Get(pageID)
	if errors.Is(err, space.ErrNotFound) {
		release()
		if g.st.Kept && !g.st.Gone {
			m.notePage(ctx, spaceID, pageID, "", true)
		}
		return nil, nil, nil, ErrNotFound
	}
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	// Also when only one read found nothing (the page was being moved): the note of it goes.
	if t := p.Meta.String("title"); g.st.Kept && (g.st.Gone || t != g.st.Title) {
		m.notePage(ctx, spaceID, pageID, t, false)
	}
	return sp, p, release, nil
}

func (m *Manager) notePage(ctx context.Context, spaceID, pageID, title string, gone bool) {
	m.at("pages.note")
	if err := store.NotePage(context.WithoutCancel(ctx), m.opt.Store.Q(), spaceID, pageID, title, gone, m.opt.Now()); err != nil {
		m.log.Warn("could not note the title of a shared page", "space", spaceID, "error", err)
		return
	}
	m.pages.dropPage(pageKey{spaceID, pageID})
}

// --- links ---------------------------------------------------------------------

func hashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}

const linkAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newLink makes a link of a page and its key.
func (m *Manager) newLink(by, spaceID, pageID string, ends int64) (store.ShareLink, error) {
	var b [26]byte
	_, _ = rand.Read(b[:]) // does not fail
	id := make([]byte, 10)
	for i := range id {
		id[i] = linkAlphabet[b[i]&31]
	}
	key := base64.RawURLEncoding.EncodeToString(b[10:])
	sealed, err := m.opt.Secrets.Seal(spaceID, linkPurpose+string(id), []byte(key))
	if err != nil {
		return store.ShareLink{}, err
	}
	return store.ShareLink{ID: string(id), SpaceID: spaceID, PageID: pageID, KeyHash: hashKey(key), KeySealed: sealed, Ends: ends, CreatedBy: by}, nil
}

// OpenedLink is what a link opened: a page, or a whole space (PageID "").
type OpenedLink struct {
	SpaceID, PageID, LinkID string
	// Edit: they can write in the space (a whole space only).
	Edit bool
	// Guest: nobody is signed in; the caller gives a pass.
	Guest  bool
	Tenant string
	// Pass is what the guest's pass says of the link (store.LinkPass). Password: it has one.
	Pass     string
	Password bool
	// More: they have it by something else, and the link lets them edit with its password.
	More bool
}

// LinkTry is what somebody opens a link with.
type LinkTry struct {
	Key string
	// Pass is the pass (store.LinkPass) the request already has for a page, "" for none.
	Pass func(spaceID, pageID string) string
	// Typed: a password came. Who has the page by something else than the link is let
	// in without one, and with one gets what the link gives beside.
	Typed bool
	// Password checks what was typed against the hash of the link's password: nil
	// when it is right, ErrLinkPassword when not, or why it cannot be tried now. It is
	// not asked of who opened the link with the password it has now.
	Password func(ctx context.Context, linkID, hash string) error
}

func (t LinkTry) password(ctx context.Context, l store.ShareLink) error {
	if t.Password == nil {
		return ErrLinkPassword
	}
	return t.Password(ctx, l.ID, l.PassHash)
}

// OpenLink opens a link with its key, and keeps that the person did; one whose
// session has not proved itself to the organisation comes as an outsider does.
// ErrNotFound for every link that does not open,
// whatever the reason, ErrSignInRequired for the right key of a link that
// needs an account, and what try.Password says for one that asks for a password.
func (m *Manager) OpenLink(ctx context.Context, who Reader, id string, try LinkTry) (OpenedLink, error) {
	if m.single != nil || !page.ValidID(id) {
		return OpenedLink{}, ErrNotFound
	}
	q := m.opt.Store.Q()
	l, err := store.GetShareLink(ctx, q, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return OpenedLink{}, err
	}
	// The same work for a link that is not there and for a wrong key.
	right := subtle.ConstantTimeCompare([]byte(hashKey(try.Key)), []byte(l.KeyHash)) == 1
	if err != nil || !right {
		return OpenedLink{}, ErrNotFound
	}
	if l.PageID == "" {
		return m.openSpaceLink(ctx, who, l, try)
	}
	k := pageKey{l.SpaceID, l.PageID}
	st, err := m.pageStanding(ctx, k)
	if err != nil {
		return OpenedLink{}, err
	}
	userID, entered := who(st.TenantID)
	step, _, err := m.stepNow(ctx, k, st)
	if err != nil {
		return OpenedLink{}, err
	}
	if step < settings.StepSignedIn || st.LinkID != id || !m.linkOpen(st) {
		return OpenedLink{}, ErrNotFound
	}
	out := OpenedLink{SpaceID: l.SpaceID, PageID: l.PageID, LinkID: id, Guest: userID == "", Tenant: st.TenantID, Pass: store.LinkPass(id, l.PassRev), Password: l.PassHash != ""}
	note, ask := false, false
	if userID == "" {
		if step != settings.StepAnyone {
			return OpenedLink{}, ErrSignInRequired
		}
		ask = try.Pass == nil || try.Pass(l.SpaceID, l.PageID) != out.Pass
	} else {
		u, err := m.userOf(ctx, userID)
		if err != nil {
			return OpenedLink{}, err
		}
		ps, _, _, err := m.effective(ctx, u, l.SpaceID)
		if err != nil {
			return OpenedLink{}, err
		}
		_, inOrg := u.standing(st.TenantID)
		switch {
		// (One who reads the space and whom the link lets edit is noted: it is the link that does.)
		case ps.Has(perm.Write), ps.Has(perm.Read) && !st.Edit, inOrg && hasOrg(st) && entered:
		case slices.Contains(u.suspended, st.TenantID):
			return OpenedLink{}, ErrNotFound
		default:
			note, ask = true, true
			if !out.Password {
				break
			}
			g, err := m.PageAccess(ctx, who, "", l.SpaceID, l.PageID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return OpenedLink{}, err
			}
			if (g.Space || g.Named) && !(g.EditByPassword && try.Typed) {
				note, ask, out.More = false, false, g.EditByPassword
			}
		}
	}
	if note {
		// Asked before the page is, so that a blocked person restores no space.
		o, err := m.openerOf(ctx, userID, k)
		if err != nil {
			return OpenedLink{}, err
		}
		if o.blocked {
			return OpenedLink{}, ErrNotFound
		}
		ask = o.pass != out.Pass
	}
	if out.Password && ask {
		if err := try.password(ctx, l); err != nil {
			return OpenedLink{}, err
		}
	}
	_, _, release, err := m.SharedPage(ctx, PageGrounds{st: st}, l.SpaceID, l.PageID)
	if err != nil {
		return OpenedLink{}, err
	}
	release()
	if note {
		ok, err := store.NoteOpener(ctx, q, l.SpaceID, l.PageID, userID, id, l.PassRev, m.opt.Now())
		m.pages.dropUser(userID)
		if err != nil {
			return OpenedLink{}, err
		}
		if !ok {
			return OpenedLink{}, ErrNotFound
		}
	}
	m.linkUsed(ctx, l)
	return out, nil
}

func (m *Manager) linkUsed(ctx context.Context, l store.ShareLink) {
	if m.opt.Now().UnixMilli()-l.Used > (24 * time.Hour).Milliseconds() {
		if err := store.UseLink(ctx, m.opt.Store.Q(), l.ID, m.opt.Now()); err != nil {
			m.log.Warn("could not note the use of a link", "error", err)
		}
	}
}

// --- changing it -----------------------------------------------------------------

// PageSharing is who a page is open to, as those who manage it see it.
type PageSharing struct {
	OrgID, OrgName   string
	Stored, InEffect PageOpen
	Choices          []PageOpen
	Rule             settings.PageRule
	Reason           *settings.SharingReason
	TakenDown        bool
	// Link is nil for a page without one. LinkKey is its key, only when asked
	// for ("" too when the server's secret key is another one than sealed it).
	Link    *store.ShareLink
	LinkKey string
	Opened  int
}

// PageSharingOf is what the page of the handle's space is open to; public says
// that it is on the public site, which makes it open to anyone at least.
func (m *Manager) PageSharingOf(ctx context.Context, h *Handle, pageID string, public, withKey bool) (PageSharing, error) {
	if m.single != nil {
		return PageSharing{}, ErrNotFound
	}
	q := m.opt.Store.Q()
	st, err := store.GetPageStanding(ctx, q, h.Info.ID, pageID)
	if errors.Is(err, store.ErrNotFound) {
		return PageSharing{}, ErrNotFound
	}
	if err != nil {
		return PageSharing{}, err
	}
	out := PageSharing{Stored: PageOpen{settings.StepOf(st.OpenTo), st.Edit}, TakenDown: st.TakenDown}
	if public {
		out.Stored = PageOpen{Step: settings.StepAnyone}
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, st.TenantID)
	if err != nil {
		return PageSharing{}, err
	}
	out.Rule, out.Reason = rule, rule.Reason()
	out.InEffect.Step = clampStep(out.Stored.Step, rule.Max, st)
	out.InEffect.Edit = out.Stored.Edit && out.InEffect.Step > settings.StepMembers && rule.Edits(hasOrg(st))
	if out.InEffect.Step == settings.StepAnyone && !rule.EditAt(settings.StepAnyone) {
		out.InEffect.Edit = false
	}
	for s := settings.StepMembers; s <= rule.Max; s++ {
		if s == settings.StepOrganization && !hasOrg(st) {
			continue
		}
		out.Choices = append(out.Choices, PageOpen{Step: s})
		if rule.EditAt(s) {
			out.Choices = append(out.Choices, PageOpen{s, true})
		}
	}
	if hasOrg(st) {
		out.OrgID = st.TenantID
		if ref, ok := m.opt.Store.TenantRefOf(st.TenantID); ok {
			out.OrgName = ref.Name
		}
	}
	l, key, err := m.linkOf(ctx, q, h.Info.ID, pageID, withKey)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return PageSharing{}, err
	}
	out.Link, out.LinkKey = &l, key
	out.Opened, err = store.CountOpeners(ctx, q, l.SpaceID, pageID, l.ID, l.PassRev, MaxOpenersCounted)
	return out, err
}

// linkOf is the link of a page, or of the whole space (page ""), with its key when
// asked for; store.ErrNotFound for none.
func (m *Manager) linkOf(ctx context.Context, q store.Q, spaceID, pageID string, withKey bool) (l store.ShareLink, key string, err error) {
	l, err = store.PageLink(ctx, q, spaceID, pageID)
	if err != nil || !withKey {
		return l, "", err
	}
	raw, err := m.opt.Secrets.Open(l.SpaceID, linkPurpose+l.ID, l.KeySealed)
	if err != nil {
		m.log.Warn("the key of a link cannot be shown: the server's secret key is not the one it was sealed with", "space", l.SpaceID)
	}
	return l, string(raw), nil
}

// linkChanged is called after the commit of a change of the link of a page, or of
// the whole space (page "").
func (m *Manager) linkChanged(ctx context.Context, spaceID, pageID string) {
	if pageID == "" {
		m.refreshOpen(ctx, spaceID)
		return
	}
	m.PageSharingChanged(spaceID)
}

// PageOpen is a page's general access: who, and whether they may edit it.
type PageOpen struct {
	Step settings.Step
	Edit bool
}

// wider says whether o gives anybody more than p.
func (o PageOpen) wider(p PageOpen) bool { return o.Step > p.Step || o.Edit && !p.Edit }

// PageChange is a change of who a page is open to.
type PageChange struct {
	Page, Title string
	Want        PageOpen
	// Public: the page is on the public site now. SiteOn, SiteOff: the change
	// puts it there, or takes it off.
	Public, SiteOn, SiteOff bool
}

// PageChanged is what a change did, and what taking it back needs.
type PageChanged struct {
	From, To   PageOpen // the choice as it is shown (at least anyone while public)
	Wrote      bool
	was        PageOpen // as stored
	Made, Gone string   // the link that was made, and the one that was deleted
}

// SetPageSharing stores who a page of the handle's space is open to, and makes
// or deletes its link. The refusals, in order: ErrNoOrganization, ErrTakeover (an
// administrator who is not a member would widen it), ErrNoPermission (a link
// step or the site without `manage`), ErrSharingRestricted. What is stored given
// again writes nothing.
func (m *Manager) SetPageSharing(ctx context.Context, actorID string, h *Handle, c PageChange) (PageChanged, error) {
	if m.single != nil {
		return PageChanged{}, ErrNotFound
	}
	link, err := m.newLink(actorID, h.Info.ID, c.Page, 0)
	if err != nil {
		return PageChanged{}, err
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, h.Info.TenantID)
	if err != nil {
		return PageChanged{}, err
	}
	out := PageChanged{To: c.Want}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		st, err := store.GetPageStanding(ctx, q, h.Info.ID, c.Page)
		if err != nil {
			return err
		}
		if st.TenantID != h.Info.TenantID {
			return ErrNotFound // moved since it was opened
		}
		out.was = PageOpen{settings.StepOf(st.OpenTo), st.Edit}
		out.From = out.was
		if c.Public {
			out.From = PageOpen{Step: settings.StepAnyone}
		}
		linked := max(c.Want.Step, out.From.Step) >= settings.StepSignedIn
		switch {
		case c.Want.Step == settings.StepOrganization && !hasOrg(st):
			return ErrNoOrganization
		case c.Want == out.was && !c.SiteOn && !c.SiteOff:
			return nil
		case h.Info.ViaAdmin && (c.Want.wider(out.From) || c.SiteOn):
			return ErrTakeover
		case (linked || c.SiteOn || c.SiteOff) && !h.Info.Perms.Has(perm.Manage):
			return ErrNoPermission
		case c.SiteOn && c.Want.Step >= settings.StepSignedIn && st.Password:
			return ErrLinkPublic
		case (c.Want.Step > rule.Max || c.Want.Edit && !rule.EditAt(c.Want.Step)) && (c.Want != out.was || c.SiteOn):
			return ErrSharingRestricted
		}
		out.Wrote = c.Want != out.was
		if !out.Wrote {
			return nil
		}
		if err := store.SetPageOpenTo(ctx, q, h.Info.ID, c.Page, c.Title, openToOf(c.Want.Step), c.Want.Edit, m.opt.Now()); err != nil {
			return err
		}
		switch {
		case c.Want.Step >= settings.StepSignedIn && st.LinkID == "":
			out.Made = link.ID
			return store.InsertShareLink(ctx, q, link, m.opt.Now())
		case c.Want.Step < settings.StepSignedIn && st.LinkID != "":
			out.Gone = st.LinkID
			return store.DeletePageLink(ctx, q, h.Info.ID, c.Page)
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	if err != nil {
		return PageChanged{From: out.From, To: out.From}, err
	}
	m.PageSharingChanged(h.Info.ID)
	return out, nil
}

func openToOf(s settings.Step) string {
	if s == settings.StepMembers {
		return store.OpenToMembers
	}
	return s.String()
}

// UndoPageSharing takes back a change that made a page wider, when what had to
// follow it failed: the choice is what it was and a link it made is gone.
func (m *Manager) UndoPageSharing(ctx context.Context, h *Handle, c PageChange, ch PageChanged) error {
	if !ch.Wrote {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		if err := store.SetPageOpenTo(ctx, q, h.Info.ID, c.Page, c.Title, openToOf(ch.was.Step), ch.was.Edit, m.opt.Now()); err != nil {
			return err
		}
		if ch.Made != "" {
			return store.DeletePageLink(ctx, q, h.Info.ID, c.Page)
		}
		return nil
	})
	m.PageSharingChanged(h.Info.ID)
	return err
}

// RenewPageLink replaces the link of a page, or of the whole space (page ""): the old one, and who came by it, is
// out. It keeps an end that is still to come, and the password. ErrTakeover for an administrator
// who is not a member; store.ErrNotFound for a page without a link.
func (m *Manager) RenewPageLink(ctx context.Context, actorID string, h *Handle, pageID string) (old, now string, err error) {
	if h.Info.ViaAdmin {
		return "", "", ErrTakeover
	}
	link, err := m.newLink(actorID, h.Info.ID, pageID, 0)
	if err != nil {
		return "", "", err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		l, err := store.PageLink(ctx, q, h.Info.ID, pageID)
		if err != nil {
			return err
		}
		old = l.ID
		if l.Ends > m.opt.Now().UnixMilli() {
			link.Ends = l.Ends
		}
		link.PassHash, link.PassRev = l.PassHash, l.PassRev
		if err := store.DeletePageLink(ctx, q, h.Info.ID, pageID); err != nil {
			return err
		}
		return store.InsertShareLink(ctx, q, link, m.opt.Now())
	})
	if err != nil {
		return "", "", err
	}
	m.linkChanged(ctx, h.Info.ID, pageID)
	return old, link.ID, nil
}

// SetPageLinkEnds sets when the link of a page, or of the whole space (page ""), ends (0: never). An administrator who
// is not a member can only bring it forward (ErrTakeover).
func (m *Manager) SetPageLinkEnds(ctx context.Context, h *Handle, pageID string, ends int64) (id string, changed bool, err error) {
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		l, err := store.PageLink(ctx, q, h.Info.ID, pageID)
		if err != nil {
			return err
		}
		id = l.ID
		if l.Ends == ends {
			return nil
		}
		if h.Info.ViaAdmin && (ends == 0 || l.Ends != 0 && ends > l.Ends) {
			return ErrTakeover
		}
		changed = true
		return store.SetLinkEnds(ctx, q, l.ID, ends)
	})
	if err != nil {
		return "", false, err
	}
	m.linkChanged(ctx, h.Info.ID, pageID)
	return id, changed, nil
}

// SetPageLinkPassword gives the link of a page, or of the whole space (page ""), a password by its hash, or takes
// it away (""). Everybody who came by the link is out until they open it again. It reports whether there was one
// before. ErrTakeover for an administrator who is not a member and would take it away; store.ErrNotFound for a page
// without a link. public says that the page is on the public site, where a password would keep nobody out:
// ErrLinkPublic.
func (m *Manager) SetPageLinkPassword(ctx context.Context, h *Handle, pageID, hash string, public bool) (id string, had bool, err error) {
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		l, err := store.PageLink(ctx, q, h.Info.ID, pageID)
		if err != nil {
			return err
		}
		id, had = l.ID, l.PassHash != ""
		switch {
		case hash == "" && !had:
			return nil
		case hash == "" && h.Info.ViaAdmin:
			return ErrTakeover
		case hash != "" && public:
			return ErrLinkPublic
		}
		return store.SetLinkPassword(ctx, q, l.ID, hash, rand.Text())
	})
	if err != nil {
		return "", false, err
	}
	m.linkChanged(ctx, h.Info.ID, pageID)
	return id, had, nil
}

// BlockPageOpener keeps a person who opened the page, or the whole space (page
// ""), by a link from its links,
// or lets them in again (not by an administrator who is not a member). It
// reports whether that changed anything; ErrUserNotFound for a person who is not
// in the page's list.
func (m *Manager) BlockPageOpener(ctx context.Context, h *Handle, pageID, userID string, on bool) (bool, error) {
	if !on && h.Info.ViaAdmin {
		return false, ErrTakeover
	}
	changed, err := store.BlockOpener(ctx, m.opt.Store.Q(), h.Info.ID, pageID, userID, on)
	if pageID == "" {
		m.dropUser(userID)
	} else {
		m.pages.dropUser(userID)
	}
	if errors.Is(err, store.ErrNotFound) {
		if !on {
			return false, nil
		}
		return false, ErrUserNotFound
	}
	return changed, err
}

// LeavePage takes the person's name off the page and ends what a link gave them;
// ErrNotFound when there was neither. gone is the first, zero for none.
func (m *Manager) LeavePage(ctx context.Context, userID, spaceID, pageID string) (gone PageAddedPerson, err error) {
	if m.single != nil {
		return gone, ErrNotFound
	}
	k := pageKey{spaceID, pageID}
	named, was, err := store.GetPageShare(ctx, m.opt.Store.Q(), spaceID, pageID, userID)
	if err != nil {
		return gone, err
	}
	if named {
		st, err := m.pageStanding(ctx, k)
		if err != nil {
			return gone, err
		}
		in, _, _, err := m.insider(ctx, userID, st)
		if err != nil {
			return gone, err
		}
		gone = PageAddedPerson{userID, !in, was}
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		err := store.DropPageShare(ctx, q, spaceID, pageID, userID)
		if named = err == nil; err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := store.DropOpener(ctx, q, spaceID, pageID, userID); err != nil && !(named && errors.Is(err, store.ErrNotFound)) {
			return err
		}
		return nil
	})
	m.forgetPerson(k, userID)
	if errors.Is(err, store.ErrNotFound) {
		err = ErrNotFound
	}
	if err != nil || !named {
		return PageAddedPerson{}, err
	}
	return gone, nil
}

// PageTenant is the organisation of a page's space.
func (m *Manager) PageTenant(ctx context.Context, spaceID, pageID string) (string, error) {
	st, err := m.pageStanding(ctx, pageKey{spaceID, pageID})
	return st.TenantID, err
}

// PagesGone ends the sharing of the pages a request deleted, before it is
// answered. sp is the space after the deletion: a page whose id another file
// has as well is still there.
func (m *Manager) PagesGone(ctx context.Context, spaceID string, sp *space.Space, deleted []string) error {
	if m.single != nil || len(deleted) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if err := store.ForgetSharedDrafts(ctx, m.opt.Store.Q(), spaceID, deleted); err != nil {
		return err
	}
	ids, err := store.SharedAmong(ctx, m.opt.Store.Q(), spaceID, deleted)
	if err != nil {
		return err
	}
	var gone []string
	var kept []keptDraft
	for _, id := range ids {
		if _, err := sp.Get(id); errors.Is(err, space.ErrNotFound) {
			gone = append(gone, id)
			k, err := m.draftsOfShared(ctx, spaceID, id)
			if err != nil {
				return err
			}
			kept = append(kept, k...)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	defer m.PageSharingChanged(spaceID)
	return m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		for _, id := range gone {
			if err := store.EndPageSharing(ctx, q, spaceID, id, m.opt.Now()); err != nil {
				return err
			}
		}
		for _, k := range kept {
			if err := store.KeepSharedDraft(ctx, q, spaceID, k.page, k.user, k.kept); err != nil {
				return err
			}
		}
		return nil
	})
}

type keptDraft struct {
	page, user string
	kept       int
}

// draftsOfShared says of everybody with a draft of the page what its sharing gives
// them now, right before it ends.
func (m *Manager) draftsOfShared(ctx context.Context, spaceID, pageID string) ([]keptDraft, error) {
	users, err := store.DraftAuthors(ctx, m.opt.Store.Q(), spaceID, pageID)
	if err != nil {
		return nil, err
	}
	var out []keptDraft
	for _, u := range users {
		g, err := m.PageAccess(ctx, func(string) (string, bool) { return u, true }, "", spaceID, pageID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		k := keptDraft{page: pageID, user: u}
		if g.Named || g.Org || g.Link {
			k.kept = store.KeptByPage
			if !g.Link && !g.Outside {
				k.kept |= store.KeptOfOrg
			}
			if g.Title {
				k.kept |= store.KeptWithTitle
			}
		}
		out = append(out, k)
	}
	return out, nil
}

// KeptDraft is what somebody may still have of a shared page that is gone: the text
// they had not saved.
type KeptDraft struct {
	Tenant string
	// NeedsProof: they had the page through the organisation alone.
	NeedsProof bool
	// Title: they could change the title, so the one of the draft may be theirs.
	Title bool
}

// DraftOfGonePage says whether the reader may have the draft they have of a page that is
// gone: when the page let them in to its end. ErrNotFound when not, and also while the
// page is there, for who is suspended in the organisation, and for one who had the page
// through it and is no more of it.
func (m *Manager) DraftOfGonePage(ctx context.Context, who Reader, spaceID, pageID string) (KeptDraft, error) {
	none := KeptDraft{}
	g, err := m.PageAccess(ctx, who, "", spaceID, pageID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return none, err
	}
	if g.Space {
		return none, ErrNotFound // the space's own route has it
	}
	out := KeptDraft{Tenant: g.Tenant, NeedsProof: g.NeedsProof(), Title: g.Title}
	if err != nil { // the sharing ended with the page
		if m.single != nil || !page.ValidID(spaceID) || !page.ValidID(pageID) {
			return none, ErrNotFound
		}
		st, err := m.pageStanding(ctx, pageKey{spaceID, pageID})
		if err != nil {
			return none, err
		}
		userID, _ := who(st.TenantID)
		if userID == "" {
			return none, ErrNotFound
		}
		kept, err := store.SharedDraftKept(ctx, m.opt.Store.Q(), spaceID, pageID, userID)
		if err != nil {
			return none, err
		}
		u, err := m.userOf(ctx, userID)
		if err != nil {
			return none, err
		}
		_, in := u.standing(st.TenantID)
		ofOrg := kept&store.KeptOfOrg != 0
		if kept == 0 || slices.Contains(u.suspended, st.TenantID) || ofOrg && !in {
			return none, ErrNotFound
		}
		out = KeptDraft{Tenant: st.TenantID, NeedsProof: ofOrg, Title: kept&store.KeptWithTitle != 0}
	}
	sp, release, err := m.Acquire(ctx, spaceID)
	if errors.Is(err, ErrDisabled) {
		err = ErrNotFound
	}
	if err != nil {
		return none, err
	}
	defer release()
	if _, err := sp.Get(pageID); err == nil {
		return none, ErrNotFound
	} else if !errors.Is(err, space.ErrNotFound) {
		return none, err
	}
	return out, nil
}

// sweepPageSharing deletes what the sharing of pages left behind, once a day:
// that of a page noted as missing for pageGoneDays goes if the page is missing
// still, and the note goes if it is there.
func (m *Manager) sweepPageSharing(ctx context.Context) error {
	q := m.opt.Store.Q()
	gone, err := store.GonePages(ctx, q)
	if err != nil {
		return err
	}
	before := m.opt.Now().AddDate(0, 0, -pageGoneDays)
	for len(gone) > 0 {
		id := gone[0].SpaceID
		n := 1
		for n < len(gone) && gone[n].SpaceID == id {
			n++
		}
		pages := gone[:n]
		gone = gone[n:]
		there, release, err := m.pagesThere(ctx, id)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			continue // nobody can say now: another day
		}
		for _, p := range pages {
			ok, err := there(p.PageID)
			switch {
			case err != nil:
			case ok:
				err = store.PageIsBack(ctx, q, id, p.PageID)
			case p.At < before.UnixMilli():
				err = store.EndGonePage(ctx, q, id, p.PageID, before)
			}
			if err != nil {
				release()
				return err
			}
		}
		release()
		m.PageSharingChanged(id)
	}
	return store.SweepPageSharing(ctx, q, m.opt.Now())
}

// pagesThere opens a space to ask which pages it has, and the release to call
// after it. It restores nothing: an evicted space answers from its index, and
// an archived one, which has none, is an error.
func (m *Manager) pagesThere(ctx context.Context, id string) (there func(page string) (bool, error), release func(), err error) {
	if err := m.loadEvicted(ctx); err != nil {
		return nil, nil, err
	}
	if m.isArchived(id) {
		return nil, nil, ErrNotFound
	}
	open := m.AcquireQuiet
	if m.isEvicted(id) {
		open = m.acquireIndex
	}
	sp, release, err := open(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return func(page string) (bool, error) {
		if sp.Evicted() {
			_, ok, err := sp.PageSummary(page)
			return ok, err
		}
		_, err := sp.Get(page)
		if errors.Is(err, space.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}, release, nil
}

// PageReadableBy says whether the person reads the page by what is theirs now: the space,
// their name on the page, their organization, or an invitation to it that is still open.
// For what the server sends by itself; the caller has asked the organization's gate.
func (m *Manager) PageReadableBy(ctx context.Context, userID, spaceID, pageID string) (bool, error) {
	_, err := m.PageAccess(ctx, func(string) (string, bool) { return userID, true }, "", spaceID, pageID)
	if errors.Is(err, ErrNotFound) {
		_, err = m.InviteToPage(ctx, userID, spaceID, pageID)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
