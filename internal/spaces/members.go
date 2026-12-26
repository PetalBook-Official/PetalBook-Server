package spaces

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// Members are who belong to a space and in what role. Every change checks the
// caller's permission itself (the route asks for it too) and, once it is
// committed, drops the membership cache of exactly the people it touched, so the
// next request of a removed member is refused rather than served from memory.

func (m *Manager) needMembers(h *Handle) error {
	if m.single != nil {
		return ErrNotFound
	}
	if !h.Info.Perms.Has(perm.Members) {
		return ErrForbidden
	}
	return nil
}

// checkRole is the shape of a role the request names: a built-in role's name or the id of a space role (whether
// the organisation has it is asked in the change's transaction, checkRoles).
func checkRole(role string) error {
	if !perm.ValidRole(role) && !page.ValidID(role) {
		return fmt.Errorf("%w: a role is one of %s, or the id of a role of the organization's spaces", ErrInvalid, strings.Join(perm.RoleNames(), ", "))
	}
	return nil
}

// checkRoles is asked in the transaction of a change of who holds which role in the space, after the space is
// locked: given are the roles the change gives (each must be a built-in role or a space role of the space's
// organisation: ErrInvalid), and taken the ones it takes away or replaces. Whoever acts as a member of the
// space must hold, in the space, every permission of all of them (store.ErrOutranked: a moderator does not make,
// change or end an owner); an administrator who acts through tenant.spaces.manage is not bound by it. With no
// custom role anywhere the caller holds every permission of every role that exists (only an owner manages
// members), so nothing is read.
func (m *Manager) checkRoles(ctx context.Context, q store.Q, h *Handle, actorID string, given, taken []string) error {
	// (Whether a role made by another process exists is looked at again where the session cache loads a person;
	// not here: this runs inside a transaction, and the look is a read of its own.)
	st := m.opt.Store
	if !st.CustomRoles() {
		for _, r := range given {
			if !perm.ValidRole(r) {
				return fmt.Errorf("%w: no such role", ErrInvalid)
			}
		}
		return nil
	}
	manages := false
	for _, r := range given {
		ps, err := store.SpaceRolePerms(ctx, q, h.Info.ID, r)
		if errors.Is(err, store.ErrInvalidRole) {
			return fmt.Errorf("%w: no such role in this space", ErrInvalid)
		} else if err != nil {
			return err
		}
		manages = manages || ps.Has(perm.Manage)
	}
	if h.Info.ViaAdmin {
		// Not bound by what they hold in the space (they hold nothing in it), but never making, changing or
		// ending someone who manages the space itself: a role that holds space.manage is a takeover's to give or
		// take, as the owner role is (viaAdminOwnership names that one). A helper given every permission would
		// make them the owner, with no takeover written down and no owner told. A role taken that no longer
		// exists holds nothing.
		for _, r := range taken {
			ps, err := store.SpaceRolePerms(ctx, q, h.Info.ID, r)
			if err != nil && !errors.Is(err, store.ErrInvalidRole) {
				return err
			}
			manages = manages || ps.Has(perm.Manage)
		}
		if manages {
			return ErrTakeover
		}
		return nil
	}
	return store.CoverSpaceRoles(ctx, q, h.Info.ID, actorID, append(slices.Clone(given), taken...)...)
}

// Members lists the direct members of the open space, owners first.
func (m *Manager) Members(ctx context.Context, h *Handle) ([]store.Member, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	return store.ListMembers(ctx, m.opt.Store.Q(), h.Info.ID)
}

// RoleChoice is a role that may be chosen for a member or a group of a space.
type RoleChoice struct {
	// ID is what is sent as the role: a built-in role's name or the id of a space role.
	ID, Name, Description string
	BuiltIn               bool
	Perms                 perm.Set
	// Assignable: the caller may give it here (they hold every permission it gives; an administrator who is not a
	// member never gives the owner role or a role that manages the space).
	Assignable bool
}

