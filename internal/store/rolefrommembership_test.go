package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A person's role is their membership's (3.7): the account has none of its own.
// These tests read every role from the membership, and a person in two
// organisations has one per organisation.

const tenC = "T000000003"

// threeTenants is twoTenants and a third, "C", with nobody in it.
func threeTenants(t *testing.T, st *store.Store) {
	t.Helper()
	twoTenants(t, st)
	now := time.Now()
	if err := st.CreateTenant(ctx, store.Tenant{ID: tenC, Slug: "cee", Name: "Cee", Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertSpace(ctx, st.Q(), tenC, "Sc", "Space c", "", "", now); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertGroup(ctx, st.Q(), store.Group{ID: "Gc", TenantID: tenC, Name: "Group", Source: "local", Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
}

func addMember(t *testing.T, st *store.Store, tenant, user, role string) {
	t.Helper()
	if ok, err := add(st, tenant, user, role, "admin", nil); err != nil || !ok {
		t.Fatalf("add %s to %s: %v %v", user, tenant, ok, err)
	}
}

func TestTheAccountsRoleIsReadFromItsMembership(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		// Ub is a member of B by InsertUser; the role is the row's.
		if u, err := store.GetUser(ctx, q, store.AllTenants(), "Ub"); err != nil || u.Role != "member" {
			t.Fatalf("%+v %v", u, err)
		}
		if err := store.SetRole(ctx, q, "Ub", "viewer"); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, q, tenB, "Ub"); m.Role != "viewer" {
			t.Fatalf("the membership holds the role: %+v", m)
		}
		if u, _ := store.GetUser(ctx, q, store.AllTenants(), "Ub"); u.Role != "viewer" {
			t.Fatalf("the account reads it: %+v", u)
		}
		// A person of an organisation who has no membership has no role.
		if err := store.InsertUser(ctx, q, store.User{ID: "Ux", Username: "ux", Name: "ux", Created: time.Now(), TenantID: tenB}); err != nil {
			t.Fatal(err)
		}
		if u, _ := store.GetUser(ctx, q, store.AllTenants(), "Ux"); u.Role != "" {
			t.Fatalf("no membership, no role: %+v", u)
		}
		if err := store.SetRole(ctx, q, "Ux", "admin"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a role is the membership's: %v", err)
		}
		// The list reads it too, and filters by it.
		rows, _, err := store.ListUserRows(ctx, q, store.InTenant(tenB), store.UserFilter{Role: "viewer"})
		if err != nil || len(rows) != 1 || rows[0].ID != "Ub" || rows[0].Role != "viewer" {
			t.Fatalf("%+v %v", rows, err)
		}
		// The administrators of a tenant are the memberships' administrators.
		if err := store.SetRole(ctx, q, "Ub", "admin"); err != nil {
			t.Fatal(err)
		}
		admins, total, err := store.TenantAdmins(ctx, q, store.InTenant(tenB), 10)
		if err != nil || total != 1 || len(admins) != 1 || admins[0].ID != "Ub" {
			t.Fatalf("%+v %d %v", admins, total, err)
		}
		if n, err := store.CountTenantPasswordAdmins(ctx, q, tenB); err != nil || n != 0 {
			t.Fatalf("no password: %d %v", n, err)
		}
	})
}

func TestThePersonalHomeHasARowOnlyForARoleItDoesNotImply(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		q := st.Q()
		rowOf := func(id string) (string, bool) {
			m, err := store.GetMembership(ctx, q, store.DefaultTenantID, id)
			return m.Role, err == nil
		}
		for _, u := range []store.User{
			{ID: "Um", Username: "m", Name: "m", Role: "member", Created: now},
			{ID: "Us", Username: "s", Name: "s", Role: "admin", SiteAdmin: true, Created: now},
			{ID: "Ua", Username: "a", Name: "a", Role: "admin", Created: now},
			{ID: "Uv", Username: "v", Name: "v", Role: "viewer", Created: now},
		} {
			if err := store.InsertUser(ctx, q, u); err != nil {
				t.Fatal(err)
			}
		}
		for id, want := range map[string]string{"Um": "", "Us": "", "Ua": "admin", "Uv": "viewer"} {
			if got, has := rowOf(id); got != want || has != (want != "") {
				t.Errorf("%s: row %q %v", id, got, has)
			}
		}
		for id, want := range map[string]string{"Um": "member", "Us": "admin", "Ua": "admin", "Uv": "viewer"} {
			if u, _ := store.GetUser(ctx, q, store.AllTenants(), id); u.Role != want {
				t.Errorf("%s reads %q, want %q", id, u.Role, want)
			}
		}
		// A role changes by writing or dropping the row.
		if err := store.SetRole(ctx, q, "Uv", "member"); err != nil {
			t.Fatal(err)
		}
		if _, has := rowOf("Uv"); has {
			t.Fatal("a member has no row")
		}
		if err := store.SetRole(ctx, q, "Um", "viewer"); err != nil {
			t.Fatal(err)
		}
		if got, _ := rowOf("Um"); got != "viewer" {
			t.Fatalf("%q", got)
		}
		// Making an administrator one of the server drops the row; ending it keeps the role.
		if err := store.SetSiteAdmin(ctx, q, "Ua", true); err != nil {
			t.Fatal(err)
		}
		if _, has := rowOf("Ua"); has {
			t.Fatal("a site administrator is one without a row")
		}
		if err := store.SetSiteAdmin(ctx, q, "Us", false); err != nil {
			t.Fatal(err)
		}
		if got, _ := rowOf("Us"); got != "admin" {
			t.Fatalf("stays an administrator of the default tenant: %q", got)
		}
		if err := store.SetSiteAdmin(ctx, q, "Um", true); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a viewer cannot be made one: %v", err)
		}
		// The default tenant's administrators: the site's and the ones with a row.
		admins, total, err := store.TenantAdmins(ctx, q, store.InTenant(store.DefaultTenantID), 10)
		if err != nil || total != 2 || len(admins) != 2 {
			t.Fatalf("%+v %d %v", admins, total, err)
		}
	})
}

