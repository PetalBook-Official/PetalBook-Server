package spaces

import (
	"context"
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Space roles in the access cache (docs/design/custom-roles.md, 3.2 to 3.4): what a stored role gives, how the
// person's role is named, and when the cached lists are read again.

const roleTenant = "T000000009"

type rfix struct {
	*gfix
	now time.Time
}

// newRfix is a manager with an organisation, its owner "boss" and a member "ann", and a space of the organisation.
func newRfix(t *testing.T, st *store.Store) *rfix {
	t.Helper()
	f := &rfix{gfix: newGfix(t, st), now: time.Now()}
	if err := st.CreateTenant(ctx, store.Tenant{ID: roleTenant, Slug: "acme", Name: "Acme", Created: f.now, Updated: f.now}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"boss", "ann", "bob"} {
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: id, Username: id, Name: id, Role: "member", Created: f.now}, roleTenant); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertSpace(ctx, st.Q(), roleTenant, "S1", "Alpha", "", "", store.AttachmentsGit, f.now); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMember(ctx, st.Q(), "S1", "boss", perm.Owner, f.now); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *rfix) role(id string, keys ...string) {
	f.t.Helper()
	if err := f.st.InsertRole(ctx, f.st.Q(), store.Role{ID: id, TenantID: roleTenant, Scope: store.RoleScopeSpace, Name: "role " + id, Keys: keys, Created: f.now, Updated: f.now}); err != nil {
		f.t.Fatal(err)
	}
}

var moderator = []string{"space.read", "space.write", "space.members.manage"}

func (f *rfix) boss() *Handle {
	f.t.Helper()
	return f.handle(store.User{ID: "boss"}, "S1")
}

// A person's role is named by the built-in role with exactly their permissions, else by the custom role that holds
// exactly them, else it is empty; and the owner is the owner role only.
func TestTheEffectiveRoleIsNamedByWhatTheyHoldExactly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRfix(t, st)
		f.role("RMD0000000", moderator...)
		f.role("RAA0000000", "space.read", "space.write", "space.members.manage", "space.manage")
		f.role("RED0000000", "space.read", "space.write")
		h := f.boss()
		// A role with a built-in role's set is named by the built-in role; one that has no such set, by itself.
		for _, c := range []struct {
			role, name string
			perms      perm.Set
		}{
			{"RMD0000000", "RMD0000000", perm.Of(perm.Read, perm.Write, perm.Members)},
			{"RED0000000", perm.Editor, perm.Of(perm.Read, perm.Write)},
			{"RAA0000000", "RAA0000000", perm.All}, // every permission, and still not the owner role
		} {
			if err := store.SetMemberRole(ctx, st.Q(), "S1", "boss", perm.Owner); err != nil {
				t.Fatal(err)
			}
			if _, err := f.m.AddMember(ctx, h, "boss", "ann", perm.Viewer); err != nil && !errors.Is(err, ErrAlreadyMember) {
				t.Fatal(err)
			}
			if _, err := f.m.SetMemberRole(ctx, h, "boss", "ann", c.role); err != nil {
				t.Fatal(err)
			}
			in, ok := f.info("ann", "S1")
			if !ok || in.Role != c.name || in.DirectRole != c.name || in.Perms != c.perms {
				t.Fatalf("%s: %+v", c.role, in)
			}
		}
		// The owner role itself is named so, alone or with another that holds the same.
		if _, err := f.m.SetMemberRole(ctx, h, "boss", "ann", perm.Owner); err != nil {
			t.Fatal(err)
		}
		if in, _ := f.info("ann", "S1"); in.Role != perm.Owner || in.DirectRole != perm.Owner {
			t.Fatalf("%+v", in)
		}
		// A custom role of all four through a group, with nothing else: not an owner.
		cg, err := f.m.CreateGroup(ctx, roleTenant, "Crew", "", "local")
		if err != nil {
			t.Fatal(err)
		}
		g := cg.ID
		f.in(g, "bob")
		if _, err := f.m.AddSpaceGroup(ctx, h, "boss", g, "RAA0000000"); err != nil {
			t.Fatal(err)
		}
		if in, _ := f.info("bob", "S1"); in.Role != "RAA0000000" || in.DirectRole != "" || !in.ViaGroups || in.Perms != perm.All {
			t.Fatalf("%+v", in)
		}
		// Two roles whose union no role holds exactly: no name, and the permissions are still there.
		f.role("RMG0000000", "space.read", "space.manage")
		if _, _, err := f.m.SetSpaceGroupRole(ctx, h, "boss", g, "RMG0000000"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.AddMember(ctx, h, "boss", "bob", "RED0000000"); err != nil {
			t.Fatal(err)
		}
		if in, _ := f.info("bob", "S1"); in.Role != "" || in.Perms != perm.Of(perm.Read, perm.Write, perm.Manage) {
			t.Fatalf("%+v", in)
		}
	})
}

// A custom role with every permission does not keep the space owned and is not the Git author: the last owner rule
// counts the owner role only.
func TestACustomRoleIsNoOwnerOfTheSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRfix(t, st)
		f.role("RAA0000000", "space.read", "space.write", "space.members.manage", "space.manage")
		h := f.boss()
		if _, err := f.m.AddMember(ctx, h, "boss", "ann", "RAA0000000"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.SetMemberRole(ctx, h, "boss", "boss", perm.Viewer); !errors.Is(err, ErrLastOwner) {
			t.Fatalf("the last owner demoted: %v", err)
		}
		if err := f.m.RemoveMember(ctx, store.User{ID: "boss"}, h, "boss"); !errors.Is(err, ErrLastOwner) {
			t.Fatalf("the last owner leaving: %v", err)
		}
		if u, _, err := store.SpaceOwner(ctx, st.Q(), "S1"); err != nil || u == nil || u.ID != "boss" {
			t.Fatalf("the Git author: %+v %v", u, err)
		}
	})
}

