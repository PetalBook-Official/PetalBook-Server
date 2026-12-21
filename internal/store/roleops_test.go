package store_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// everything is a caller who holds every key of every tenant: a site administrator.
func everything() authz.Subject { return authz.SubjectOf(true, nil) }

func newRole(id, tenant, name string, keys ...string) store.Role {
	now := time.Now()
	return store.Role{ID: id, TenantID: tenant, Scope: store.RoleScopeTenant, Name: name, Keys: keys, Created: now, Updated: now}
}

// A role's name is 1 to 64 characters, never a built-in role's, and unique in its organisation without regard to
// case; its description is at most 200; an organisation has at most 50 roles of a level; a person holds at most 20
// directly (docs/design/custom-roles.md, 2.1 and 2.3).
func TestRoleNamesAndLimits(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 1)
		if _, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", "   ", "admin", " Member ", "VIEWER", "owner", "Editor", strings.Repeat("x", 65), "tab\there"} {
			if err := st.CreateRole(ctx, everything(), newRole("RX", tenB, bad)); !errors.Is(err, store.ErrInvalidRole) {
				t.Errorf("the name %q was taken: %v", bad, err)
			}
		}
		if err := st.CreateRole(ctx, everything(), newRole("R1", tenB, "  Auditors  ", "tenant.audit.read")); err != nil {
			t.Fatal(err)
		}
		if r, err := store.GetRole(ctx, st.Q(), "R1"); err != nil || r.Name != "Auditors" {
			t.Fatalf("the name is stored trimmed: %+v %v", r, err)
		}
		if err := st.CreateRole(ctx, everything(), newRole("R2", tenB, "AUDITORS")); !errors.Is(err, store.ErrRoleExists) {
			t.Fatalf("a name differing by case: %v", err)
		}
		if err := store.UpdateRole(ctx, st.Q(), "R1", "Auditors", strings.Repeat("d", 201), nil, time.Now()); !errors.Is(err, store.ErrInvalidRole) {
			t.Fatalf("a description of 201 characters: %v", err)
		}
		if err := store.UpdateRole(ctx, st.Q(), "R1", "Auditors", strings.Repeat("é", 200), nil, time.Now()); err != nil {
			t.Fatalf("a description of 200 characters: %v", err)
		}
		// Fifty roles of the level; the fifty-first is refused, and the other level is counted apart.
		for i := 2; i <= 50; i++ {
			if err := st.CreateRole(ctx, everything(), newRole(fmt.Sprintf("R%02d", i), tenB, fmt.Sprintf("role %d", i))); err != nil {
				t.Fatalf("role %d: %v", i, err)
			}
		}
		if err := st.CreateRole(ctx, everything(), newRole("R51", tenB, "one too many")); !errors.Is(err, store.ErrRoleLimit) {
			t.Fatalf("the fifty-first role: %v", err)
		}
		space := newRole("RSP", tenB, "space level", "space.read")
		space.Scope = store.RoleScopeSpace
		if err := st.InsertRole(ctx, st.Q(), space); err != nil {
			t.Fatalf("the spaces' level is counted apart: %v", err)
		}
		// A person holds twenty directly.
		rid := func(i int) string {
			if i == 1 {
				return "R1"
			}
			return fmt.Sprintf("R%02d", i)
		}
		for i := 1; i <= 20; i++ {
			if _, err := st.GiveRole(ctx, everything(), tenB, rid(i), store.GrantToUser, ids[0], time.Now()); err != nil {
				t.Fatalf("grant %d: %v", i, err)
			}
		}
		if _, err := st.GiveRole(ctx, everything(), tenB, "R21", store.GrantToUser, ids[0], time.Now()); !errors.Is(err, store.ErrRoleLimit) {
			t.Fatalf("the twenty-first role of a person: %v", err)
		}
		// Giving one already held changes nothing, and is no limit.
		if g, err := st.GiveRole(ctx, everything(), tenB, "R1", store.GrantToUser, ids[0], time.Now()); err != nil || g.Changed {
			t.Fatalf("a role held already: %+v %v", g, err)
		}
		// A stranger is not given one.
		if _, err := st.GiveRole(ctx, everything(), tenB, "R22", store.GrantToUser, "NOBODY", time.Now()); !errors.Is(err, store.ErrNotMember) {
			t.Fatalf("a stranger: %v", err)
		}
	})
}

