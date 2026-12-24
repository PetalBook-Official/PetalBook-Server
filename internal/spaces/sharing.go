package spaces

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A space open to its organisation (Core's docs/api.md, "Sharing").
//
// The cells of the membership cache stay what they were: a cell is a
// membership. What a space gives everyone in its organisation is kept apart, in
// one map of the open spaces (orgOpen), and with each person the organisations
// they stand in. So opening or closing a space drops nobody's list, and no
// list grows with the number of open spaces. The settings' limits are applied
// each time access is asked for, never written into spaces.
//
// The map is loaded whole on first use. Every write of spaces.org_role (and
// every move or removal of a space) calls refreshOpen after its commit, which
// reads the row again under openMu; a load holds openMu from before its query
// until the map is stored. So a read of rows and its store are one step, and
// writers in any order end with the row's last value. A refresh that cannot
// read discards the map: the next check loads it again, and a check that cannot
// load it is an error, never "allowed". Lock order: openMu, then mu.

const (
	// MaxAdded is how many open spaces a person may have in their list.
	MaxAdded = 1000
)

var (
	// ErrNoOrganization: the space belongs to no organisation (the personal home).
	ErrNoOrganization = errors.New("the space belongs to no organization")
	// ErrSharingForced: the settings force the access; it is changed there.
	ErrSharingForced = errors.New("the access is set by the settings")
	// ErrSharingRestricted: the settings do not allow this access.
	ErrSharingRestricted = errors.New("the settings do not allow this access")
	// ErrListLimit: the person has added as many spaces as they may.
	ErrListLimit = errors.New("list limit reached")
)

type orgStanding struct {
	tenant string
	// ceiling is what the person's role in the organisation leaves them.
	ceiling perm.Set
}

type openSpace struct {
	tenant string
	access settings.Access // as stored
}

func accessOfRole(role string) settings.Access {
	switch role {
	case store.OrgRoleViewer:
		return settings.AccessRead
	case store.OrgRoleEditor:
		return settings.AccessEdit
	}
	return settings.AccessNone
}

func roleOfAccess(a settings.Access) string {
	switch a {
	case settings.AccessRead:
		return store.OrgRoleViewer
	case settings.AccessEdit:
		return store.OrgRoleEditor
	}
	return store.OrgRoleNone
}

// accessPerms is what an access gives: exactly the built-in viewer or editor.
func accessPerms(a settings.Access) perm.Set {
	role := roleOfAccess(a)
	if role == "" {
		return 0
	}
	ps, _ := perm.ForRole(role)
	return ps
}

// openWord is how Info.OpenTo says an access.
func openWord(a settings.Access) string {
	if a == settings.AccessNone {
		return ""
	}
	return a.String()
}

// sharingRule is what the settings make of a shared space of the tenant: from
// their cache, no query once warm. Never ask it while holding m.mu.
func (m *Manager) sharingRule(ctx context.Context, tenant string) (settings.SharingRule, error) {
	return settings.Of(m.opt.Store).SharingRule(ctx, tenant)
}

// orgsOf are the organisations a person stands in, and those they are suspended
// in.
func (m *Manager) orgsOf(ctx context.Context, userID string) (out []orgStanding, suspended []string, err error) {
	rows, err := store.UserOrgs(ctx, m.opt.Store.Q(), userID)
	if err != nil {
		return nil, nil, err
	}
	for _, r := range rows {
		if r.Suspended {
			suspended = append(suspended, r.TenantID)
			continue
		}
		out = append(out, orgStanding{tenant: r.TenantID, ceiling: authz.SpaceCeiling(r.Role)})
	}
	return out, suspended, nil
}

func (u *userCells) standing(tenant string) (orgStanding, bool) {
	for _, o := range u.orgs {
		if o.tenant == tenant {
			return o, true
		}
	}
	return orgStanding{}, false
}

// openEntry is a space's entry in the map of open spaces, which it loads when
// there is none yet.
func (m *Manager) openEntry(ctx context.Context, id string) (openSpace, bool, error) {
	m.mu.Lock()
	if m.orgOpen != nil {
		e, ok := m.orgOpen[id]
		m.mu.Unlock()
		return e, ok, nil
	}
	m.mu.Unlock()

	m.openMu.Lock()
	defer m.openMu.Unlock()
	m.mu.Lock()
	if m.orgOpen != nil { // loaded while this one waited
		e, ok := m.orgOpen[id]
		m.mu.Unlock()
		return e, ok, nil
	}
	m.mu.Unlock()
	rows, err := store.ListOpenSpaces(ctx, m.opt.Store.Q())
	if err != nil {
		return openSpace{}, false, err
	}
	m.at("sharing.loaded")
	all := make(map[string]openSpace, len(rows))
	for _, r := range rows {
		all[r.ID] = openSpace{tenant: r.TenantID, access: accessOfRole(r.Role)}
	}
	m.mu.Lock()
	m.orgOpen = all
	e, ok := all[id]
	m.mu.Unlock()
	return e, ok, nil
}

// refreshOpen reads a space's row again into the map of open spaces. Call it
// after the commit of anything that may have changed the space's organisation
// or its stored access, or removed it.
func (m *Manager) refreshOpen(ctx context.Context, spaceID string) {
	if m.single != nil {
		return
	}
	m.PageSharingChanged(spaceID)
	ctx = context.WithoutCancel(ctx)
	m.openMu.Lock()
	defer m.openMu.Unlock()
	m.mu.Lock()
	loaded := m.orgOpen != nil
	m.mu.Unlock()
	if !loaded {
		return
	}
	tenant, role, err := store.SpaceOrgRole(ctx, m.opt.Store.Q(), spaceID)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err != nil && !errors.Is(err, store.ErrNotFound):
		m.log.Warn("could not read what a space is open to; the open spaces are read again", "space", spaceID, "error", err)
		m.orgOpen = nil
	case err != nil || role == store.OrgRoleNone:
		delete(m.orgOpen, spaceID)
	default:
		m.orgOpen[spaceID] = openSpace{tenant: tenant, access: accessOfRole(role)}
	}
}

