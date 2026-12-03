package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
)

// The acts on an organisation's custom roles and the checks of "nobody gives
// more than they hold" (docs/design/custom-roles.md, 2.4). Each runs in one
// transaction, after the tenant's lock, and asks the caller's subject: the
// caller's own keys come from the session cache, what the change reaches is
// read here, inside the transaction. None reads the settings.

// roleKeySet is the keys of a role as a set.
func roleKeySet(r *Role) authz.Set {
	set, _ := authz.SetOf(r.Keys)
	return set
}

// MemberKeys are the keys a person holds in a tenant when their membership is active: those of the membership's
// built-in role, those of the custom roles given to them or to their groups there, and, for an administrator of the
// whole server, every tenant key. It is read from the stored rows, whatever the tenant's capability says, so the
// rule of 2.4 holds the caller to what the person would hold again once it is on. ok is false when the person has no
// membership in the tenant.
func MemberKeys(ctx context.Context, q Q, tenant, user string) (authz.Set, bool, error) {
	m, err := GetMembership(ctx, q, tenant, user)
	if errors.Is(err, ErrNotFound) {
		return authz.Set{}, false, nil
	} else if err != nil {
		return authz.Set{}, false, err
	}
	keys, err := memberKeysOf(ctx, q, tenant, m)
	return keys, true, err
}

func memberKeysOf(ctx context.Context, q Q, tenant string, m Membership) (authz.Set, error) {
	keys := authz.AccountRoleKeys(m.Role)
	if u, err := GetUser(ctx, q, AllTenants(), m.UserID); err == nil {
		if u.IsSiteAdmin() {
			return authz.OfScope(authz.ScopeTenant), nil
		}
	} else if !errors.Is(err, ErrNotFound) {
		return keys, err
	}
	if !customRolesKnown(q) {
		return keys, nil
	}
	held, err := HeldRoles(ctx, q, m.UserID)
	if err != nil {
		return keys, err
	}
	tenantKeys := authz.OfScope(authz.ScopeTenant).Intersect(authz.GrantableKeys())
	for _, h := range held {
		if h.Scope == RoleScopeSpace || h.TenantID != tenant {
			continue
		}
		set, _ := authz.SetOf(h.Keys)
		keys = keys.Union(set.Intersect(tenantKeys))
	}
	return keys, nil
}

// customRolesKnown says whether any custom role may exist, as the store of q says (true for a q that is not a
// store's, which does not happen).
func customRolesKnown(q Q) bool {
	b, ok := q.(bound)
	return !ok || b.s.CustomRoles()
}

// CoverMember refuses (ErrOutranked) a caller who does not hold every key the person holds in the tenant: the
// person is of a higher standing than the caller there, and the caller may not change their membership, end their
// sessions, remove their sign-in methods or revoke their tokens. A person with no membership in the tenant holds
// nothing there. Without custom roles nobody holds more than the built-in roles give, which the callers that reach
// here cover, so nothing is read.
func CoverMember(ctx context.Context, q Q, by authz.Subject, tenant, user string) error {
	if !customRolesKnown(q) {
		return nil
	}
	keys, _, err := MemberKeys(ctx, q, tenant, user)
	if err != nil {
		return err
	}
	if !by.Covers(tenant, keys) {
		return ErrOutranked
	}
	return nil
}

// CoverAccount is CoverMember for an act on a person's account, which is in every organisation they are in: the
// caller must cover what they hold in each.
func CoverAccount(ctx context.Context, q Q, by authz.Subject, user string) error {
	if !customRolesKnown(q) {
		return nil
	}
	ms, err := ListMemberships(ctx, q, user)
	if err != nil {
		return err
	}
	for _, m := range ms {
		keys, err := memberKeysOf(ctx, q, m.TenantID, m)
		if err != nil {
			return err
		}
		if !by.Covers(m.TenantID, keys) {
			return ErrOutranked
		}
	}
	return nil
}

