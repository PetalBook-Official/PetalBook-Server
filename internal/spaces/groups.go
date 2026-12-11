package spaces

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// Groups (milestone 3.2): sets of people that are members of shared spaces.
// This file is the groups' side of the membership cache: every change here
// drops exactly the people it touches (see cache.go) and nobody else.

// The limits of docs/api.md, "Limits".
const (
	MaxGroups          = 10_000
	MaxGroupPeople     = 100_000
	MaxUserGroups      = 1_000
	MaxSpaceGroups     = 200
	MaxAddPeople       = 500
	maxGroupNameRunes  = 80
	maxGroupDescRunes  = 500
	defaultGroupsLimit = 50
)

var (
	// ErrGroupNotFound: no such group.
	ErrGroupNotFound = errors.New("no such group")
	// ErrGroupExists: another group has the name.
	ErrGroupExists = errors.New("a group with that name exists already")
	// ErrGroupSynced: a synced group's people come from sign-in only.
	ErrGroupSynced = errors.New("the people of a synced group come from sign-in and cannot be changed by hand")
	// ErrGroupNotSynced: a mapping can only feed a synced group.
	ErrGroupNotSynced = errors.New("only a synced group can be mapped from a provider")
	// ErrGroupLimit wraps what limit was met.
	ErrGroupLimit = errors.New("group limit reached")
	// ErrGroupNotMember: the group is not a member of the space.
	ErrGroupNotMember = errors.New("that group is not a member of this space")
	// ErrGroupMember: the group is a member of the space already.
	ErrGroupMember = errors.New("that group is a member of this space already")
	// ErrNotInGroup: the person is not in the group.
	ErrNotInGroup = errors.New("that user is not in this group")
	// ErrViaGroup: someone who reaches a space only through groups cannot leave it.
	ErrViaGroup = errors.New("you are in this space through a group")
	// ErrGroupAdminViewer: a viewer of the organisation is not made the administrator of a group.
	ErrGroupAdminViewer = errors.New("a viewer of the organisation cannot administer a group")
	// ErrGroupAdminInactive: a person whose membership of the organisation is suspended (or is not one) is not made the
	// administrator of a group.
	ErrGroupAdminInactive = errors.New("only an active member of the organisation can administer a group")
	// ErrGroupRestricted: who is in the group is for the organisation's administrators.
	ErrGroupRestricted = errors.New("only the organisation's administrators add people to a group that holds custom roles of the organisation or the right to manage a space or its members")
	// ErrNotGroupAdmin: the person acting as the group's administrator is not one (any more).
	ErrNotGroupAdmin = errors.New("you do not administer this group")
	// ErrGroupAdminsOnly: a group's administrators are changed by the organisation's administrators
	// (or by the group's own, when the organisation lets them appoint).
	ErrGroupAdminsOnly = errors.New("only the organisation's administrators change a group's administrators")
)

// MissingUsersError is the answer to adding people who do not exist.
type MissingUsersError struct{ Missing []string }

func (e *MissingUsersError) Error() string { return "some of those users do not exist" }

// GroupInUseError: a group that is in spaces or mapped cannot be deleted without force.
type GroupInUseError struct{ Spaces, Mappings int }

func (e *GroupInUseError) Error() string {
	return fmt.Sprintf("the group is a member of %d space(s) and mapped by %d provider entries; delete it with force=1 to remove it anyway", e.Spaces, e.Mappings)
}

// ViaGroupError carries the names of the groups.
type ViaGroupError struct{ Groups []string }

func (e *ViaGroupError) Error() string {
	return "you are in this space through " + strings.Join(e.Groups, ", ") + "; ask a space owner to remove the group, or its administrator to remove you from it"
}

func limitErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrGroupLimit, fmt.Sprintf(format, a...))
}

func (m *Manager) needAccounts() error {
	if m.single != nil {
		return ErrNotFound
	}
	return nil
}

// cleanGroupName checks a group's name and description.
func cleanGroupName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > maxGroupNameRunes || !utf8.ValidString(name) {
		return "", fmt.Errorf("%w: a group name is 1 to %d characters", ErrInvalid, maxGroupNameRunes)
	}
	if strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", fmt.Errorf("%w: a group name cannot contain control characters", ErrInvalid)
	}
	return name, nil
}

func cleanGroupDesc(d string) (string, error) {
	d = strings.TrimSpace(d)
	if utf8.RuneCountInString(d) > maxGroupDescRunes || !utf8.ValidString(d) {
		return "", fmt.Errorf("%w: a group description is at most %d characters", ErrInvalid, maxGroupDescRunes)
	}
	return d, nil
}

// --- the groups themselves (administrators) ----------------------------------------