// SpaceRoles lists what may be chosen in the open space: the three built-in roles, then the space roles of its
// organisation (none for a personal space, and none while the organisation does not have the feature custom
// roles, which then give nothing).
func (m *Manager) SpaceRoles(ctx context.Context, h *Handle) ([]RoleChoice, error) {
	if err := m.needMembers(h); err != nil {
		return nil, err
	}
	var out []RoleChoice
	assignable := func(ps perm.Set, owner bool) bool {
		if h.Info.ViaAdmin {
			return !owner && !ps.Has(perm.Manage)
		}
		return ps&^h.Info.Perms == 0
	}
	for _, n := range perm.RoleNames() {
		ps, _ := perm.ForRole(n)
		out = append(out, RoleChoice{ID: n, Name: n, BuiltIn: true, Perms: ps, Assignable: assignable(ps, n == perm.Owner)})
	}
	st := m.opt.Store
	if h.Info.Personal || !st.CustomRoles() || !st.RolesOn(ctx, h.Info.TenantID) {
		return out, nil
	}
	rs, err := store.ListSpaceRoles(ctx, st.Q(), h.Info.TenantID)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		out = append(out, RoleChoice{ID: r.ID, Name: r.Name, Description: r.Description, Perms: r.Perms, Assignable: assignable(r.Perms, false)})
	}
	return out, nil
}

// viaAdminOwnership refuses, to an administrator who is not a member, a
// change that is taking the space over: one that makes or unmakes an owner, or
// that is about themselves.
func viaAdminOwnership(h *Handle, self bool, roles ...string) error {
	if !h.Info.ViaAdmin {
		return nil
	}
	if self || slices.Contains(roles, perm.Owner) {
		return ErrTakeover
	}
	return nil
}

// AddMember makes the enabled user with this username a member in role.
// actorID is who asks. In the personal home a member who adds somebody else
// invites them instead (AddOrInvite).
func (m *Manager) AddMember(ctx context.Context, h *Handle, actorID, username, role string) (*store.Member, error) {
	if err := m.needMembers(h); err != nil {
		return nil, err
	}
	if err := checkRole(role); err != nil {
		return nil, err
	}
	if h.Info.Personal {
		return nil, ErrPersonal
	}
	u, err := store.GetUserByUsername(ctx, m.opt.Store.Q(), asciiLower(strings.TrimPrefix(strings.TrimSpace(username), "@")))
	if errors.Is(err, store.ErrNotFound) || (err == nil && u.Disabled) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := viaAdminOwnership(h, u.ID == actorID, role); err != nil {
		return nil, err
	}
	now := m.opt.Now()
	// Under the space lock like every other change of its members, so it
	// cannot interleave with an ownership transfer or a removal.
	var before, after store.Touched
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		if err := m.checkRoles(ctx, q, h, actorID, []string{role}, nil); err != nil {
			return err
		}
		if before, err = store.SpaceCountedFor(ctx, q, h.Info.ID); err != nil {
			return err
		}
		if err := store.AddMember(ctx, q, h.Info.ID, u.ID, role, now); err != nil {
			return err
		}
		after, err = store.SpaceCountedFor(ctx, q, h.Info.ID)
		return err
	})
	if err != nil {
		if store.IsUnique(err) {
			return nil, ErrAlreadyMember
		}
		if errors.Is(err, store.ErrNotFound) {
			// The statement joins the space and the user on one tenant: a person
			// of another tenant is, as ever, a username nobody has.
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	m.MembershipChanged(u.ID)
	m.usageMoved(ctx, before, after)
	mem := &store.Member{UserID: u.ID, Username: u.Username, Name: u.Name, Role: role, Created: now}
	m.fillRole(ctx, h.Info.TenantID, mem)
	return mem, nil
}

// SetMemberRole changes a member's role. The last owner cannot be demoted.
// actorID is who asks.
func (m *Manager) SetMemberRole(ctx context.Context, h *Handle, actorID, userID, role string) (*store.Member, error) {
	if err := m.needMembers(h); err != nil {
		return nil, err
	}
	if err := checkRole(role); err != nil {
		return nil, err
	}
	var out *store.Member
	var was string
	var before, after store.Touched
	err := m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		var err error
		if before, err = store.SpaceCountedFor(ctx, q, h.Info.ID); err != nil {
			return err
		}
		cur, err := store.MemberRole(ctx, q, h.Info.ID, userID)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotMember
		}
		if err != nil {
			return err
		}
		if err := viaAdminOwnership(h, userID == actorID, cur, role); err != nil {
			return err
		}
		was = cur
		if cur != role {
			if err := m.checkRoles(ctx, q, h, actorID, []string{role}, []string{cur}); err != nil {
				return err
			}
			if err := m.keepOneOwner(ctx, q, h.Info.ID, userID, cur); err != nil {
				return err
			}
			if err := store.SetMemberRole(ctx, q, h.Info.ID, userID, role); err != nil {
				return err
			}
		}
		if after, err = store.SpaceCountedFor(ctx, q, h.Info.ID); err != nil {
			return err
		}
		out, err = store.GetMember(ctx, q, h.Info.ID, userID)
		return err
	})
	if err != nil {
		return nil, err
	}
	m.MembershipChanged(userID)
	m.usageMoved(ctx, before, after)
	out.Was = was
	m.fillRole(ctx, h.Info.TenantID, out)
	return out, nil
}