func TestAPersonIsLinkedToSpacesAndGroupsOfTheirOrganisationsOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		// Ub is in B. Not in C, and in the default tenant only as its own home (B).
		if err := store.AddMember(ctx, q, "Sc", "Ub", "editor", now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a person of no membership in C is not added to its space: %v", err)
		}
		if err := store.AddLocalMembers(ctx, q, "Gc", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if n := groupPeople(t, st, "Gc"); n != 0 {
			t.Fatalf("nor to its group: %d", n)
		}
		// A second membership lets them in, in the tenant of that membership only.
		addMember(t, st, tenC, "Ub", "member")
		if err := store.AddMember(ctx, q, "Sc", "Ub", "editor", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, q, "Gc", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if n := groupPeople(t, st, "Gc"); n != 1 {
			t.Fatalf("a member of C joins its group: %d", n)
		}
		if err := store.AddMember(ctx, q, "Sa", "Ub", "editor", now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("not the default tenant's space, whose people are the ones whose home it is: %v", err)
		}
		// A suspended membership links nothing.
		if err := store.SetMembershipState(ctx, q, tenC, "Ub", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sb", "Ub", "editor", now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("left B, so not in its spaces: %v", err)
		}
		// The default tenant's spaces take the people whose home it is, with no row.
		if err := store.InsertUser(ctx, q, store.User{ID: "Uh", Username: "uh", Name: "uh", Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sa", "Uh", "editor", now); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTheViewerCeilingIsThatOfEachMembership(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		// A person who is an administrator of B and a viewer of C.
		addMember(t, st, tenC, "Ub", "viewer")
		if err := store.SetRole(ctx, q, "Ub", "admin"); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"Sb", "Sc"} {
			if err := store.AddMember(ctx, q, s, "Ub", "editor", now); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := store.ListUserAccess(ctx, q, "Ub")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]store.UserAccess{}
		for _, r := range rows {
			got[r.SpaceID] = r
		}
		if r := got["Sb"]; r.UserRole != "admin" || !r.Member {
			t.Errorf("B: %+v", r)
		}
		if r := got["Sc"]; r.UserRole != "viewer" || !r.Member {
			t.Errorf("C: %+v", r)
		}
		// Standing in a space reads the membership of the space's tenant, too.
		for s, want := range map[string]string{"Sb": "editor", "Sc": "viewer"} {
			roles, _, err := store.MemberStanding(ctx, q, s, "Ub")
			if err != nil || len(roles) != 1 || roles[0] != want {
				t.Errorf("%s: %v %v, want %s", s, roles, err, want)
			}
		}
		// A viewer of C owns nothing of C, and an administrator of B may own in B.
		if err := store.AddMember(ctx, q, "Sc", "Ub", "owner", now); !errors.Is(err, store.ErrViewerOwner) {
			t.Errorf("a viewer of C does not own its space: %v", err)
		}
		if err := store.InsertSpace(ctx, q, tenB, "Sb2", "Space b2", "", "", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sb2", "Ub", "owner", now); err != nil {
			t.Errorf("an administrator of B does: %v", err)
		}
		// A suspended membership is no standing, and is told.
		if err := store.SetMembershipState(ctx, q, tenC, "Ub", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		rows, _ = store.ListUserAccess(ctx, q, "Ub")
		for _, r := range rows {
			if r.SpaceID == "Sc" && r.Member {
				t.Errorf("suspended: %+v", r)
			}
		}
	})
}

func TestEveryLinkOfAPersonHasAMembershipOfItsTenant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		if bad, err := store.LinksWithoutMembership(ctx, q); err != nil || len(bad) != 0 {
			t.Fatalf("%v %v", bad, err)
		}
		if err := store.AddMember(ctx, q, "Sb", "Ub", "editor", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sa", "Ua", "editor", now); err != nil {
			t.Fatal(err)
		}
		if bad, err := store.LinksWithoutMembership(ctx, q); err != nil || len(bad) != 0 {
			t.Fatalf("%v %v", bad, err)
		}
		// A row the statements would not write is found: written by hand.
		if _, err := q.Exec(ctx, `INSERT INTO space_members(space_id, user_id, role, created) VALUES ('Sc', 'Ub', 'editor', 0)`); err != nil {
			t.Fatal(err)
		}
		if bad, err := store.LinksWithoutMembership(ctx, q); err != nil || len(bad) != 1 || bad[0] != "space_members Ub "+tenC {
			t.Fatalf("%v %v", bad, err)
		}
		// An administrator of the server is a member of a space they took over.
		if err := store.SetSiteAdmin(ctx, q, "Ub", true); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

func groupPeople(t *testing.T, st *store.Store, group string) int {
	t.Helper()
	var n int
	if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM group_members WHERE group_id = ?`, group).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRemovingAMembershipTakesTheirPlacesInThatTenantOnly(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		addMember(t, st, tenC, "Ub", "member")
		for _, s := range []string{"Sb", "Sc"} {
			if err := store.AddMember(ctx, q, s, "Ub", "editor", now); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.AddLocalMembers(ctx, q, "Gb", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, q, "Gc", []string{"Ub"}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); err != nil {
			t.Fatal(err)
		}
		count := func(sql string, args ...any) int {
			var n int
			if err := q.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count(`SELECT COUNT(*) FROM space_members WHERE user_id = 'Ub' AND space_id = 'Sb'`); n != 0 {
			t.Errorf("still in B's space: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM group_members WHERE user_id = 'Ub' AND group_id = 'Gb'`); n != 0 {
			t.Errorf("still in B's group: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM space_members WHERE user_id = 'Ub' AND space_id = 'Sc'`); n != 1 {
			t.Errorf("C's space was touched: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM group_members WHERE user_id = 'Ub' AND group_id = 'Gc'`); n != 1 {
			t.Errorf("C's group was touched: %d", n)
		}
		if bad, err := store.LinksWithoutMembership(ctx, q); err != nil || len(bad) != 0 {
			t.Errorf("%v %v", bad, err)
		}
	})
}