// GroupRoleKeys are the keys of the custom roles the groups hold (outside spaces): what each person put in one of
// them would hold. Empty without custom roles.
func GroupRoleKeys(ctx context.Context, q Q, groupIDs ...string) (authz.Set, error) {
	var out authz.Set
	if len(groupIDs) == 0 || !customRolesKnown(q) {
		return out, nil
	}
	tenantKeys := authz.OfScope(authz.ScopeTenant).Intersect(authz.GrantableKeys())
	for _, id := range groupIDs {
		keys, err := strCol(ctx, q, `SELECT r.keys FROM role_grants g JOIN roles r ON r.id = g.role_id
			WHERE g.subject_kind = 'group' AND g.subject_id = ? AND r.scope <> 'space'`, id)
		if err != nil {
			return out, err
		}
		for _, k := range keys {
			set, err := keysOfJSON(k)
			if err != nil {
				return out, err
			}
			out = out.Union(set.Intersect(tenantKeys))
		}
	}
	return out, nil
}

// CoverGroup refuses (ErrOutranked) a caller who does not hold every key of the custom roles the group holds: they
// would give those keys to someone put in it, or take them from someone taken out.
func CoverGroup(ctx context.Context, q Q, by authz.Subject, tenant, group string) error {
	keys, err := GroupRoleKeys(ctx, q, group)
	if err != nil {
		return err
	}
	if !by.Covers(tenant, keys) {
		return ErrOutranked
	}
	return nil
}

// ErrRoleInUse: a space role is held by members or groups of spaces and no role to put in its place was named.
var ErrRoleInUse = errors.New("store: role in use")

// RoleInUseError says how a space role is held (it wraps ErrRoleInUse).
type RoleInUseError struct{ Use SpaceRoleUse }

func (e *RoleInUseError) Error() string { return ErrRoleInUse.Error() }
func (e *RoleInUseError) Unwrap() error { return ErrRoleInUse }

// CreateRole makes a tenant's custom role: a role of the organisation's own level, with keys the caller holds, or
// a role of its spaces (a subset of the space's four keys that includes space.read, which nobody holds in the
// organisation: the roles are given in a space, by those who manage its members). The tenant is locked and the
// name and the limit are checked in the same transaction. The personal home has no roles.
func (s *Store) CreateRole(ctx context.Context, by authz.Subject, r Role) error {
	if r.Scope != RoleScopeTenant && r.Scope != RoleScopeSpace || r.TenantID == "" || r.TenantID == DefaultTenantID {
		return ErrInvalidRole
	}
	// The keys are checked as a role's before they are asked of the caller: a key that does not exist, or that no
	// role may hold, is not "more than they hold".
	if _, err := roleKeys(r.Scope, r.TenantID, r.Keys); err != nil {
		return err
	}
	return s.Tx(ctx, func(q Q) error {
		if r.Scope == RoleScopeTenant {
			set, _ := authz.SetOf(r.Keys)
			if !by.Covers(r.TenantID, set) {
				return ErrOutranked
			}
		}
		return s.InsertRole(ctx, q, r)
	})
}

// RoleChange is what a change of a role did: the role before and after, and the people whose keys it moved.
type RoleChange struct {
	Before, After *Role
	Reach         []string
}