// A caller of the role acts who lacks keys of the role (a synthetic subject: tenant.roles.manage is built-in only,
// so no real caller that reaches the acts lacks one) is refused in the store's transaction, and nothing is written.
func TestRoleActsGiveNoMoreThanTheCallerHolds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		weak := authz.Subject{Tenant: map[string]authz.Set{tenB: authz.Of(authz.TenantRolesManage, authz.TenantAuditRead)}}
		if err := st.CreateRole(ctx, weak, newRole("R1", tenB, "wide", "tenant.audit.read", "tenant.users.manage")); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("making a role with a key the caller lacks: %v", err)
		}
		if _, err := store.GetRole(ctx, st.Q(), "R1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("the refused role was written")
		}
		if err := st.CreateRole(ctx, weak, newRole("R1", tenB, "narrow", "tenant.audit.read")); err != nil {
			t.Fatalf("making a role of keys the caller holds: %v", err)
		}
		if err := st.CreateRole(ctx, everything(), newRole("R2", tenB, "wide", "tenant.audit.read", "tenant.users.manage")); err != nil {
			t.Fatal(err)
		}
		// Changing the keys: the keys being added are the caller's to give.
		keys := []string{"tenant.audit.read", "tenant.users.manage"}
		if _, err := st.ChangeRole(ctx, weak, tenB, "R1", nil, nil, keys, true, time.Now()); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("adding a key the caller lacks: %v", err)
		}
		if r, _ := store.GetRole(ctx, st.Q(), "R1"); len(r.Keys) != 1 {
			t.Fatalf("the refused change was written: %v", r.Keys)
		}
		if _, err := st.ChangeRole(ctx, weak, tenB, "R2", nil, nil, []string{"tenant.audit.read", "tenant.users.manage"}, true, time.Now()); err != nil {
			t.Fatalf("keeping the keys a role has: %v", err)
		}
		if _, err := st.ChangeRole(ctx, weak, tenB, "R2", nil, nil, []string{"tenant.audit.read"}, true, time.Now()); err != nil {
			t.Fatalf("taking a key away: %v", err)
		}
		// Giving, taking back and deleting a role is for who holds every key it gives.
		if _, err := st.GiveRole(ctx, everything(), tenB, "R2", store.GrantToUser, ids[0], time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateRole(ctx, everything(), newRole("R3", tenB, "managers", "tenant.users.manage")); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GiveRole(ctx, weak, tenB, "R3", store.GrantToUser, ids[1], time.Now()); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("giving a role whose keys the caller lacks: %v", err)
		}
		if _, err := st.GiveRole(ctx, everything(), tenB, "R3", store.GrantToUser, ids[1], time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := st.TakeRole(ctx, weak, tenB, "R3", store.GrantToUser, ids[1]); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("taking back a role whose keys the caller lacks: %v", err)
		}
		if _, err := st.RemoveRole(ctx, weak, tenB, "R3", ""); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("deleting a role whose keys the caller lacks: %v", err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM role_grants WHERE role_id = 'R3'`); n != 1 {
			t.Fatalf("the refused acts changed the grants: %d", n)
		}
		// A role of another organisation is not found, whoever asks.
		if _, err := st.GiveRole(ctx, everything(), store.DefaultTenantID, "R3", store.GrantToUser, ids[1], time.Now()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a role of another organisation: %v", err)
		}
		rm, err := st.RemoveRole(ctx, everything(), tenB, "R3", "")
		if err != nil || rm.People != 1 || len(rm.Reach) != 1 || rm.Reach[0] != ids[1] {
			t.Fatalf("%+v %v", rm, err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM role_grants WHERE role_id = 'R3'`); n != 0 {
			t.Fatal("deleting a role left its grants")
		}
	})
}