func TestRemovingTheOnlyOwnerOfASpaceNeedsAnHeir(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		threeTenants(t, st)
		q := st.Q()
		now := time.Now()
		if err := store.AddMember(ctx, q, "Sb", "Ub", "owner", now); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); !errors.Is(err, store.ErrHeirRequired) {
			t.Fatalf("the space would have no owner: %v", err)
		}
		if _, err := store.GetMembership(ctx, q, tenB, "Ub"); err != nil {
			t.Fatalf("nothing was removed: %v", err)
		}
		// With a second owner they can go.
		if err := store.InsertUser(ctx, q, store.User{ID: "Uo", Username: "uo", Name: "uo", Role: "member", Created: now, TenantID: tenB}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sb", "Uo", "owner", now); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, "Ub"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestADefaultTenantAdministratorListReadsOnlyActiveAdministrators(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		q := st.Q()
		for _, u := range []store.User{
			{ID: "Dsite", Username: "s", Name: "s", Role: "admin", SiteAdmin: true, Created: now},
			{ID: "Dadm", Username: "a", Name: "a", Role: "admin", Created: now},
			{ID: "Dmem", Username: "m", Name: "m", Role: "member", Created: now},
		} {
			if err := store.InsertUser(ctx, q, u); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetMembershipState(ctx, q, store.DefaultTenantID, "Dadm", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		admins, total, err := store.TenantAdmins(ctx, q, store.InTenant(store.DefaultTenantID), 10)
		if err != nil || total != 1 || len(admins) != 1 || admins[0].ID != "Dsite" {
			t.Fatalf("a suspended administrator is not listed: %+v %d %v", admins, total, err)
		}
		// Nor in tenant B.
		threeTenants(t, st)
		addMember(t, st, tenC, "Ub", "admin")
		if err := store.SetMembershipState(ctx, q, tenC, "Ub", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if _, total, err := store.TenantAdmins(ctx, q, store.InTenant(tenC), 10); err != nil || total != 0 {
			t.Fatalf("%d %v", total, err)
		}
	})
}