// A role of another organisation, an unknown id and a role in a personal space are refused where they are given,
// inside the transaction.
func TestOnlyRolesOfTheSpacesOrganisationAreGiven(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRfix(t, st)
		const other = "T000000008"
		if err := st.CreateTenant(ctx, store.Tenant{ID: other, Slug: "globex", Name: "Globex", Created: f.now, Updated: f.now}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "RTH0000000", TenantID: other, Scope: store.RoleScopeSpace, Name: "x", Keys: []string{"space.read"}, Created: f.now, Updated: f.now}); err != nil {
			t.Fatal(err)
		}
		h := f.boss()
		for _, role := range []string{"RTH0000000", "0000000ZZZ"} {
			if _, err := f.m.AddMember(ctx, h, "boss", "ann", role); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s: %v", role, err)
			}
		}
		if _, err := f.m.AddMember(ctx, h, "boss", "ann", "viewer"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.SetMemberRole(ctx, h, "boss", "ann", "RTH0000000"); !errors.Is(err, ErrInvalid) {
			t.Errorf("a change to another organisation's role: %v", err)
		}
		if r, _ := store.MemberRole(ctx, st.Q(), "S1", "ann"); r != perm.Viewer {
			t.Errorf("the role changed: %q", r)
		}
	})
}

// Changing a role drops the cached lists of the people it reaches, and the change of the feature of an
// organisation drops the lists that hold one of its roles: nobody else's.
func TestCachedListsFollowARoleAndItsFeature(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRfix(t, st)
		f.role("RMD0000000", moderator...)
		h := f.boss()
		// With no custom role in any cached list, a setting changes nothing.
		f.info("boss", "S1")
		f.m.RolesGateChanged(roleTenant)
		f.m.RolesGateChanged("")
		if !cachedUser(f.m, "boss") {
			t.Fatal("nothing custom was cached and the list was dropped")
		}
		if _, err := f.m.AddMember(ctx, h, "boss", "ann", "RMD0000000"); err != nil {
			t.Fatal(err)
		}
		f.info("ann", "S1")
		if !cachedUser(f.m, "ann") {
			t.Fatal("the list is not cached")
		}
		// The feature goes off for the organisation: the cached lists that held its role are read again and the
		// role gives nothing; an unrelated tenant's change leaves them.
		on := true
		st.SetRoleGate(func(_ context.Context, tenant string) bool { return on || tenant != roleTenant })
		f.m.RolesGateChanged("T0000000XX")
		if !cachedUser(f.m, "ann") {
			t.Fatal("another tenant's setting dropped the list")
		}
		on = false
		f.m.RolesGateChanged(roleTenant)
		if cachedUser(f.m, "ann") {
			t.Fatal("the list was not dropped")
		}
		if in, ok := f.info("ann", "S1"); !ok || in.Perms != 0 {
			t.Fatalf("while off: %+v %v", in, ok)
		}
		on = true
		f.m.RolesGateChanged(roleTenant)
		if in, _ := f.info("ann", "S1"); in.Perms != perm.Of(perm.Read, perm.Write, perm.Members) {
			t.Fatalf("on again: %+v", in)
		}
	})
}

// An administrator who manages a space without being its member (tenant.spaces.manage) never makes, changes or
// ends someone who manages the space itself: a custom role that holds space.manage is, like the owner role, a
// takeover's to give (tenant.spaces.takeover, audited, the owners told). Otherwise they would give a helper every
// permission, and the helper would make them the owner.
func TestAnAdministratorOutsideTheSpaceGivesNoRoleThatManagesIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRfix(t, st)
		f.role("RAB0000000", "space.read", "space.write", "space.members.manage", "space.manage")
		f.role("RAC0000000", "space.read", "space.manage")
		f.role("RAD0000000", moderator...)
		adm := &Handle{Info: Info{ID: "S1", Perms: AdminPerms, ViaAdmin: true, TenantID: roleTenant}}
		for _, r := range []string{"RAB0000000", "RAC0000000"} {
			if _, err := f.m.AddMember(ctx, adm, "adm", "ann", r); !errors.Is(err, ErrTakeover) {
				t.Fatalf("an administrator outside the space gave %s: %v", r, err)
			}
		}
		if _, err := f.m.AddMember(ctx, adm, "adm", "ann", "RAD0000000"); err != nil {
			t.Fatalf("a role that does not manage the space is theirs to give: %v", err)
		}
		if _, err := f.m.SetMemberRole(ctx, adm, "adm", "ann", "RAB0000000"); !errors.Is(err, ErrTakeover) {
			t.Fatalf("changed to a role that manages the space: %v", err)
		}
		// Who already manages the space is not theirs to change or end either.
		if _, err := f.m.AddMember(ctx, f.boss(), "boss", "bob", "RAC0000000"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.SetMemberRole(ctx, adm, "adm", "bob", perm.Viewer); !errors.Is(err, ErrTakeover) {
			t.Fatalf("a manager of the space demoted: %v", err)
		}
		if err := f.m.RemoveMember(ctx, store.User{ID: "adm"}, adm, "bob"); !errors.Is(err, ErrTakeover) {
			t.Fatalf("a manager of the space removed: %v", err)
		}
		rs, err := f.m.SpaceRoles(ctx, adm)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			if want := !r.Perms.Has(perm.Manage); r.Assignable != want {
				t.Errorf("role %s offered to the administrator: %v, want %v", r.ID, r.Assignable, want)
			}
		}
	})
}