// subjectOf is what the session cache would hold for the person.
func subjectOf(t *testing.T, st *store.Store, id string) authz.Subject {
	t.Helper()
	u, err := store.GetUser(ctx, st.Q(), store.AllTenants(), id)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := st.SubjectOf(ctx, *u)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

// An organisation with an administrator A, a member M, a viewer V, and a viewer X who holds tenant.users.manage and
// tenant.invites.manage through a custom role.
func rolesOrg(t *testing.T, st *store.Store) (a, m, v, x string) {
	t.Helper()
	ids := orgWithPeople(t, st, tenB, 4)
	for i, role := range []string{"admin", "member", "viewer", "viewer"} {
		if _, err := add(st, tenB, ids[i], role, "invite", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateRole(ctx, everything(), newRole("RM", tenB, "people managers", "tenant.users.read", "tenant.users.manage", "tenant.invites.manage", "tenant.groups.manage")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GiveRole(ctx, everything(), tenB, "RM", store.GrantToUser, ids[3], time.Now()); err != nil {
		t.Fatal(err)
	}
	return ids[0], ids[1], ids[2], ids[3]
}

// Nobody changes the membership of someone who holds more than they do, or gives a built-in role that holds more
// (docs/design/custom-roles.md, 2.4): not by a role change, a suspension, a removal or an emergency account.
func TestAMembershipIsChangedOnlyByWhoHoldsWhatItHolds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, m, v, x := rolesOrg(t, st)
		by := subjectOf(t, st, x)
		if !by.Can(authz.TenantUsersManage, tenB) {
			t.Fatal("the manager does not hold the key their role gives")
		}
		role := func(r string) store.MembershipChange { return store.MembershipChange{Role: &r, By: &by} }
		state := func(s string) store.MembershipChange { return store.MembershipChange{State: &s, By: &by} }
		// Upwards: a built-in role that holds more than the caller does. A viewer holds nothing, so holds no
		// administrator's keys and not even a member's (tenant.spaces.create).
		for _, r := range []string{"admin", "member"} {
			if err := store.ChangeMembership(ctx, st.Q(), tenB, v, role(r)); !errors.Is(err, store.ErrOutranked) {
				t.Errorf("making a viewer %s: %v", r, err)
			}
		}
		if mem, _ := store.GetMembership(ctx, st.Q(), tenB, v); mem.Role != "viewer" {
			t.Fatalf("the refused change was written: %s", mem.Role)
		}
		// Downwards: the person holds more than the caller (a member holds tenant.spaces.create; an administrator all).
		for _, who := range []string{m, a} {
			if err := store.ChangeMembership(ctx, st.Q(), tenB, who, state("suspended")); !errors.Is(err, store.ErrOutranked) {
				t.Errorf("suspending %s: %v", who, err)
			}
			if err := store.ChangeMembership(ctx, st.Q(), tenB, who, role("viewer")); !errors.Is(err, store.ErrOutranked) {
				t.Errorf("demoting %s: %v", who, err)
			}
			if _, err := store.RemoveMembershipFull(ctx, st.Q(), tenB, who, false, time.Now(), by); !errors.Is(err, store.ErrOutranked) {
				t.Errorf("removing %s: %v", who, err)
			}
		}
		if err := store.SetEmergency(ctx, st.Q(), tenB, a, true, by); !errors.Is(err, store.ErrOutranked) {
			t.Errorf("an emergency account of an administrator: %v", err)
		}
		// A person who holds nothing the caller lacks is theirs to change.
		if err := store.ChangeMembership(ctx, st.Q(), tenB, v, state("suspended")); err != nil {
			t.Fatalf("suspending a viewer: %v", err)
		}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, v, role("viewer")); err != nil {
			t.Fatalf("a viewer's role as it is: %v", err)
		}
		// An administrator holds every key, and changes anyone.
		admin := subjectOf(t, st, a)
		ar := "admin"
		if err := store.ChangeMembership(ctx, st.Q(), tenB, v, store.MembershipChange{Role: &ar, By: &admin}); err != nil {
			t.Fatalf("an administrator makes an administrator: %v", err)
		}
		// The rule is the same when the keys come through a custom role the person holds: giving X's role to a
		// member makes the member outrank a caller who lacks spaces.create.
		if _, err := st.GiveRole(ctx, everything(), tenB, "RM", store.GrantToUser, m, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, m, state("suspended")); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("a member who also holds a role: %v", err)
		}
		// A person with no membership holds nothing in the organisation, and is not found.
		if err := store.ChangeMembership(ctx, st.Q(), tenB, "NOBODY", state("suspended")); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
	})
}