// CreateGroup makes a group of source "local" or "synced".
func (m *Manager) CreateGroup(ctx context.Context, tenantID, name, description, source string) (*store.Group, error) {
	if err := m.needAccounts(); err != nil {
		return nil, err
	}
	if source != store.GroupLocal && source != store.GroupSynced {
		return nil, fmt.Errorf("%w: source is local or synced", ErrInvalid)
	}
	name, err := cleanGroupName(name)
	if err != nil {
		return nil, err
	}
	if description, err = cleanGroupDesc(description); err != nil {
		return nil, err
	}
	now := m.opt.Now()
	g := store.Group{TenantID: tenantID, Name: name, Description: description, Source: source, Created: now, Updated: now}
	for try := 0; ; try++ {
		g.ID = m.newGroupID(now)
		err = m.opt.Store.Tx(ctx, func(q store.Q) error {
			// The tenant is held to the commit, so creations at once are
			// counted one after the other.
			if err := store.LockTenant(ctx, q, tenantID); err != nil {
				return err
			}
			n, err := store.CountGroups(ctx, q, store.InTenant(tenantID))
			if err != nil {
				return err
			}
			if n >= MaxGroups {
				return limitErr("A tenant has at most %d groups; this one has %d.", MaxGroups, n)
			}
			return store.InsertGroup(ctx, q, g)
		})
		on, unique := store.UniqueOn(err)
		if !unique {
			break
		}
		// The name's index is groups.name_key (SQLite) or groups_name_key_key
		// (PostgreSQL); anything else is the id, which a new one fixes.
		if strings.Contains(on, "name_key") || strings.Contains(on, "tenant_name") || try >= 4 {
			return nil, ErrGroupExists
		}
	}
	if err != nil {
		return nil, err
	}
	return m.Group(ctx, store.AllTenants(), g.ID)
}

// newGroupID is a fresh random id (or the test's).
func (m *Manager) newGroupID(now time.Time) string {
	if m.testID != nil {
		if id := m.testID(); id != "" {
			return id
		}
	}
	return page.NewID(now)
}

// Group returns a group with its counts.
func (m *Manager) Group(ctx context.Context, sc store.Scope, id string) (*store.Group, error) {
	if err := m.needAccounts(); err != nil {
		return nil, err
	}
	g, err := store.GetGroup(ctx, m.opt.Store.Q(), sc, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrGroupNotFound
	}
	return g, err
}

// ListGroups pages the groups (see store.GroupFilter).
func (m *Manager) ListGroups(ctx context.Context, sc store.Scope, f store.GroupFilter) ([]store.Group, string, error) {
	if err := m.needAccounts(); err != nil {
		return nil, "", err
	}
	return store.ListGroups(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), sc, f)
}

// UpdateGroup renames a group and/or changes its description (nil leaves one
// as it is). It returns the group and the names of the fields that changed.
func (m *Manager) UpdateGroup(ctx context.Context, sc store.Scope, id string, name, description *string) (*store.Group, []string, error) {
	if err := m.needAccounts(); err != nil {
		return nil, nil, err
	}
	cur, err := m.Group(ctx, sc, id)
	if err != nil {
		return nil, nil, err
	}
	newName, newDesc := cur.Name, cur.Description
	var changed []string
	if name != nil {
		if newName, err = cleanGroupName(*name); err != nil {
			return nil, nil, err
		}
		if newName != cur.Name {
			changed = append(changed, "name")
		}
	}
	if description != nil {
		if newDesc, err = cleanGroupDesc(*description); err != nil {
			return nil, nil, err
		}
		if newDesc != cur.Description {
			changed = append(changed, "description")
		}
	}
	if len(changed) > 0 {
		err = store.UpdateGroup(ctx, m.opt.Store.Q(), id, newName, newDesc, m.opt.Now())
		if store.IsUnique(err) {
			return nil, nil, ErrGroupExists
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil, ErrGroupNotFound
		}
		if err != nil {
			return nil, nil, err
		}
	}
	g, err := m.Group(ctx, sc, id)
	return g, changed, err
}

// DeleteGroup deletes a group. mappings is how many provider entries map to it
// (the providers' settings are not the database's): without force a group that
// is in spaces or mapped is refused. The group's people lose what it gave them
// at their very next request; nothing else is deleted. by is the caller, when the act is theirs: they must hold every
// key of the custom roles the group holds (store.ErrOutranked).
func (m *Manager) DeleteGroup(ctx context.Context, sc store.Scope, id string, force bool, mappings int, by ...authz.Subject) (*store.Group, error) {
	if err := m.needAccounts(); err != nil {
		return nil, err
	}
	var g *store.Group
	var people []string
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		// Locked before its people are read: no one joins it until this commits.
		if err := store.LockGroup(ctx, q, id); err != nil {
			return err
		}
		var err error
		if g, err = store.GetGroup(ctx, q, sc, id); err != nil {
			return err
		}
		if !force && (g.Spaces > 0 || mappings > 0) {
			return &GroupInUseError{Spaces: g.Spaces, Mappings: mappings}
		}
		// Deleting a group takes the custom roles it holds from its people: not for someone who does not hold them (2.4).
		if len(by) > 0 {
			if err := store.CoverGroup(ctx, q, by[0], g.TenantID, id); err != nil {
				return err
			}
		}
		if people, err = store.GroupUserIDs(ctx, q, id); err != nil {
			return err
		}
		m.at("group-people-read")
		return store.DeleteGroup(ctx, q, id)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	m.MembershipChanged(people...)
	return g, nil
}