// dropUser forgets what is kept of one person, for a change of their own list.
func (m *Manager) dropUser(userID string) {
	m.mu.Lock()
	m.dropListsLocked(userID)
	m.mu.Unlock()
}

// openTo is the access in effect for the organisation of a space.
func (m *Manager) openTo(ctx context.Context, mt *spaceMeta) (string, error) {
	if mt.personal || mt.tenant == store.DefaultTenantID {
		return "", nil
	}
	e, ok, err := m.openEntry(ctx, mt.id)
	if err != nil {
		return "", err
	}
	stored := settings.AccessNone
	if ok && e.tenant == mt.tenant {
		stored = e.access
	}
	rule, err := m.sharingRule(ctx, mt.tenant)
	if err != nil {
		return "", err
	}
	return openWord(rule.InEffect(stored)), nil
}

// effective is what the person holds in the space: the cell's permissions and
// what the space gives its organisation. member: there is a cell. viaOrg: the
// organisation gives something. Neither: the space is not there for them.
func (m *Manager) effective(ctx context.Context, u *userCells, spaceID string) (ps perm.Set, member, viaOrg bool, err error) {
	cl, member := findCell(u.cells, spaceID)
	ps = cl.perms
	if len(u.orgs) == 0 {
		return ps, member, false, nil
	}
	e, listed, err := m.openEntry(ctx, spaceID)
	if err != nil {
		return 0, false, false, err
	}
	var org perm.Set
	if listed {
		if st, ok := u.standing(e.tenant); ok {
			rule, err := m.sharingRule(ctx, st.tenant)
			if err != nil {
				return 0, false, false, err
			}
			org = accessPerms(rule.InEffect(e.access)) & st.ceiling
		}
	} else {
		// With the access forced open, a space with no choice of its own is open
		// too: only then is its organisation looked up (kept once read).
		forced := false
		for _, st := range u.orgs {
			rule, err := m.sharingRule(ctx, st.tenant)
			if err != nil {
				return 0, false, false, err
			}
			forced = forced || rule.Forced && rule.InEffect(settings.AccessNone) != settings.AccessNone
		}
		if !forced {
			return ps, member, false, nil
		}
		mt, err := m.metaFor(ctx, spaceID)
		if errors.Is(err, ErrNotFound) {
			return ps, member, false, nil
		}
		if err != nil {
			return 0, false, false, err
		}
		if st, ok := u.standing(mt.tenant); ok && !mt.personal {
			rule, err := m.sharingRule(ctx, st.tenant)
			if err != nil {
				return 0, false, false, err
			}
			if rule.Forced {
				org = accessPerms(rule.InEffect(settings.AccessNone)) & st.ceiling
			}
		}
	}
	return ps | org, member, org != 0, nil
}