// fillRole sets what a member's stored role gives in a space of the organisation, and its name when it is a space
// role (see PermsOfRole); a failure to read the organisation's roles gives none.
func (m *Manager) fillRole(ctx context.Context, tenant string, mem *store.Member) {
	if ps, ok := perm.ForRole(mem.Role); ok {
		mem.Perms = ps
		return
	}
	sets, err := m.RoleSets(ctx, tenant)
	if err != nil {
		return
	}
	mem.Perms, mem.RoleName = sets[mem.Role].Perms, sets[mem.Role].Name
}

// RemoveMember removes a member, or lets a member leave (userID is the caller's
// own): leaving needs no more than being a member, and does not open the space
// (h may come from OpenMembership), so it works in a disabled one too. The last
// owner who can sign in cannot go.
func (m *Manager) RemoveMember(ctx context.Context, actor store.User, h *Handle, userID string) error {
	_, _, err := m.RemoveMemberRole(ctx, actor, h, userID)
	return err
}

// RemoveMemberRole is RemoveMember, returning the role the member had. For somebody
// who is invited and no member it withdraws the invitation (invited).
func (m *Manager) RemoveMemberRole(ctx context.Context, actor store.User, h *Handle, userID string) (had string, invited bool, err error) {
	if m.single != nil {
		return "", false, ErrNotFound
	}
	if userID != actor.ID || h.Info.ViaAdmin {
		if err := m.needMembers(h); err != nil {
			return "", false, err
		}
	}
	var before, after store.Touched
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
			return err
		}
		var err error
		if before, err = store.SpaceCountedFor(ctx, q, h.Info.ID); err != nil {
			return err
		}
		cur, err := store.MemberRole(ctx, q, h.Info.ID, userID)
		if errors.Is(err, store.ErrNotFound) {
			if userID == actor.ID {
				// Reached only through groups: there is no membership of one's own to leave.
				gs, gerr := store.UserSpaceGroups(ctx, q, h.Info.ID, userID)
				if gerr != nil {
					return gerr
				}
				if len(gs) > 0 {
					names := make([]string, len(gs))
					for i, g := range gs {
						names[i] = g.Name
					}
					slices.Sort(names)
					return &ViaGroupError{Groups: names}
				}
				return ErrNotMember
			}
			// Withdrawn by whoever could take such a member out.
			if had, err = store.SpaceInviteRole(ctx, q, h.Info.ID, userID); err != nil {
				return err
			}
			if invited = had != ""; !invited {
				return ErrNotMember
			}
			if err := viaAdminOwnership(h, false, had); err != nil {
				return err
			}
			if err := m.checkRoles(ctx, q, h, actor.ID, nil, []string{had}); err != nil {
				return err
			}
			_, err = store.DropSpaceInvite(ctx, q, h.Info.ID, userID)
			return err
		}
		if err != nil {
			return err
		}
		if err := viaAdminOwnership(h, false, cur); err != nil {
			return err
		}
		// Leaving needs no more than being a member; taking someone else's role away is for who holds it.
		if userID != actor.ID {
			if err := m.checkRoles(ctx, q, h, actor.ID, nil, []string{cur}); err != nil {
				return err
			}
		}
		if err := m.keepOneOwner(ctx, q, h.Info.ID, userID, cur); err != nil {
			return err
		}
		had = cur
		if err := store.RemoveMember(ctx, q, h.Info.ID, userID); err != nil {
			return err
		}
		after, err = store.SpaceCountedFor(ctx, q, h.Info.ID)
		return err
	})
	if err != nil || invited {
		return had, invited && err == nil, err
	}
	m.MembershipChanged(userID)
	m.usageMoved(ctx, before, after)
	return had, false, nil
}

// keepOneOwner refuses to take the owner role away (as demotion or removal)
// from userID, whose role is role, when no other owner who can sign in would
// be left: a disabled user cannot be the one remaining owner. Call it inside a
// transaction that holds LockSpace.
func (m *Manager) keepOneOwner(ctx context.Context, q store.Q, spaceID, userID, role string) error {
	if role != perm.Owner {
		return nil
	}
	n, err := store.CountOtherEnabledOwners(ctx, q, spaceID, userID)
	if err != nil {
		return err
	}
	if n < 1 {
		return ErrLastOwner
	}
	return nil
}

// asciiLower folds only A-Z, as usernames are stored.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}
