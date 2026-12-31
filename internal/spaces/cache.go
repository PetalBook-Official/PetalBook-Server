package spaces

import (
	"container/list"
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The membership cache (1.7, reshaped for groups in 3.2).
//
// Per person it keeps the spaces they can reach, each with one byte of
// permissions: the union of their direct role and the roles of the groups of
// theirs that are members of the space. A request asks only this small sorted
// table; groups are expanded once, in the single query that fills it on a
// miss, and never per request. Names and inboxes are kept apart, once per
// space, so a group that is in hundreds of spaces costs each of its people
// hundreds of (id, byte) pairs and a rename touches nobody's list.
//
// The cache is bounded by entries (those pairs), least recently used first.
// Every change drops exactly the people it touches; listGen, bumped by every
// change, stops a list read before a change from being stored after it.

// DefaultCacheEntries is the default bound: space-person pairs, about 24 bytes
// each, so roughly 50 MB at the limit.
const DefaultCacheEntries = 2_000_000

// maxSpaceMeta bounds the table of space names (spaces are few; this is a
// safety net, not something that is met).
const maxSpaceMeta = 200_000

const (
	cellDirect uint8 = 1 << iota
	cellGroup
	// cellOwner: the owner role itself (not a custom role that holds the same permissions) is one of the roles the
	// union is made of, and the union is all of them; cellDirectOwner: the person's own role is the owner role
	// and holds all of them. Only these name an owner (docs/design/custom-roles.md, 3.4).
	cellOwner
	cellDirectOwner
)

// spaceCell is what one person can do in one space. It is 24 bytes: the two ids of custom roles that name the
// union and the direct set (the API says a custom role's id when one holds exactly what the person does) are
// small numbers into the manager's table (roleTable), 0 for none. The table also keeps the roles' names.
type spaceCell struct {
	id     string
	perms  perm.Set // the union
	direct perm.Set // the direct role's permissions
	flags  uint8
	name   uint16 // the custom role whose set is the union, when no built-in role's is
	dname  uint16 // the custom role whose set is the direct one, when no built-in role's is
}

// roleTable gives the ids of the custom roles that name a cell a number of 16 bits (a cell stays 24 bytes). It
// only grows, by the roles that name some person's access exactly; at its limit a role is simply not named.
type roleTable struct {
	mu    sync.RWMutex
	ids   []string // ids[0] is ""
	names []string // the name of each, as the last read of the role saw it
	idx   map[string]uint16
}

// intern numbers a role (and notes its name, which a rename changes: the people the role reaches are read again
// then, so every cell that names it is made again with the new name).
func (t *roleTable) intern(id, name string) uint16 {
	t.mu.RLock()
	n, ok := t.idx[id]
	same := ok && t.names[n] == name
	t.mu.RUnlock()
	if same {
		return n
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if n, ok := t.idx[id]; ok {
		t.names[n] = name
		return n
	}
	if len(t.ids) == 0 {
		t.ids, t.names = []string{""}, []string{""}
		t.idx = map[string]uint16{}
	}
	if len(t.ids) >= math.MaxUint16 {
		return 0
	}
	n = uint16(len(t.ids))
	t.ids, t.names = append(t.ids, id), append(t.names, name)
	t.idx[id] = n
	return n
}

func (t *roleTable) name(n uint16) string {
	if n == 0 {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if int(n) < len(t.names) {
		return t.names[n]
	}
	return ""
}

func (t *roleTable) id(n uint16) string {
	if n == 0 {
		return ""
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	if int(n) < len(t.ids) {
		return t.ids[n]
	}
	return ""
}

type spaceMeta struct {
	id, name, inbox string
	tenant          string
	personal        bool
}

type userCells struct {
	user  string
	cells []spaceCell // sorted by id; never changed once stored
	// orgs are the organisations the person stands in, and added the spaces
	// open to one of them that they put in their list (sharing.go). Neither is
	// changed once stored.
	orgs  []orgStanding
	added []string
	// opened are the whole spaces the person opened by a link, by id (spacelink.go).
	opened []store.SpaceOpening
	// suspended are the organisations the person is suspended in, and shut the spaces
	// there that they, or a group of theirs, are members of.
	suspended, shut []string
	// shutManaged are those of shut that they managed.
	shutManaged []string
	el          *list.Element
}

// size is what the entry counts in the cache's bound.
func (u *userCells) size() int { return len(u.cells) + len(u.orgs) + len(u.added) + len(u.opened) }

// accessCache is guarded by Manager.mu.
type accessCache struct {
	users   map[string]*userCells
	lru     *list.List // of *userCells, most recently used first
	entries int
	max     int
	meta    map[string]*spaceMeta
	// gone are spaces that were looked for and not found, each with the
	// generation of the lists it was so at: any change since makes it stale.
	gone map[string]uint64
}

func newAccessCache(max int) *accessCache {
	if max <= 0 {
		max = DefaultCacheEntries
	}
	return &accessCache{users: map[string]*userCells{}, lru: list.New(), max: max, meta: map[string]*spaceMeta{}, gone: map[string]uint64{}}
}

func (c *accessCache) get(user string) *userCells {
	u := c.users[user]
	if u != nil {
		c.lru.MoveToFront(u.el)
	}
	return u
}

func (c *accessCache) drop(user string) {
	if u := c.users[user]; u != nil {
		c.lru.Remove(u.el)
		c.entries -= u.size()
		delete(c.users, user)
	}
}

// dropAll forgets every person's list (the names of the spaces are kept).
func (c *accessCache) dropAll() {
	clear(c.users)
	c.lru.Init()
	c.entries = 0
}

func (c *accessCache) put(u *userCells) {
	c.drop(u.user)
	n := u.size()
	if n > c.max {
		return
	}
	for c.entries+n > c.max && c.lru.Len() > 0 {
		c.drop(c.lru.Back().Value.(*userCells).user)
	}
	u.el = c.lru.PushFront(u)
	c.users[u.user] = u
	c.entries += n
}

func (c *accessCache) putMeta(mt spaceMeta) *spaceMeta {
	if len(c.meta) >= maxSpaceMeta {
		for k := range c.meta {
			delete(c.meta, k)
			break
		}
	}
	p := &mt
	c.meta[mt.id] = p
	return p
}

func (c *accessCache) putGone(id string, gen uint64) {
	if len(c.gone) >= maxSpaceMeta {
		for k := range c.gone {
			delete(c.gone, k)
			break
		}
	}
	c.gone[id] = gen
}

func findCell(cells []spaceCell, id string) (spaceCell, bool) {
	i := sort.Search(len(cells), func(i int) bool { return cells[i].id >= id })
	if i < len(cells) && cells[i].id == id {
		return cells[i], true
	}
	return spaceCell{}, false
}

// roleName names a set of permissions as the API says a person's role: the built-in role with exactly that set
// (the owner only when the owner role itself is held), else the id of a custom role that holds exactly that set,
// else "" (the permissions say it all).
func (m *Manager) roleName(ps perm.Set, owner bool, custom uint16) (id, name string) {
	if n := perm.RoleFor(ps); n != "" && (n != perm.Owner || owner) {
		return n, ""
	}
	return m.roleIDs.id(custom), m.roleIDs.name(custom)
}

func (m *Manager) cellInfo(cl spaceCell, mt *spaceMeta) Info {
	in := Info{ID: mt.id, Name: mt.name, Perms: cl.perms, ViaGroups: cl.flags&cellGroup != 0,
		Personal: mt.personal, Inbox: mt.inbox, TenantID: mt.tenant}
	in.Role, in.RoleName = m.roleName(cl.perms, cl.flags&cellOwner != 0, cl.name)
	in.DirectRole, in.DirectRoleName = m.roleName(cl.direct, cl.flags&cellDirectOwner != 0, cl.dname)
	return in
}

// cellsOf returns a person's cells: the spaces they are members of.
func (m *Manager) cellsOf(ctx context.Context, userID string) ([]spaceCell, error) {
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	return u.cells, nil
}

// userOf returns what is kept of a person, from the cache or, on a miss, from
// three queries: the one that reads their direct memberships and their groups'
// together, their organisations, and the open spaces they added or opened by a link.
func (m *Manager) userOf(ctx context.Context, userID string) (*userCells, error) {
	m.mu.Lock()
	if u := m.cache.get(userID); u != nil {
		m.mu.Unlock()
		return u, nil
	}
	gen := m.listGen
	m.mu.Unlock()

	rows, err := store.ListUserAccess(ctx, m.opt.Store.Q(), userID)
	if err != nil {
		return nil, err
	}
	orgs, suspended, err := m.orgsOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	added, opened, err := store.UserOwnSpaces(ctx, m.opt.Store.Q(), userID)
	if err != nil {
		return nil, err
	}
	slices.Sort(added)
	slices.SortFunc(opened, func(a, b store.SpaceOpening) int { return strings.Compare(a.SpaceID, b.SpaceID) })
	// Whether the organisation of each custom role held has the feature custom roles: asked before the lock is
	// taken (the settings may be read from the database), once for each organisation.
	var gates map[string]bool
	for _, r := range rows {
		if !r.Custom {
			continue
		}
		if gates == nil {
			gates = map[string]bool{}
		}
		if _, ok := gates[r.TenantID]; !ok {
			gates[r.TenantID] = m.opt.Store.RolesOn(ctx, r.TenantID)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.listGen == gen
	byID := map[string]int{}
	var shut, shutManaged []string
	cells := make([]spaceCell, 0, len(rows))
	// The custom roles that could name a cell, by its index in cells (rare: none while no role is held).
	var cands map[int][]string
	var candSets map[string]perm.Set
	var candNames map[string]string
	for _, r := range rows {
		// A space of an organisation the person is not (or no longer) in: a
		// suspended membership shuts them out of it, and one that was removed
		// left nothing behind. Their own personal space stays, and so do the
		// spaces an administrator of the server took over (store.UserAccess).
		if !r.Member && r.PersonalOf != userID {
			if slices.Contains(suspended, r.TenantID) {
				if !slices.Contains(shut, r.SpaceID) {
					shut = append(shut, r.SpaceID)
				}
				if r.Perms.Has(perm.Manage) && authz.SpaceCeiling(r.UserRole).Has(perm.Manage) && (!r.Custom || gates[r.TenantID]) {
					shutManaged = append(shutManaged, r.SpaceID)
				}
			}
			continue
		}
		i, seen := byID[r.SpaceID]
		if !seen {
			// The canonical string of the id is the table's, shared by everyone's cells.
			id := r.SpaceID
			if mt := m.cache.meta[id]; mt != nil {
				id = mt.id
			} else if cur {
				id = m.cache.putMeta(spaceMeta{id: id, name: r.Name, inbox: r.Inbox, tenant: r.TenantID, personal: r.Personal}).id
			}
			i = len(cells)
			byID[r.SpaceID] = i
			cells = append(cells, spaceCell{id: id})
		}
		c := &cells[i]
		// The ceiling of the person's role (a viewer reads) caps everything
		// they are given in a space of an organisation, direct or through a
		// group; their own personal space is theirs and is not capped.
		ceiling := perm.All
		if r.PersonalOf != userID {
			ceiling = authz.SpaceCeiling(r.UserRole)
		}
		// A role that is nothing (an id no role of the organisation has) holds nothing: the person sees the
		// space in their list and is refused everywhere in it. A custom role holds nothing either while the
		// organisation does not have the feature.
		ps := r.Perms
		if r.Custom {
			// The list depends on the feature of the organisation, on or off, until it is read again.
			if m.customIn == nil {
				m.customIn = map[string]bool{}
			}
			m.customIn[r.TenantID] = true
			if !gates[r.TenantID] {
				ps = 0
			}
		}
		ps &= ceiling
		role := r.GroupRole
		if r.Direct {
			role = r.Role
		}
		c.perms |= ps
		if r.Direct {
			c.direct, c.flags = ps, c.flags|cellDirect
			if perm.IsOwner(role) && ps == perm.All {
				c.flags |= cellDirectOwner
			}
			if r.Custom && ps != 0 {
				c.dname = m.roleIDs.intern(role, r.RoleName)
			}
		} else {
			c.flags |= cellGroup
		}
		if perm.IsOwner(role) && ps == perm.All {
			c.flags |= cellOwner
		}
		if r.Custom && ps != 0 {
			if cands == nil {
				cands, candSets, candNames = map[int][]string{}, map[string]perm.Set{}, map[string]string{}
			}
			cands[i] = append(cands[i], role)
			candSets[role] = ps
			candNames[role] = r.RoleName
		}
		if cur {
			// Names read now are as current as the list (no change happened meanwhile).
			if mt := m.cache.meta[r.SpaceID]; mt == nil {
				m.cache.putMeta(spaceMeta{id: r.SpaceID, name: r.Name, inbox: r.Inbox, tenant: r.TenantID, personal: r.Personal})
			}
		}
	}
	// The custom role whose set is the person's whole access names it, when no built-in role's set is; the
	// owner flags only stand while the permissions they stand for are all there.
	for i := range cells {
		c := &cells[i]
		if c.perms != perm.All {
			c.flags &^= cellOwner
		}
		if c.direct != perm.All {
			c.flags &^= cellDirectOwner
		}
		for _, id := range cands[i] {
			if candSets[id] == c.perms {
				c.name = m.roleIDs.intern(id, candNames[id])
				break
			}
		}
		if c.dname != 0 && perm.RoleFor(c.direct) != "" && (c.direct != perm.All || c.flags&cellDirectOwner != 0) {
			c.dname = 0 // a built-in role names it
		}
	}
	sort.Slice(cells, func(i, j int) bool { return cells[i].id < cells[j].id })
	u := &userCells{user: userID, cells: cells, orgs: orgs, added: added, opened: opened, suspended: suspended, shut: shut, shutManaged: shutManaged}
	if cur {
		m.cache.put(u)
	}
	return u, nil
}

// metaFor returns the name table entry of a space, reading the space when the
// table has none (it was dropped by a change, or evicted).
func (m *Manager) metaFor(ctx context.Context, id string) (*spaceMeta, error) {
	m.mu.Lock()
	if mt := m.cache.meta[id]; mt != nil {
		m.mu.Unlock()
		return mt, nil
	}
	gen := m.listGen
	if at, ok := m.cache.gone[id]; ok && at == gen {
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	m.mu.Unlock()
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id) // a member's space, already resolved by id
	if errors.Is(err, store.ErrNotFound) {
		m.mu.Lock()
		if m.listGen == gen {
			m.cache.putGone(id, gen)
		}
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	mt := spaceMeta{id: sp.ID, name: sp.Name, inbox: sp.Inbox, tenant: sp.TenantID, personal: sp.Personal}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.listGen == gen {
		return m.cache.putMeta(mt), nil
	}
	return &mt, nil
}

// spaceChanged says a space was renamed, its inbox changed or it was deleted:
// only the shared name table is touched, no one's list.
func (m *Manager) spaceChanged(id string) {
	m.mu.Lock()
	m.listGen++
	delete(m.cache.meta, id)
	m.mu.Unlock()
	m.PageSharingChanged(id)
}

// infoOf returns the caller's view of a space: the cell and what the space
// gives its organisation, with the name table, and under WithLink what its link
// gives them.
func (m *Manager) infoOf(ctx context.Context, userID, spaceID string) (Info, bool, error) {
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return Info{}, false, err
	}
	return m.infoFor(ctx, u, spaceID)
}

func (m *Manager) infoFor(ctx context.Context, u *userCells, spaceID string) (Info, bool, error) {
	ps, member, viaOrg, err := m.effective(ctx, u, spaceID)
	if err != nil {
		return Info{}, false, err
	}
	linked, err := m.linkedIn(ctx, u, spaceID)
	if err != nil || !member && !viaOrg && linked == 0 {
		return Info{}, false, err
	}
	mt, err := m.metaFor(ctx, spaceID)
	if err != nil {
		return Info{}, false, err
	}
	var in Info
	if member {
		cl, _ := findCell(u.cells, spaceID)
		in = m.cellInfo(cl, mt)
		in.Perms = ps | linked
	} else {
		in = Info{ID: mt.id, Name: mt.name, Perms: ps | linked, Personal: mt.personal, Inbox: mt.inbox, TenantID: mt.tenant, orgOnly: viaOrg, LinkOnly: !viaOrg}
		in.Role = perm.RoleFor(in.Perms)
		_, in.Added = slices.BinarySearch(u.added, spaceID)
	}
	in.ViaOrg = viaOrg
	in.ViaLink, in.LinkWrite = linked != 0, linked.Has(perm.Write) && !ps.Has(perm.Write)
	if in.OpenTo, err = m.openTo(ctx, mt); err != nil {
		return Info{}, false, err
	}
	return in, true, nil
}

// StandingIn is what the person is in a space they have in any way, by its link
// too; ok is false for any other. No query once the lists are warm.
func (m *Manager) StandingIn(ctx context.Context, userID, spaceID string) (Info, bool, error) {
	in, ok, err := m.infoOf(WithLink(ctx), userID, spaceID)
	if errors.Is(err, ErrNotFound) {
		return Info{}, false, nil
	}
	return in, ok, err
}

// ShutStanding says whether a space is one the person is suspended from
// (SuspendedFrom), and whether they managed it.
func (m *Manager) ShutStanding(ctx context.Context, userID, spaceID string) (shut, managed bool, err error) {
	if _, shut, err = m.SuspendedFrom(ctx, userID, spaceID); err != nil || !shut {
		return false, false, err
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return false, false, err
	}
	return true, slices.Contains(u.shutManaged, spaceID), nil
}

// permsOf is infoOf without the names: what a person may do in a space.
func (m *Manager) permsOf(ctx context.Context, userID, spaceID string) (perm.Set, bool, error) {
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return 0, false, err
	}
	ps, member, viaOrg, err := m.effective(ctx, u, spaceID)
	if err != nil {
		return 0, false, err
	}
	linked, err := m.linkedIn(ctx, u, spaceID)
	return ps | linked, member || viaOrg || linked != 0, err
}

// sortedInfos builds the list shown to a person: the personal space first,
// then by name.
func sortedInfos(l []Info) {
	sort.Slice(l, func(i, j int) bool {
		a, b := l[i], l[j]
		if a.Personal != b.Personal {
			return a.Personal
		}
		if an, bn := strings.ToLower(a.Name), strings.ToLower(b.Name); an != bn {
			return an < bn
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
}

// TenantOfMember is the tenant of a space the person is a member of or that is open to them, from what is kept of
// them (no query once it is warm); ok is false for any other space, or in single-user mode, so nothing is told
// about a space they cannot see.
func (m *Manager) TenantOfMember(ctx context.Context, userID, spaceID string) (string, bool) {
	if m.single != nil {
		return "", false
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return "", false
	}
	_, member, viaOrg, err := m.effective(ctx, u, spaceID)
	if err != nil || !member && !viaOrg {
		return "", false
	}
	mt, err := m.metaFor(ctx, spaceID)
	if err != nil {
		return "", false
	}
	return mt.tenant, true
}

// SuspendedFrom says whether a space is one that the person reached until their
// membership of its organisation was suspended, and names that organisation. For
// everybody else, also for one who is in the organisation and was never let into the
// space, it is as if the space were not there. No query once the lists are warm, but
// for the organisation of a space nobody here has asked for.
func (m *Manager) SuspendedFrom(ctx context.Context, userID, spaceID string) (tenant string, ok bool, err error) {
	if m.single != nil {
		return "", false, nil
	}
	u, err := m.userOf(ctx, userID)
	if err != nil || len(u.suspended) == 0 {
		return "", false, err
	}
	mt, err := m.metaFor(ctx, spaceID)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil || !slices.Contains(u.suspended, mt.tenant) {
		return "", false, err
	}
	if slices.Contains(u.shut, spaceID) {
		return mt.tenant, true, nil
	}
	if mt.personal {
		return "", false, nil
	}
	// Or it is open to everybody of the organisation.
	open, err := m.openTo(ctx, mt)
	return mt.tenant, open != settings.AccessNone && err == nil, err
}