// --- a space's choice ----------------------------------------------------------

// Sharing is a space's access as the API shows it.
type Sharing struct {
	// OrgID and OrgName are the space's organisation, "" for a space that
	// belongs to none.
	OrgID, OrgName   string
	Access, InEffect settings.Access
	Allowed          []settings.Access
	Reason           *settings.SharingReason
	// CanChange: the caller manages members and the access is not forced.
	// NarrowOnly: they are an administrator who is not a member.
	CanChange, NarrowOnly bool
}

// SharingOf is what the space of the handle is open to.
func (m *Manager) SharingOf(ctx context.Context, h *Handle) (Sharing, error) {
	if m.single != nil {
		return Sharing{}, ErrNotFound
	}
	out := Sharing{Allowed: []settings.Access{settings.AccessNone}, NarrowOnly: h.Info.ViaAdmin}
	if h.Info.Personal || h.Info.TenantID == store.DefaultTenantID {
		return out, nil
	}
	tenant, role, err := store.SpaceOrgRole(ctx, m.opt.Store.Q(), h.Info.ID)
	if errors.Is(err, store.ErrNotFound) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		return out, err
	}
	out.OrgID = tenant
	if ref, ok := m.opt.Store.TenantRefOf(tenant); ok {
		out.OrgName = ref.Name
	}
	out.Access = accessOfRole(role)
	out.InEffect = rule.InEffect(out.Access)
	out.Allowed, out.Reason = rule.Allowed(), rule.Reason()
	out.CanChange = h.Info.Perms.Has(perm.Members) && !rule.Forced
	return out, nil
}

// SetSharing stores the choice of the space of the handle, which the caller
// holds `members` in, and returns the choice it replaced (want itself when
// nothing was written). The refusals, in order: ErrPersonal,
// ErrNoOrganization, ErrSharingForced, ErrTakeover (an administrator who is not
// a member would widen it), ErrSharingRestricted, store.ErrOutranked.
func (m *Manager) SetSharing(ctx context.Context, actorID string, h *Handle, want settings.Access) (from settings.Access, err error) {
	switch {
	case m.single != nil:
		return 0, ErrNotFound
	case h.Info.Personal:
		return 0, ErrPersonal
	case h.Info.TenantID == store.DefaultTenantID:
		return 0, ErrNoOrganization
	}
	rule, err := m.sharingRule(ctx, h.Info.TenantID)
	if err != nil {
		return 0, err
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		tenant, role, err := store.SpaceOrgRole(ctx, q, h.Info.ID)
		if err != nil {
			return err
		}
		if tenant != h.Info.TenantID {
			return ErrNotFound // moved since it was opened
		}
		from = accessOfRole(role)
		switch {
		case from == want:
			return nil
		case rule.Forced:
			return ErrSharingForced
		case h.Info.ViaAdmin && want > from:
			return ErrTakeover
		case !slices.Contains(rule.Allowed(), want):
			return ErrSharingRestricted
		}
		// A member holds what they give or take away, by their own roles as
		// stored: what the organisation's access gives them does not count.
		if !h.Info.ViaAdmin && (from == settings.AccessEdit || want == settings.AccessEdit) {
			ps, err := store.SpacePermsOf(ctx, q, h.Info.ID, actorID)
			if err != nil {
				return err
			}
			if !ps.Has(perm.Write) {
				return store.ErrOutranked
			}
		}
		return store.SetSpaceOrgRole(ctx, q, h.Info.ID, roleOfAccess(want))
	})
	if errors.Is(err, store.ErrNotFound) {
		return 0, ErrNotFound
	}
	if err != nil {
		return from, err
	}
	if from != want {
		m.refreshOpen(ctx, h.Info.ID)
	}
	return from, nil
}