// GroupPeople pages the people of a group.
func (m *Manager) GroupPeople(ctx context.Context, sc store.Scope, id, query, cursor string, limit int) ([]store.GroupPerson, string, error) {
	if _, err := m.Group(ctx, sc, id); err != nil {
		return nil, "", err
	}
	return store.ListGroupPeople(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), id, query, cursor, limit)
}

// GroupSpaces pages the spaces a group is a member of.
func (m *Manager) GroupSpaces(ctx context.Context, sc store.Scope, id, cursor string, limit int) ([]store.GroupSpaceRef, string, error) {
	if _, err := m.Group(ctx, sc, id); err != nil {
		return nil, "", err
	}
	return store.ListGroupSpaces(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), id, cursor, limit)
}

// GroupJoin is who adds people to a group, and how.
type GroupJoin struct {
	// By is the person adding ("" for none: a sync, a test).
	By string
	// Explicit says By adds themselves on purpose, as an audited takeover of
	// what the group reaches: the caller has asked for a reason and checked
	// the takeover key (tenant.spaces.takeover).
	Explicit bool
	// GroupAdmin says By acts as the group's administrator, not the organisation's: the group must be one whose
	// people they may change (ErrGroupRestricted otherwise), and Caller is not asked, as they hold no key of the
	// organisation at all.
	GroupAdmin bool
	// Caller is the subject of the person adding, when the act is theirs to make: they must hold every key of the
	// custom roles the group holds, or nobody is added (store.ErrOutranked, docs/design/custom-roles.md, 2.4).
	// Nil for a sync.
	Caller *authz.Subject
}

// AddGroupPeople adds people to a local group, all or nothing. It returns how
// many were added, how many were in it already, the ids of those added, and
// what join.By gained by joining (GroupGain).
//
// Someone who adds themselves to a group that holds a role in a space would
// take that role without the space's owners having a say: when that gives
// them anything they do not hold there already (as a member, or through
// another group), it is ErrTakeover unless join.Explicit. So is joining a
// group that holds a custom role outside spaces: its keys would be theirs.
// Adding other people is not asked about.
func (m *Manager) AddGroupPeople(ctx context.Context, sc store.Scope, id string, userIDs []string, join GroupJoin) (added, already int, ids []string, gained GroupGain, err error) {
	if err := m.needAccounts(); err != nil {
		return 0, 0, nil, GroupGain{}, err
	}
	seen := map[string]bool{}
	var want []string
	for _, u := range userIDs {
		if !seen[u] {
			seen[u] = true
			want = append(want, u)
		}
	}
	if len(want) < 1 || len(userIDs) > MaxAddPeople {
		return 0, 0, nil, GroupGain{}, fmt.Errorf("%w: userIds holds 1 to %d ids", ErrInvalid, MaxAddPeople)
	}
	var fresh []string
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockGroup(ctx, q, id); err != nil {
			return err
		}
		g, err := store.GetGroup(ctx, q, sc, id)
		if err != nil {
			return err
		}
		if g.Source != store.GroupLocal {
			return ErrGroupSynced
		}
		if join.GroupAdmin {
			if err := m.needGroupAdmin(ctx, q, g, join.By); err != nil {
				return err
			}
		}
		// The people must be of the group's own tenant: another tenant's person
		// is reported as unknown, whoever asks.
		have, err := store.ExistingUsers(ctx, q, store.InTenant(g.TenantID), want)
		if err != nil {
			return err
		}
		var missing []string
		for _, u := range want {
			if !have[u] {
				missing = append(missing, u)
			}
		}
		if len(missing) > 0 {
			return &MissingUsersError{Missing: missing}
		}
		// The people are held (after the group, the order AddLocalMembers
		// takes) before their groups are counted: adds of one person to two
		// groups at once are counted one after the other.
		if err := store.LockPeople(ctx, q, want); err != nil {
			return err
		}
		in, groupsOf, err := store.LocalMembers(ctx, q, id, want)
		if err != nil {
			return err
		}
		for _, u := range want {
			if !in[u] {
				fresh = append(fresh, u)
			}
		}
		already = len(want) - len(fresh)
		if len(fresh) == 0 {
			return nil
		}
		// What the group gives is read here, in the transaction that adds: after the group's lock, so a role
		// given to it meanwhile is seen.
		if join.GroupAdmin {
			if err := m.groupAdminMayChange(ctx, q, id); err != nil {
				return err
			}
		}
		if join.Caller != nil {
			if err := store.CoverGroup(ctx, q, *join.Caller, g.TenantID, id); err != nil {
				return err
			}
		}
		for _, u := range fresh {
			if groupsOf[u]+1 > MaxUserGroups {
				return limitErr("A person is in at most %d groups.", MaxUserGroups)
			}
		}
		n, err := store.CountGroupPeople(ctx, q, id)
		if err != nil {
			return err
		}
		if n+len(fresh) > MaxGroupPeople {
			return limitErr("A group has at most %d people.", MaxGroupPeople)
		}
		if join.By != "" && slices.Contains(fresh, join.By) {
			if gained.Spaces, err = gainedByJoining(ctx, q, id, join.By); err != nil {
				return err
			}
			if m.opt.Store.CustomRoles() {
				if gained.Roles, err = store.GroupRoleIDs(ctx, q, id); err != nil {
					return err
				}
			}
			if !gained.Empty() && !join.Explicit {
				return ErrTakeover
			}
		}
		return store.AddLocalMembers(ctx, q, id, fresh, m.opt.Now())
	})
	if errors.Is(err, store.ErrNotFound) {
		return 0, 0, nil, GroupGain{}, ErrGroupNotFound
	}
	if err != nil {
		return 0, 0, nil, GroupGain{}, err
	}
	m.MembershipChanged(fresh...)
	return len(fresh), already, fresh, gained, nil
}