// Putting people into a group that holds custom roles gives them those roles: the caller holds every key of them
// (adding, taking out and the roles of a group an invitation names are read in the transaction of the change).
func TestAGroupThatHoldsRolesIsCoveredByTheCaller(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		_, _, _, x := rolesOrg(t, st)
		by := subjectOf(t, st, x)
		now := time.Now()
		for _, g := range []string{"G1", "G2"} {
			if err := store.InsertGroup(ctx, st.Q(), store.Group{ID: g, TenantID: tenB, Name: g, Source: store.GroupLocal, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.CreateRole(ctx, everything(), newRole("RA", tenB, "auditors", "tenant.audit.read")); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GiveRole(ctx, everything(), tenB, "RA", store.GrantToGroup, "G1", now); err != nil {
			t.Fatal(err)
		}
		if _, err := st.GiveRole(ctx, everything(), tenB, "RM", store.GrantToGroup, "G2", now); err != nil {
			t.Fatal(err)
		}
		if err := store.CoverGroup(ctx, st.Q(), by, tenB, "G1"); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("a group of a role the caller lacks: %v", err)
		}
		if err := store.CoverGroup(ctx, st.Q(), by, tenB, "G2"); err != nil {
			t.Fatalf("a group of the caller's own role: %v", err)
		}
		set, err := store.GroupRoleKeys(ctx, st.Q(), "G1", "G2")
		if err != nil || !set.Has(authz.TenantAuditRead) || !set.Has(authz.TenantUsersManage) {
			t.Fatalf("%v %v", set.Names(), err)
		}
	})
}

// A tenant that does not have the feature custom roles gives its people nothing by a role (the subject builder
// leaves them out) and the roles are back when it has it again; what a transaction reads is not gated.
func TestARoleGivesNothingWhileTheFeatureIsOff(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		_, _, _, x := rolesOrg(t, st)
		if !subjectOf(t, st, x).Can(authz.TenantUsersManage, tenB) {
			t.Fatal("the role gives nothing with the feature on")
		}
		off := true
		st.SetRoleGate(func(_ context.Context, tenant string) bool { return !(off && tenant == tenB) })
		if subjectOf(t, st, x).Can(authz.TenantUsersManage, tenB) {
			t.Fatal("the role gives its keys with the feature off")
		}
		// What is read inside a transaction sees the stored roles, whatever the gate says: it never asks the settings.
		keys, ok, err := store.MemberKeys(ctx, st.Q(), tenB, x)
		if err != nil || !ok || !keys.Has(authz.TenantUsersManage) {
			t.Fatalf("%v %v %v", keys.Names(), ok, err)
		}
		off = false
		if !subjectOf(t, st, x).Can(authz.TenantUsersManage, tenB) {
			t.Fatal("the role does not come back with the feature on")
		}
	})
}