// --- a new space -------------------------------------------------------------

type newAccessKey struct{}

// WithNewAccess asks for this access on a space made under ctx, instead of the
// organisation's default. CheckNewAccess says whether it may be asked.
func WithNewAccess(ctx context.Context, a settings.Access) context.Context {
	return context.WithValue(ctx, newAccessKey{}, a)
}

// CheckNewAccess says whether the person's next space may be made with this
// access: ErrNoOrganization, ErrSharingForced or ErrSharingRestricted.
func (m *Manager) CheckNewAccess(ctx context.Context, userID string, a settings.Access) error {
	tenant, err := m.opt.Store.PrimaryTenant(ctx, userID, authz.TenantSpacesCreate) // where it would be made
	if err != nil {
		return err
	}
	if tenant == "" || tenant == store.DefaultTenantID {
		if a != settings.AccessNone {
			return ErrNoOrganization
		}
		return nil
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		return err
	}
	switch {
	case rule.Forced && a != rule.InEffect(a):
		return ErrSharingForced
	case !rule.Forced && !slices.Contains(rule.Allowed(), a):
		return ErrSharingRestricted
	}
	return nil
}

// newSpaceRole is the choice to store in a shared space being made in the
// tenant: what was asked for, else the organisation's default. Call it before
// the transaction that makes the space (the settings are not read in one).
func (m *Manager) newSpaceRole(ctx context.Context, tenant string) (string, error) {
	if tenant == "" || tenant == store.DefaultTenantID {
		return store.OrgRoleNone, nil
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		return "", err
	}
	a, asked := ctx.Value(newAccessKey{}).(settings.Access)
	if !asked {
		return roleOfAccess(rule.New()), nil
	}
	return roleOfAccess(a), nil
}

func storeNewRole(ctx context.Context, q store.Q, spaceID, role string) error {
	if role == store.OrgRoleNone {
		return nil
	}
	return store.SetSpaceOrgRole(ctx, q, spaceID, role)
}

// Shared completes the Info of a space just made or changed with what it is
// open to.
func (m *Manager) Shared(ctx context.Context, userID string, in Info) Info {
	if m.single != nil {
		return in
	}
	if now, ok, err := m.infoOf(ctx, userID, in.ID); err == nil && ok {
		in.ViaOrg, in.OpenTo = now.ViaOrg, now.OpenTo
	}
	return in
}

// OpenToOf is the access in effect of a shared space of the tenant whose stored
// choice (spaces.org_role) is role: "read", "edit" or "" for none.
func (m *Manager) OpenToOf(ctx context.Context, tenant string, personal bool, role string) string {
	if m.single != nil || personal || tenant == store.DefaultTenantID {
		return ""
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		m.log.Warn("could not read the sharing settings", "tenant", tenant, "error", err)
		return ""
	}
	return openWord(rule.InEffect(accessOfRole(role)))
}

// AccessOfRole is the access a stored choice (spaces.org_role) says.
func AccessOfRole(role string) settings.Access { return accessOfRole(role) }