// GroupGain is what someone gains by joining a group: the spaces in which it
// gives them a permission they did not hold, and the custom roles outside
// spaces it holds.
type GroupGain struct {
	Spaces, Roles []string
}

// Empty reports whether joining gained nothing.
func (g GroupGain) Empty() bool { return len(g.Spaces) == 0 && len(g.Roles) == 0 }

// gainedByJoining lists the spaces in which joining the group gives the
// person a permission they do not hold there now, in order.
func gainedByJoining(ctx context.Context, q store.Q, groupID, userID string) ([]string, error) {
	roles, err := store.GroupSpacePerms(ctx, q, groupID)
	if err != nil || len(roles) == 0 {
		return nil, err
	}
	have, err := store.ListUserAccess(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	held := map[string]perm.Set{}
	for _, a := range have {
		held[a.SpaceID] |= a.Perms
	}
	var out []string
	for sp, s := range roles {
		if s&^held[sp] != 0 {
			out = append(out, sp)
		}
	}
	slices.Sort(out)
	return out, nil
}

// RemoveGroupPerson removes a person from a local group.
//
// by is the caller, when the act is theirs: refused (store.ErrOutranked) unless they hold every key of the custom
// roles the group holds, which the person loses.
func (m *Manager) RemoveGroupPerson(ctx context.Context, sc store.Scope, id, userID string, by ...authz.Subject) error {
	return m.removeGroupPerson(ctx, sc, id, userID, by, nil)
}

// GroupAdminRule is what a group's administrator may do to the people of the group: they never take another
// administrator out, unless the organisation lets administrators appoint (CanAppoint).
type GroupAdminRule struct {
	Actor      string
	CanAppoint bool
}

// RemoveGroupPersonAs is RemoveGroupPerson for the group's own administrator. ErrGroupAdminsOnly when the person
// administers the group and is not the actor, and appointing is not the actor's.
func (m *Manager) RemoveGroupPersonAs(ctx context.Context, sc store.Scope, id, userID string, rule GroupAdminRule) error {
	return m.removeGroupPerson(ctx, sc, id, userID, nil, &rule)
}

func (m *Manager) removeGroupPerson(ctx context.Context, sc store.Scope, id, userID string, by []authz.Subject, rule *GroupAdminRule) error {
	if err := m.needAccounts(); err != nil {
		return err
	}
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockGroup(ctx, q, id); err != nil {
			return err
		}
		g, err := store.GetGroup(ctx, q, sc, id)
		if err != nil {
			return err
		}
		if g.Source != store.GroupLocal {
			return ErrGroupSynced
		}
		if len(by) > 0 {
			if err := store.CoverGroup(ctx, q, by[0], g.TenantID, id); err != nil {
				return err
			}
		}
		if rule != nil {
			if err := m.needGroupAdmin(ctx, q, g, rule.Actor); err != nil {
				return err
			}
		}
		if rule != nil && userID != rule.Actor && !rule.CanAppoint {
			if adm, err := store.IsGroupAdmin(ctx, q, id, userID); err != nil {
				return err
			} else if adm {
				return ErrGroupAdminsOnly
			}
		}
		return store.RemoveLocalMember(ctx, q, id, userID)
	})
	if errors.Is(err, store.ErrNotFound) {
		if _, gerr := m.Group(ctx, sc, id); gerr != nil {
			return gerr
		}
		return ErrNotInGroup
	}
	if err != nil {
		return err
	}
	m.MembershipChanged(userID)
	return nil
}

// needGroupAdmin refuses (ErrNotGroupAdmin) the person who acts as the group's administrator when they are not
// one now: unmarked, or no longer an active non-viewer member of the organisation, since the route let them
// through. Called in the transaction that changes the people, after the group's lock.
func (m *Manager) needGroupAdmin(ctx context.Context, q store.Q, g *store.Group, actor string) error {
	ok, err := store.StandsAsGroupAdmin(ctx, q, store.InTenant(g.TenantID), g.TenantID, g.ID, actor)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotGroupAdmin
	}
	return nil
}