// ChangeRole changes the name, description and keys of a tenant's role (nil leaves one as it is). The keys being
// added must be held by the caller. A space role that members or groups of spaces hold is not given space.manage
// (*RoleInUseError with the counts). Reach is who the role gives keys to when the keys changed.
func (s *Store) ChangeRole(ctx context.Context, by authz.Subject, tenant, id string, name, description *string, keys []string, setKeys bool, now time.Time) (RoleChange, error) {
	var out RoleChange
	err := s.Tx(ctx, func(q Q) error {
		out = RoleChange{}
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		// Read under the tenant's row, which every writer of a role's keys (this, RemoveRole) takes first: the
		// keys cannot change between this read and the role's own lock below.
		before, err := GetRole(ctx, q, id)
		if err != nil {
			return err
		}
		if before.TenantID != tenant || before.Scope != RoleScopeTenant && before.Scope != RoleScopeSpace {
			return ErrNotFound
		}
		n, d, k := before.Name, before.Description, before.Keys
		if name != nil {
			n = *name
		}
		if description != nil {
			d = *description
		}
		if setKeys {
			k = keys
		}
		if _, err := roleKeys(before.Scope, tenant, k); err != nil {
			return err
		}
		if before.Scope == RoleScopeTenant {
			want, _ := authz.SetOf(k)
			had := roleKeySet(before)
			if added := (authz.Set{want[0] &^ had[0], want[1] &^ had[1]}); !by.Covers(tenant, added) {
				return ErrOutranked
			}
		}
		if before.Scope == RoleScopeSpace && setKeys && !slices.Contains(before.Keys, authz.SpaceManage.Name()) && slices.Contains(k, authz.SpaceManage.Name()) {
			// Whoever may not give this role in a space (the takeover rule) must not be able to give it by a
			// side door: a role that is held is not given the management of a space. The role's row is locked
			// first, so a member being given it at the same moment (SpaceRolePerms) waits and is checked against
			// the keys it has then.
			if err := lockRow(ctx, q, "roles", id); err != nil {
				return err
			}
			use, err := SpaceRoleUseOf(ctx, q, id)
			if err != nil {
				return err
			}
			if use.Held() {
				return &RoleInUseError{Use: use}
			}
		}
		if err := UpdateRole(ctx, q, id, n, d, k, now); err != nil {
			return err
		}
		after, err := GetRole(ctx, q, id)
		if err != nil {
			return err
		}
		out.Before, out.After = before, after
		// A renamed space role reaches the same people as a changed one: the lists that name it are made again.
		if setKeys || before.Scope == RoleScopeSpace && n != before.Name {
			if before.Scope == RoleScopeSpace {
				// Held through the members of spaces: the people their lists are dropped for.
				out.Reach, err = SpaceRoleReach(ctx, q, id)
			} else {
				out.Reach, err = RoleReach(ctx, q, id)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// RoleRemoval is what deleting a role ended: the role, how many people and groups held it, and the people it reached.
// For a space role People and Groups are the members and groups of spaces that held it, and Spaces in how many
// spaces; Replaced says they were rewritten to the role named.
type RoleRemoval struct {
	Role           *Role
	People, Groups int
	Spaces         int
	Reach          []string
}

// RemoveRole deletes a tenant's role and, with it, its grants. The caller must hold every key it gave: taking keys
// from people is not for someone who does not hold them. A space role that members or groups of spaces hold is
// deleted only with replaceWith, the built-in role (viewer or editor) they are given in its place, in the same
// transaction; without it the deletion is a *RoleInUseError with the counts. The role's row is locked before
// anything is read, so a member being given it at that moment (SpaceRolePerms) waits and finds it gone.
func (s *Store) RemoveRole(ctx context.Context, by authz.Subject, tenant, id, replaceWith string) (RoleRemoval, error) {
	var out RoleRemoval
	err := s.Tx(ctx, func(q Q) error {
		out = RoleRemoval{}
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		if err := lockRow(ctx, q, "roles", id); err != nil {
			return err
		}
		r, err := GetRole(ctx, q, id)
		if err != nil {
			return err
		}
		if r.TenantID != tenant || r.Scope != RoleScopeTenant && r.Scope != RoleScopeSpace {
			return ErrNotFound
		}
		if r.Scope == RoleScopeSpace {
			use, err := SpaceRoleUseOf(ctx, q, id)
			if err != nil {
				return err
			}
			out.Role, out.People, out.Groups, out.Spaces = r, use.Members, use.Groups, use.Spaces
			if use.Held() {
				if replaceWith == "" {
					return &RoleInUseError{Use: use}
				}
				if replaceWith != perm.Viewer && replaceWith != perm.Editor {
					return fmt.Errorf("%w: replaceWith is viewer or editor", ErrInvalidRole)
				}
				if out.Reach, err = SpaceRoleReach(ctx, q, id); err != nil {
					return err
				}
				if err := ReplaceSpaceRole(ctx, q, id, replaceWith); err != nil {
					return err
				}
			}
			return DeleteRole(ctx, q, id)
		}
		if !by.Covers(tenant, roleKeySet(r)) {
			return ErrOutranked
		}
		people, groups, err := RoleHolderCounts(ctx, q, tenant)
		if err != nil {
			return err
		}
		out.Role, out.People, out.Groups = r, people[id], groups[id]
		if out.Reach, err = RoleReach(ctx, q, id); err != nil {
			return err
		}
		return DeleteRole(ctx, q, id)
	})
	return out, err
}

// RoleGiven is what giving or taking a role did: the role, whether anything changed (a role given to one who holds it
// is not), and the people whose keys moved (the person, or the members of the group).
type RoleGiven struct {
	Role    *Role
	Changed bool
	Reach   []string
}

// holderOfTenant checks that the subject of a grant is of the tenant: a member of it (active or suspended), or one
// of its groups. It locks the group, so that adding people to it and giving it a role are in order.
func holderOfTenant(ctx context.Context, q Q, tenant, kind, subject string) error {
	switch kind {
	case GrantToUser:
		if _, err := GetMembership(ctx, q, tenant, subject); err != nil {
			if errors.Is(err, ErrNotFound) {
				return ErrNotMember
			}
			return err
		}
		return nil
	case GrantToGroup:
		var t string
		if err := q.QueryRow(ctx, `SELECT tenant_id FROM groups WHERE id = ?`, subject).Scan(&t); errors.Is(err, sql.ErrNoRows) || err == nil && t != tenant {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		return LockGroup(ctx, q, subject)
	}
	return ErrInvalidRole
}

func (s *Store) roleOfTenant(ctx context.Context, q Q, by authz.Subject, tenant, id string) (*Role, error) {
	r, err := GetRole(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if r.TenantID != tenant || r.Scope != RoleScopeTenant && r.Scope != RoleScopeSpace {
		return nil, ErrNotFound
	}
	if r.Scope == RoleScopeSpace {
		return nil, fmt.Errorf("%w: a space role is held through the members of a space", ErrInvalidRole)
	}
	if !by.Covers(tenant, roleKeySet(r)) {
		return nil, ErrOutranked
	}
	return r, nil
}

// GiveRole gives a tenant's role to one of its members or groups (kind is GrantToUser or GrantToGroup). The caller
// must hold every key of the role. A person holds at most MaxDirectRoles directly (ErrRoleLimit); a person who is
// not a member is ErrNotMember. Giving a role already held changes nothing.
func (s *Store) GiveRole(ctx context.Context, by authz.Subject, tenant, roleID, kind, subject string, now time.Time) (RoleGiven, error) {
	var out RoleGiven
	err := s.Tx(ctx, func(q Q) error {
		out = RoleGiven{}
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		r, err := s.roleOfTenant(ctx, q, by, tenant, roleID)
		if err != nil {
			return err
		}
		out.Role = r
		if err := holderOfTenant(ctx, q, tenant, kind, subject); err != nil {
			return err
		}
		var one int
		switch err := q.QueryRow(ctx, `SELECT 1 FROM role_grants WHERE role_id = ? AND subject_kind = ? AND subject_id = ? AND tenant_id = ''`, roleID, kind, subject).Scan(&one); {
		case err == nil:
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := InsertRoleGrant(ctx, q, RoleGrant{RoleID: roleID, SubjectKind: kind, SubjectID: subject, Created: now}); err != nil {
			return err
		}
		out.Changed = true
		out.Reach, err = holderReach(ctx, q, kind, subject)
		return err
	})
	if err == nil && out.Changed {
		s.customRoles.Store(true)
	}
	return out, err
}

// TakeRole takes a role back from a member or a group. The caller must hold every key of the role. A role that was not
// held is ErrNotFound.
func (s *Store) TakeRole(ctx context.Context, by authz.Subject, tenant, roleID, kind, subject string) (RoleGiven, error) {
	var out RoleGiven
	err := s.Tx(ctx, func(q Q) error {
		out = RoleGiven{}
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		r, err := s.roleOfTenant(ctx, q, by, tenant, roleID)
		if err != nil {
			return err
		}
		out.Role = r
		if kind == GrantToGroup {
			if err := LockGroup(ctx, q, subject); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		if err := DeleteRoleGrant(ctx, q, RoleGrant{RoleID: roleID, SubjectKind: kind, SubjectID: subject}); err != nil {
			return err
		}
		out.Changed = true
		out.Reach, err = holderReach(ctx, q, kind, subject)
		return err
	})
	return out, err
}

func holderReach(ctx context.Context, q Q, kind, subject string) ([]string, error) {
	if kind == GrantToUser {
		return []string{subject}, nil
	}
	return GroupUserIDs(ctx, q, subject)
}

// keysOfJSON reads a stored list of key names as a set (a name that is no key holds nothing).
func keysOfJSON(raw string) (authz.Set, error) {
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return authz.Set{}, err
	}
	set, _ := authz.SetOf(names)
	return set, nil
}