// --- a person's own list ------------------------------------------------------

// AddToList puts a space that is open to the person in their list; nothing for
// a space they are a member of. ErrNotFound for one they cannot see,
// ErrForbidden when the organisation's access gives them nothing (an
// administrator who is viewing it), ErrListLimit.
func (m *Manager) AddToList(ctx context.Context, userID, spaceID string) error {
	if m.single != nil {
		return ErrNotFound
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return err
	}
	_, member, viaOrg, err := m.effective(ctx, u, spaceID)
	switch {
	case err != nil:
		return err
	case member:
		return nil
	case !viaOrg:
		return ErrForbidden
	}
	var ok bool
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		ok, err = store.AddSpaceToList(ctx, q, userID, spaceID, MaxAdded, m.opt.Now())
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return ErrNotFound
	case err != nil:
		return err
	case !ok:
		return ErrListLimit
	}
	m.dropUser(userID)
	return nil
}

// RemoveFromList takes a space out of the person's list and unpins it; nothing
// for a space they are a member of. ErrNotFound for one that is not open to
// them.
func (m *Manager) RemoveFromList(ctx context.Context, userID, spaceID string) error {
	if m.single != nil {
		return ErrNotFound
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return err
	}
	_, member, viaOrg, err := m.effective(ctx, u, spaceID)
	switch {
	case err != nil:
		return err
	case member:
		return nil
	case !viaOrg:
		return ErrNotFound
	}
	if err := m.opt.Store.Tx(ctx, func(q store.Q) error { return store.RemoveSpaceFromList(ctx, q, userID, spaceID) }); err != nil {
		return err
	}
	m.dropUser(userID)
	return nil
}

// --- the spaces open to an organisation --------------------------------------

// OpenSpace is one space of an organisation that is open to it.
type OpenSpace struct {
	ID, Name, NameKey string
	Icon              space.Icon
	// Access is what the organisation's access gives the caller.
	Access settings.Access
	// Listed: the space is in the caller's list already.
	Listed bool
}

// OpenSpaces lists the tenant's spaces open to it, for a person who stands in
// it, by name from after (afterKey, afterID), at most limit+1 (the extra one
// says there is more). Nothing is opened.
func (m *Manager) OpenSpaces(ctx context.Context, userID, tenant, query, afterKey, afterID string, limit int) ([]OpenSpace, error) {
	if m.single != nil || tenant == "" || tenant == store.DefaultTenantID {
		return nil, nil
	}
	u, err := m.userOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	st, ok := u.standing(tenant)
	if !ok {
		return nil, nil
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		return nil, err
	}
	// What the settings make of each stored choice decides the query.
	var roles []string
	for _, a := range []settings.Access{settings.AccessNone, settings.AccessRead, settings.AccessEdit} {
		if accessPerms(rule.InEffect(a))&st.ceiling != 0 {
			roles = append(roles, roleOfAccess(a))
		}
	}
	if len(roles) == 0 {
		return nil, nil
	}
	rows, err := store.ListOrgSpaces(ctx, m.opt.Store.Q(), store.OrgSpacesFilter{Tenant: tenant, Roles: roles, Query: query, AfterKey: afterKey, AfterID: afterID, Limit: limit + 1})
	if err != nil {
		return nil, err
	}
	out := make([]OpenSpace, len(rows))
	for i, r := range rows {
		a := rule.InEffect(accessOfRole(r.Role))
		if a == settings.AccessEdit && !st.ceiling.Has(perm.Write) {
			a = settings.AccessRead
		}
		_, member := findCell(u.cells, r.ID)
		_, added := slices.BinarySearch(u.added, r.ID)
		out[i] = OpenSpace{ID: r.ID, Name: r.Name, NameKey: r.NameKey, Icon: IconOfKey(r.Icon), Access: a, Listed: member || added}
	}
	return out, nil
}