// groupAdminMayChange refuses (ErrGroupRestricted) a change of the people of a group by its own administrator
// when the group gives more than being in it: custom roles of the organisation (their keys are the
// administrators'), or the right to manage a space or its members somewhere (who is in such a group decides who
// manages those spaces). Called in the transaction that changes the people, after the group's lock.
func (m *Manager) groupAdminMayChange(ctx context.Context, q store.Q, groupID string) error {
	if m.opt.Store.CustomRoles() {
		roles, err := store.GroupRoleIDs(ctx, q, groupID)
		if err != nil {
			return err
		}
		if len(roles) > 0 {
			return ErrGroupRestricted
		}
	}
	held, err := store.GroupSpacePerms(ctx, q, groupID)
	if err != nil {
		return err
	}
	for _, ps := range held {
		if ps.Has(perm.Manage) || ps.Has(perm.Members) {
			return ErrGroupRestricted
		}
	}
	return nil
}

// SetGroupAdmin makes a person of a group its administrator, or takes that from them, in a group of the scope. It
// reports whether anything changed. ErrNotInGroup for someone who is not in it (a synced group's people included:
// they are marked too), ErrGroupAdminViewer for a viewer of the organisation, ErrGroupAdminInactive for someone whose
// membership of it is suspended.
func (m *Manager) SetGroupAdmin(ctx context.Context, sc store.Scope, id, userID string, admin bool) (bool, error) {
	if err := m.needAccounts(); err != nil {
		return false, err
	}
	var changed bool
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockGroup(ctx, q, id); err != nil {
			return err
		}
		g, err := store.GetGroup(ctx, q, sc, id)
		if err != nil {
			return err
		}
		if admin {
			var role, state string
			err := q.QueryRow(ctx, `SELECT role, state FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, g.TenantID, userID).Scan(&role, &state)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				// No row: a plain member of the default tenant (active), or no member at all, who is not in the
				// group either (ErrNotInGroup below).
			case err != nil:
				return err
			case state != store.MemberActive:
				return ErrGroupAdminInactive
			case role == "viewer":
				return ErrGroupAdminViewer
			}
		}
		changed, err = store.SetGroupAdmin(ctx, q, id, userID, admin)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotInGroup
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, ErrGroupNotFound
	}
	return changed, err
}

// GroupPerson returns one person of a group as GroupPeople lists them (ErrNotInGroup when they are not in it).
func (m *Manager) GroupPerson(ctx context.Context, sc store.Scope, id, userID string) (*store.GroupPerson, error) {
	if _, err := m.Group(ctx, sc, id); err != nil {
		return nil, err
	}
	p, err := store.GroupPersonOf(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), id, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotInGroup
	}
	return p, err
}

// IsGroupAdmin reports whether a person is marked as a group's administrator (their standing in the
// organisation is the caller's to check).
func (m *Manager) IsGroupAdmin(ctx context.Context, userID, groupID string) (bool, error) {
	if m.single != nil {
		return false, nil
	}
	return store.IsGroupAdmin(ctx, m.opt.Store.Q(), groupID, userID)
}

// AdminGroupIDs lists the groups a person is marked as the administrator of.
func (m *Manager) AdminGroupIDs(ctx context.Context, userID string) ([]string, error) {
	if m.single != nil {
		return nil, nil
	}
	return store.AdminGroupIDs(ctx, m.opt.Store.Q(), userID)
}

// FindGroups finds groups by part of the name, for anyone signed in.
func (m *Manager) FindGroups(ctx context.Context, sc store.Scope, query string, limit int) ([]store.GroupRef, error) {
	if err := m.needAccounts(); err != nil {
		return nil, err
	}
	return store.SearchGroups(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), sc, query, limit)
}

// GroupsOf lists a person's groups.
func (m *Manager) GroupsOf(ctx context.Context, userID string) ([]store.GroupRef, error) {
	if err := m.needAccounts(); err != nil {
		return nil, err
	}
	return store.UserGroups(ctx, m.opt.Store.Q(), userID)
}

// --- groups as members of a space ---------------------------------------------------

// MemberView is a direct member with how groups add to them.
type MemberView struct {
	store.Member
	// ViaGroups: a group of theirs is a member of the space too.
	ViaGroups bool
	// EffectivePerms is what their own role (Member.Perms) and their groups' roles give together, and
	// EffectiveRole names that (EffectiveRole).
	EffectivePerms perm.Set
	EffectiveRole  string
	// EffectiveRoleName is the name of EffectiveRole when it is a space role.
	EffectiveRoleName string
}

// RoleSets is what each space role of the organisation holds, by id, for naming what a stored role gives (see
// PermsOfRole): nil while no custom role exists, and while the organisation does not have the feature custom roles
// (its roles then give nothing).
func (m *Manager) RoleSets(ctx context.Context, tenant string) (map[string]store.SpaceRoleDef, error) {
	st := m.opt.Store
	if !st.CustomRoles() || !st.RolesOn(ctx, tenant) {
		return nil, nil
	}
	return store.SpaceRoleSets(ctx, st.Q(), tenant)
}

// PermsOfRole is what a stored role of a space holds: a built-in role's set, a space role's as sets has it, and
// nothing for an id it does not know.
func PermsOfRole(sets map[string]store.SpaceRoleDef, role string) perm.Set {
	if ps, ok := perm.ForRole(role); ok {
		return ps
	}
	return sets[role].Perms
}

// RoleNameOf is the name of a stored role that is a space role as sets has it; "" for a built-in role and for an id
// that is no role of the organisation.
func RoleNameOf(sets map[string]store.SpaceRoleDef, role string) string {
	if perm.ValidRole(role) {
		return ""
	}
	return sets[role].Name
}

// EffectiveRole is what a direct role ("" for none) and the roles of groups give together, and the role that
// names it: the built-in role with exactly those permissions (the owner role only when one of them is itself the
// owner role: a custom role that holds the same permissions is no owner), else the id of a space role with exactly
// those permissions, else "".
func EffectiveRole(sets map[string]store.SpaceRoleDef, direct string, groups []store.SpaceGroup) (string, perm.Set) {
	roles := make([]string, 0, len(groups)+1)
	roles = append(roles, direct)
	for _, g := range groups {
		roles = append(roles, g.Role)
	}
	return NameRoles(sets, roles)
}

// NameRoles is EffectiveRole for the roles of the union.
func NameRoles(sets map[string]store.SpaceRoleDef, roles []string) (string, perm.Set) {
	var ps perm.Set
	owner := false
	for _, r := range roles {
		ps |= PermsOfRole(sets, r)
		owner = owner || perm.IsOwner(r)
	}
	if n := perm.RoleFor(ps); n != "" && (n != perm.Owner || owner) {
		return n, ps
	}
	var best string
	for _, r := range roles {
		if _, builtIn := perm.ForRole(r); !builtIn && r != "" && sets[r].Perms == ps && (best == "" || r < best) {
			best = r
		}
	}
	return best, ps
}

// MembersView lists the direct members (owners first) and the groups of the
// open space. Neither is expanded: a space has at most MaxSpaceGroups groups.
func (m *Manager) MembersView(ctx context.Context, h *Handle, userID string) ([]MemberView, []store.SpaceGroup, error) {
	if m.single != nil {
		return nil, nil, ErrNotFound
	}
	q := m.opt.Store.Q()
	l, err := store.ListMembers(ctx, q, h.Info.ID)
	if err != nil {
		return nil, nil, err
	}
	groups, err := store.ListSpaceGroups(ctx, q, h.Info.ID, userID)
	if err != nil {
		return nil, nil, err
	}
	var via map[string][]string
	if len(groups) > 0 {
		if via, err = store.MemberViaGroups(ctx, q, h.Info.ID); err != nil {
			return nil, nil, err
		}
	}
	sets, err := m.RoleSets(ctx, h.Info.TenantID)
	if err != nil {
		return nil, nil, err
	}
	for i := range groups {
		groups[i].Perms = PermsOfRole(sets, groups[i].Role)
		groups[i].RoleName = RoleNameOf(sets, groups[i].Role)
	}
	out := make([]MemberView, len(l))
	for i, mem := range l {
		name, ps := NameRoles(sets, append([]string{mem.Role}, via[mem.UserID]...))
		mem.Perms = PermsOfRole(sets, mem.Role)
		mem.RoleName = RoleNameOf(sets, mem.Role)
		out[i] = MemberView{Member: mem, ViaGroups: len(via[mem.UserID]) > 0, EffectivePerms: ps, EffectiveRole: name,
			EffectiveRoleName: RoleNameOf(sets, name)}
	}
	return out, groups, nil
}

// EffectiveMembers pages everyone who can reach the open space, with how.
func (m *Manager) EffectiveMembers(ctx context.Context, h *Handle, query, cursor string, limit int) ([]store.EffectivePerson, string, error) {
	if m.single != nil {
		return nil, "", ErrNotFound
	}
	return store.ListEffective(ctx, m.opt.Store.Q(), m.opt.Store.Dialect(), h.Info.ID, query, cursor, limit)
}

// AddSpaceGroup makes a group a member of the open (shared) space.
func (m *Manager) AddSpaceGroup(ctx context.Context, h *Handle, userID, groupID, role string) (*store.SpaceGroup, error) {
	if err := m.needMembers(h); err != nil {
		return nil, err
	}
	if err := checkRole(role); err != nil {
		return nil, err
	}
	if h.Info.Personal {
		return nil, ErrPersonal
	}
	var people []string
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		n, err := store.CountSpaceGroups(ctx, q, h.Info.ID)
		if err != nil {
			return err
		}
		if n >= MaxSpaceGroups {
			return limitErr("A space has at most %d groups.", MaxSpaceGroups)
		}
		// The space first, then the group: the order every change here takes.
		if err := store.LockGroup(ctx, q, groupID); err != nil {
			return err
		}
		if err := m.checkRoles(ctx, q, h, userID, []string{role}, nil); err != nil {
			return err
		}
		if err := store.AddSpaceGroup(ctx, q, h.Info.ID, groupID, role, m.opt.Now()); err != nil {
			return err
		}
		if people, err = store.GroupUserIDs(ctx, q, groupID); err != nil {
			return err
		}
		return viaAdminOwnership(h, slices.Contains(people, userID), role)
	})
	if store.IsUnique(err) {
		return nil, ErrGroupMember
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, err
	}
	m.MembershipChanged(people...)
	return m.spaceGroup(ctx, h, userID, groupID)
}

// spaceGroup reads one group of the open space with what its role gives.
func (m *Manager) spaceGroup(ctx context.Context, h *Handle, userID, groupID string) (*store.SpaceGroup, error) {
	g, err := store.GetSpaceGroup(ctx, m.opt.Store.Q(), h.Info.ID, groupID, userID)
	if err != nil {
		return nil, err
	}
	sets, err := m.RoleSets(ctx, h.Info.TenantID)
	if err != nil {
		return nil, err
	}
	g.Perms = PermsOfRole(sets, g.Role)
	g.RoleName = RoleNameOf(sets, g.Role)
	return g, nil
}

// SetSpaceGroupRole changes a group's role in the open space. It returns the
// old role too, for the audit row.
func (m *Manager) SetSpaceGroupRole(ctx context.Context, h *Handle, userID, groupID, role string) (*store.SpaceGroup, string, error) {
	if err := m.needMembers(h); err != nil {
		return nil, "", err
	}
	if err := checkRole(role); err != nil {
		return nil, "", err
	}
	var people []string
	var old string
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		// Locked before its people are read: no one joins it until this commits.
		if err := store.LockGroup(ctx, q, groupID); err != nil {
			return err
		}
		var err error
		if old, err = store.SpaceGroupRole(ctx, q, h.Info.ID, groupID); err != nil {
			return err
		}
		if people, err = store.GroupUserIDs(ctx, q, groupID); err != nil {
			return err
		}
		m.at("group-people-read")
		if err := viaAdminOwnership(h, slices.Contains(people, userID), old, role); err != nil {
			return err
		}
		if old != role {
			if err := m.checkRoles(ctx, q, h, userID, []string{role}, []string{old}); err != nil {
				return err
			}
			return store.SetSpaceGroupRole(ctx, q, h.Info.ID, groupID, role)
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", ErrGroupNotMember
	}
	if err != nil {
		return nil, "", err
	}
	if old != role {
		m.MembershipChanged(people...)
	}
	g, err := m.spaceGroup(ctx, h, userID, groupID)
	return g, old, err
}

// RemoveSpaceGroup takes a group out of the open space. It returns the role it had.
func (m *Manager) RemoveSpaceGroup(ctx context.Context, h *Handle, userID, groupID string) (string, error) {
	if err := m.needMembers(h); err != nil {
		return "", err
	}
	var people []string
	var old string
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		// Locked before its people are read: no one joins it until this commits.
		if err := store.LockGroup(ctx, q, groupID); err != nil {
			return err
		}
		var err error
		if old, err = store.SpaceGroupRole(ctx, q, h.Info.ID, groupID); err != nil {
			return err
		}
		if people, err = store.GroupUserIDs(ctx, q, groupID); err != nil {
			return err
		}
		m.at("group-people-read")
		if err := viaAdminOwnership(h, false, old); err != nil {
			return err
		}
		if err := m.checkRoles(ctx, q, h, userID, nil, []string{old}); err != nil {
			return err
		}
		return store.RemoveSpaceGroup(ctx, q, h.Info.ID, groupID)
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", ErrGroupNotMember
	}
	if err != nil {
		return "", err
	}
	m.MembershipChanged(people...)
	return old, nil
}

// --- sync from sign-in ---------------------------------------------------------------

// SyncResult is what a sign-in's sync changed.
type SyncResult struct {
	Added, Removed []string // group ids
	// Joined and Left are the groups the person is now in and was not, and was in and is not (a value swapped
	// for another, or a second one added, changes neither).
	Joined, Left []string
	// Limited: some groups were not added because the person is in too many.
	Limited bool
}

// Changed reports whether anything was written.
func (r SyncResult) Changed() bool { return len(r.Added) > 0 || len(r.Removed) > 0 }

// SyncProviderGroups brings the memberships a provider has brought a person to
// want (group id and claim value pairs). It reads those memberships with one
// query, compares, and writes only when something differs; only then is the
// person's cached list dropped. Memberships of other providers and of local
// groups are never touched. version is the provider's groups version the
// sign-in read its mapping with: if the provider has changed or gone since,
// nothing is written (the next sign-in brings the person up to date).
func (m *Manager) SyncProviderGroups(ctx context.Context, userID, provider string, version int64, want []store.SyncedMembership) (SyncResult, error) {
	var res SyncResult
	if m.single != nil {
		return res, nil
	}
	cur, err := store.UserSyncedMemberships(ctx, m.opt.Store.Q(), userID, provider)
	if err != nil {
		return res, err
	}
	var rem, add []store.SyncedMembership
	for _, c := range cur {
		if !slices.Contains(want, c) {
			rem = append(rem, c)
		}
	}
	for _, w := range want {
		if !slices.Contains(cur, w) {
			add = append(add, w)
		}
	}
	if len(rem) == 0 && len(add) == 0 {
		return res, nil
	}
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		res = SyncResult{}
		held := map[string]bool{}
		// The provider first (a change of its mapping holds it while it drops
		// what the old mapping brought), then the groups.
		ok, err := store.LockProviderGroups(ctx, q, provider, version)
		if err != nil || !ok {
			return err
		}
		// Every group this touches, locked at once in id order (ApplySynced
		// locks again what it touches, which is already held).
		var touched []string
		for _, c := range append(slices.Clone(rem), add...) {
			touched = append(touched, c.GroupID)
		}
		if err := store.LockGroups(ctx, q, touched); err != nil {
			return err
		}
		// Then the person, so that an add by hand at the same time is counted
		// before or after this one (MaxUserGroups), never beside it.
		if err := store.LockPeople(ctx, q, []string{userID}); err != nil {
			return err
		}
		inBefore, err := store.UserGroupIDs(ctx, q, userID)
		if err != nil {
			return err
		}
		// A person who administers a group keeps that when a claim value is swapped for another in the
		// same sign-in: the rows go and come back, the person never left.
		was, err := store.AdminAmong(ctx, q, userID, touched)
		if err != nil {
			return err
		}
		if err := store.ApplySynced(ctx, q, userID, provider, rem, nil, m.opt.Now()); err != nil {
			return err
		}
		if len(add) > 0 {
			// What is left of the person's groups once these memberships are gone.
			ids, err := store.UserGroupIDs(ctx, q, userID)
			if err != nil {
				return err
			}
			for _, id := range ids {
				held[id] = true
			}
		}
		var okAdd []store.SyncedMembership
		for _, a := range add {
			if !held[a.GroupID] {
				if len(held) >= MaxUserGroups {
					res.Limited = true
					continue
				}
				held[a.GroupID] = true
			}
			okAdd = append(okAdd, a)
		}
		if err := store.ApplySynced(ctx, q, userID, provider, nil, okAdd, m.opt.Now()); err != nil {
			return err
		}
		for _, g := range was {
			if in, err := store.UserInGroup(ctx, q, userID, g); err != nil {
				return err
			} else if in {
				if _, err := store.SetGroupAdmin(ctx, q, g, userID, true); err != nil {
					return err
				}
			}
		}
		inAfter, err := store.UserGroupIDs(ctx, q, userID)
		if err != nil {
			return err
		}
		for _, g := range inAfter {
			if !slices.Contains(inBefore, g) {
				res.Joined = append(res.Joined, g)
			}
		}
		for _, g := range inBefore {
			if !slices.Contains(inAfter, g) {
				res.Left = append(res.Left, g)
			}
		}
		slices.Sort(res.Joined)
		slices.Sort(res.Left)
		res.Added, res.Removed = groupSet(okAdd), groupSet(rem)
		return nil
	})
	if err != nil {
		return SyncResult{}, err
	}
	if len(res.Added) > 0 || len(res.Removed) > 0 {
		m.MembershipChanged(userID)
	}
	return res, nil
}

// groupSet is the distinct group ids of memberships, sorted.
func groupSet(l []store.SyncedMembership) []string {
	var out []string
	for _, m := range l {
		if !slices.Contains(out, m.GroupID) {
			out = append(out, m.GroupID)
		}
	}
	slices.Sort(out)
	return out
}

// DropMapped removes what one claim value of a provider brought (except into
// keepGroup, "" for none) from everyone, at once. It runs in the transaction
// that writes the provider's row, which holds the row against syncs; the
// caller passes the people it returns to MembershipChanged once that commits.
func (m *Manager) DropMapped(ctx context.Context, q store.Q, provider, value, keepGroup string) ([]string, []store.DroppedPeople, error) {
	if m.single != nil {
		return nil, nil, nil
	}
	return store.RemoveMapped(ctx, q, provider, value, keepGroup)
}

// DropProvider removes every membership a provider brought, in the
// transaction that deletes the provider (see DropMapped).
func (m *Manager) DropProvider(ctx context.Context, q store.Q, provider string) ([]string, []store.DroppedPeople, error) {
	if m.single != nil {
		return nil, nil, nil
	}
	return store.RemoveProviderMemberships(ctx, q, provider)
}
