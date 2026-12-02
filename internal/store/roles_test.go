package store_test

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestCustomRolesAndTheirGrants(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		q := st.Q()
		if st.CustomRoles() {
			t.Fatal("a fresh database has no custom role")
		}
		for _, u := range []string{"U1", "U2"} {
			if err := store.InsertUser(ctx, q, store.User{ID: u, Username: u, Name: u, Role: "member", Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		mkGroup(t, st, "G1", "auditors", store.GroupLocal)
		if err := store.AddLocalMembers(ctx, q, "G1", []string{"U1"}, now); err != nil {
			t.Fatal(err)
		}
		site := store.Role{ID: "R1", Scope: store.RoleScopeSite, Name: "watchers", Keys: []string{"site.status.read"}, Created: now, Updated: now}
		ten := store.Role{ID: "R2", TenantID: store.DefaultTenantID, Scope: store.RoleScopeTenant, Name: "audit", Keys: []string{"tenant.audit.read"}, Created: now, Updated: now}
		for _, r := range []store.Role{site, ten} {
			if err := st.InsertRole(ctx, q, r); err != nil {
				t.Fatal(err)
			}
		}
		if !st.CustomRoles() {
			t.Fatal("inserting a role does not say so")
		}
		dup := ten
		dup.ID = "R3"
		if err := st.InsertRole(ctx, q, dup); !errors.Is(err, store.ErrRoleExists) {
			t.Fatalf("a role's name is unique in its tenant: %v", err)
		}
		bad := site
		bad.ID, bad.Name, bad.Scope = "R4", "odd", "planet"
		if err := st.InsertRole(ctx, q, bad); err == nil {
			t.Fatal("a role of no scope was stored")
		}
		if err := store.UpdateRole(ctx, q, "R2", "audit", "", []string{"tenant.audit.read", "tenant.usage.read"}, now); err != nil {
			t.Fatal(err)
		}
		if r, err := store.GetRole(ctx, q, "R2"); err != nil || !slices.Equal(r.Keys, []string{"tenant.audit.read", "tenant.usage.read"}) {
			t.Fatal(r, err)
		}
		if l, err := store.ListRoles(ctx, q, ""); err != nil || len(l) != 1 || l[0].ID != "R1" {
			t.Fatal(l, err)
		}

		for _, g := range []store.RoleGrant{
			{RoleID: "R1", SubjectKind: store.GrantToUser, SubjectID: "U1"},
			{RoleID: "R2", SubjectKind: store.GrantToGroup, SubjectID: "G1"},
		} {
			g.Created = now
			if err := store.InsertRoleGrant(ctx, q, g); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertRoleGrant(ctx, q, store.RoleGrant{RoleID: "R1", SubjectKind: "robot", SubjectID: "U1", Created: now}); err == nil {
			t.Fatal("a grant to neither a person nor a group was stored")
		}
		held, err := store.HeldRoles(ctx, q, "U1")
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(held, func(i, j int) bool { return held[i].Scope < held[j].Scope })
		if len(held) != 2 || held[0].Scope != "site" || held[0].TenantID != "" ||
			held[1].Scope != "tenant" || held[1].TenantID != store.DefaultTenantID || len(held[1].Keys) != 2 {
			t.Fatalf("%+v", held)
		}
		if held, _ := store.HeldRoles(ctx, q, "U2"); len(held) != 0 {
			t.Fatalf("%+v", held)
		}

		// A group's grants go with the group; a role's with the role.
		if err := store.DeleteGroup(ctx, q, "G1"); err != nil {
			t.Fatal(err)
		}
		if held, _ := store.HeldRoles(ctx, q, "U1"); len(held) != 1 {
			t.Fatalf("%+v", held)
		}
		if err := store.DeleteRole(ctx, q, "R1"); err != nil {
			t.Fatal(err)
		}
		if held, _ := store.HeldRoles(ctx, q, "U1"); len(held) != 0 {
			t.Fatalf("%+v", held)
		}
		if err := store.DeleteRole(ctx, q, "R1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		// The flag is read at start: a role left is found, none is not.
		if err := st.ReloadCustomRoles(); err != nil || !st.CustomRoles() {
			t.Fatal(err)
		}
		if err := store.DeleteRole(ctx, q, "R2"); err != nil {
			t.Fatal(err)
		}
		if err := st.ReloadCustomRoles(); err != nil || st.CustomRoles() {
			t.Fatal(err)
		}
	})
}

// A role lists keys that exist, of its scope,
// and never one only the built-in roles hold; a tenant's role is held in that
// tenant only.
func TestARoleHoldsOnlyKeysOfItsScope(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		q := st.Q()
		const tn = "T000000002"
		if err := st.CreateTenant(ctx, store.Tenant{ID: tn, Slug: "two", Name: "Two", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		role := func(id, scope, tenant string, keys ...string) store.Role {
			return store.Role{ID: id, TenantID: tenant, Scope: scope, Name: id, Keys: keys, Created: now, Updated: now}
		}
		for _, r := range []store.Role{
			role("B1", store.RoleScopeSite, "", "site.nothing"),
			role("B2", store.RoleScopeSite, "", "space.read"),
			role("B3", store.RoleScopeTenant, store.DefaultTenantID, "site.status.read"),
			role("B4", store.RoleScopeSpace, store.DefaultTenantID, "tenant.users.read"),
			role("B5", store.RoleScopeSite, "", "site.spaces.personal.content"),
			role("B6", store.RoleScopeTenant, "", "tenant.users.read"),
		} {
			if err := st.InsertRole(ctx, q, r); !errors.Is(err, store.ErrInvalidRole) {
				t.Errorf("%s was stored: %v", r.ID, err)
			}
		}
		if err := st.InsertRole(ctx, q, role("A", store.RoleScopeTenant, store.DefaultTenantID, "tenant.audit.read")); err != nil {
			t.Fatal(err)
		}
		if r, _ := store.GetRole(ctx, q, "A"); !slices.Equal(r.Keys, []string{"tenant.audit.read"}) {
			t.Fatalf("the keys stored: %v", r.Keys)
		}
		if err := store.UpdateRole(ctx, q, "A", "A", "", []string{"site.status.read"}, now); !errors.Is(err, store.ErrInvalidRole) {
			t.Fatal(err)
		}
		// Held in another tenant: refused, and ignored if it is there anyway.
		g := store.RoleGrant{RoleID: "A", SubjectKind: store.GrantToUser, SubjectID: "U1", TenantID: tn, Created: now}
		if err := store.InsertRoleGrant(ctx, q, g); !errors.Is(err, store.ErrInvalidRole) {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `INSERT INTO role_grants(role_id, subject_kind, subject_id, tenant_id, created) VALUES ('A', 'user', 'U1', ?, 0)`, tn); err != nil {
			t.Fatal(err)
		}
		if held, _ := store.HeldRoles(ctx, q, "U1"); len(held) != 0 {
			t.Fatalf("%+v", held)
		}
		g.TenantID = store.DefaultTenantID
		if err := store.InsertRoleGrant(ctx, q, g); err != nil {
			t.Fatal(err)
		}
		if held, _ := store.HeldRoles(ctx, q, "U1"); len(held) != 1 {
			t.Fatalf("%+v", held)
		}
	})
}

func TestATenantsRolesGoWithIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		const tn = "T000000002"
		if err := st.CreateTenant(ctx, store.Tenant{ID: tn, Slug: "two", Name: "Two", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "R1", TenantID: tn, Scope: store.RoleScopeTenant, Name: "r", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "R2", Scope: store.RoleScopeSite, Name: "s", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		// A site role held in the tenant: the grant goes, the role stays.
		mkUser(t, st, "U9", "u9", "member")
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: tn, User: "U9", Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRoleGrant(ctx, st.Q(), store.RoleGrant{RoleID: "R2", SubjectKind: store.GrantToUser, SubjectID: "U9", TenantID: tn, Created: now}); err != nil {
			t.Fatal(err)
		}
		// A tenant with people is not empty: the person's place is taken away
		// first, as the tenant's delete asks, leaving the grant for it to remove.
		if _, err := st.Q().Exec(ctx, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = 'U9'`, tn); err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteTenant(ctx, tn); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM roles`); n != 1 {
			t.Fatal(n)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM role_grants`); n != 0 {
			t.Fatal(n)
		}
	})
}

// The organisation roles a person or a group holds are read in two statements, however many roles the organisation
// has: those given to the subject, and those given to the groups of a person. Another organisation's subject, and
// one that does not exist, hold none of this organisation's roles.
func TestRolesHeldBy(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		q := st.Q()
		mk := func(id, tenant, name string) {
			t.Helper()
			if err := st.InsertRole(ctx, q, store.Role{ID: id, TenantID: tenant, Scope: store.RoleScopeTenant, Name: name, Keys: []string{"tenant.audit.read"}, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		give := func(role, kind, subject, tenant string) {
			t.Helper()
			if err := store.InsertRoleGrant(ctx, q, store.RoleGrant{RoleID: role, SubjectKind: kind, SubjectID: subject, TenantID: tenant, Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		mk("RB1", tenB, "Beta")
		mk("RB2", tenB, "alpha")
		mk("RB3", tenB, "Gamma")
		mk("RA1", tenA, "Alpha")
		spaceRole(t, st, "RS1", tenB, "space.read")
		if err := store.AddLocalMembers(ctx, q, "Gb", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		// The same person is in the group a second time, through a provider's value: the group is told once.
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, provider, value, created) VALUES ('Gb', 'Ub', 'idp', 'staff', ?)`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		give("RB1", store.GrantToUser, "Ub", tenB)
		give("RB2", store.GrantToGroup, "Gb", tenB)
		give("RB1", store.GrantToGroup, "Gb", tenB)
		give("RA1", store.GrantToUser, "Ua", tenA)
		names := func(l []store.SubjectRole) (out []string) {
			for _, r := range l {
				out = append(out, r.Name)
			}
			return
		}
		held, err := store.RolesHeldBy(ctx, q, tenB, store.GrantToUser, "Ub")
		if err != nil || !slices.Equal(names(held), []string{"alpha", "Beta"}) {
			t.Fatal(names(held), err)
		}
		// alpha comes only through the group; Beta is theirs and the group's.
		if held[0].Direct || len(held[0].ViaGroups) != 1 || held[0].ViaGroups[0].ID != "Gb" || !held[1].Direct || len(held[1].ViaGroups) != 1 {
			t.Fatalf("how they hold them: %+v", held)
		}
		g, err := store.RolesHeldBy(ctx, q, tenB, store.GrantToGroup, "Gb")
		if err != nil || !slices.Equal(names(g), []string{"alpha", "Beta"}) || !g[0].Direct || len(g[0].ViaGroups) != 0 {
			t.Fatal(g, err)
		}
		// Not this organisation's: a person and a group of A, a name nobody has, and A's subject asked in B.
		for _, c := range []struct{ tenant, kind, id string }{
			{tenB, store.GrantToUser, "Ua"}, {tenB, store.GrantToGroup, "Ga"}, {tenB, store.GrantToUser, "nobody"}, {tenA, store.GrantToUser, "Ub"},
		} {
			l, err := store.RolesHeldBy(ctx, q, c.tenant, c.kind, c.id)
			if err != nil || len(l) != 0 {
				t.Fatalf("%v: %v %v", c, l, err)
			}
		}
		// Two statements, and not more with more roles.
		count := func() int {
			rq, log := st.RecordingQ()
			if _, err := store.RolesHeldBy(ctx, rq, tenB, store.GrantToUser, "Ub"); err != nil {
				t.Fatal(err)
			}
			return len(log())
		}
		before := count()
		for i := 0; i < 10; i++ {
			id := fmt.Sprintf("RX%d", i)
			mk(id, tenB, "extra "+id)
			give(id, store.GrantToUser, "Ub", tenB)
		}
		if after := count(); before != 2 || after != 2 {
			t.Fatalf("statements: %d, then %d with more roles", before, after)
		}
		if l, _ := store.RolesHeldBy(ctx, q, tenB, store.GrantToUser, "Ub"); len(l) != 12 {
			t.Fatalf("%d roles", len(l))
		}
	})
}