// A role written by another process is seen once the table is looked at again, at most once in 30 seconds.
func TestARoleOfAnotherProcessIsTakenIn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		st.RefreshCustomRoles(ctx, now)
		if st.CustomRoles() {
			t.Fatal("a fresh database has a role")
		}
		if _, err := st.Q().Exec(ctx, `INSERT INTO roles(id, tenant_id, scope, name, name_key, keys, created, updated) VALUES ('RX', '', 'site', 'x', 'x', '[]', 1, 1)`); err != nil {
			t.Fatal(err)
		}
		st.RefreshCustomRoles(ctx, now.Add(time.Second)) // too soon: not looked at
		if st.CustomRoles() {
			t.Fatal("looked at again within the delay")
		}
		st.RefreshCustomRoles(ctx, now.Add(time.Minute))
		if !st.CustomRoles() {
			t.Fatal("a role of another process was not taken in")
		}
	})
}

// An act on a person's account is for a caller who holds every key the person holds in each organisation they are in.
func TestAnAccountIsCoveredInEveryOrganisationOfThePerson(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		ids := orgWithPeople(t, st, tenB, 2)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T000000003", Slug: "other", Name: "Other", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		// The person is a member of one organisation and an administrator of the other.
		if _, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := add(st, "T000000003", ids[0], "admin", "invite", nil); err != nil {
			t.Fatal(err)
		}
		// (Nothing is read while no custom role exists: nobody then holds less than an administrator and reaches here.)
		if err := st.CreateRole(ctx, everything(), newRole("RX", tenB, "any")); err != nil {
			t.Fatal(err)
		}
		member, _ := authz.RoleSet(authz.RoleMember)
		inB := authz.Subject{Tenant: map[string]authz.Set{tenB: member}}
		if err := store.CoverAccount(ctx, st.Q(), inB, ids[0]); !errors.Is(err, store.ErrOutranked) {
			t.Fatalf("a caller who covers one organisation of the person and not the other: %v", err)
		}
		both := authz.Subject{Tenant: map[string]authz.Set{tenB: member, "T000000003": authz.OfScope(authz.ScopeTenant)}}
		if err := store.CoverAccount(ctx, st.Q(), both, ids[0]); err != nil {
			t.Fatalf("a caller who covers both: %v", err)
		}
		if err := store.CoverAccount(ctx, st.Q(), authz.Subject{}, ids[1]); err != nil {
			t.Fatalf("a person in no organisation holds nothing: %v", err)
		}
	})
}

// A role whose id is taken is refused with the database's unique violation, not as a name already taken: the API
// answers ErrRoleExists with 409 role_exists, which would send the person to rename a role whose name is free. A
// violation of the name's own index (two writes of one name at once) is ErrRoleExists.
func TestATakenRoleIDIsNotATakenName(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		orgWithPeople(t, st, tenB, 1)
		if err := st.CreateRole(ctx, everything(), newRole("RSAME", tenB, "First")); err != nil {
			t.Fatal(err)
		}
		err := st.CreateRole(ctx, everything(), newRole("RSAME", tenB, "Second"))
		if errors.Is(err, store.ErrRoleExists) || !store.IsUnique(err) {
			t.Fatalf("a taken id: %v, want the unique violation of the id", err)
		}
		if err := store.RoleNameClash(err); errors.Is(err, store.ErrRoleExists) {
			t.Fatalf("a taken id is reported as a taken name")
		}
		// The name's index, met by a write that did not look first.
		_, err = st.Q().Exec(ctx, `INSERT INTO roles(id, tenant_id, scope, name, name_key, description, keys, ceiling, created, updated) VALUES (?, ?, ?, ?, ?, '', '[]', '', 0, 0)`,
			"ROTHER", tenB, store.RoleScopeTenant, "FIRST", store.FoldName("FIRST"))
		if !store.IsUnique(err) || !errors.Is(store.RoleNameClash(err), store.ErrRoleExists) {
			t.Fatalf("a taken name: %v", err)
		}
	})
}
