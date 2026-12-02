package store_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// orgWithPeople makes a tenant and n people in the default tenant, ids U00..
func orgWithPeople(t *testing.T, st *store.Store, tenant string, n int) []string {
	t.Helper()
	now := time.Now()
	if tenant != store.DefaultTenantID {
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenant, Slug: "org-" + tenant, Name: "Org " + tenant, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("U%03d", i)
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: ids[i], Username: "u" + ids[i], Name: "Person " + ids[i], Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

func add(st *store.Store, tenant, user, role, via string, cap *int64) (bool, error) {
	var added bool
	err := st.Tx(ctx, func(q store.Q) error {
		var err error
		added, err = store.AddMembership(ctx, q, store.NewMembership{Tenant: tenant, User: user, Role: role, Via: via, Now: time.Now(), PeopleCap: cap})
		return err
	})
	return added, err
}

func TestMembershipRoundTrip(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 3)
		q := st.Q()
		if ok, err := add(st, tenB, ids[0], "admin", "created", nil); err != nil || !ok {
			t.Fatalf("add: %v %v", ok, err)
		}
		// The same person twice is no second row, and no error.
		if ok, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil || ok {
			t.Fatalf("again: %v %v", ok, err)
		}
		m, err := store.GetMembership(ctx, q, tenB, ids[0])
		if err != nil || m.Role != "admin" || m.Via != "created" || m.State != "active" || m.Emergency || m.NameKey != store.FoldName("Person U000") || m.Joined.IsZero() {
			t.Fatalf("%+v %v", m, err)
		}
		if _, err := store.GetMembership(ctx, q, tenB, ids[1]); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a stranger: %v", err)
		}
		// The personal home has no rows.
		if _, err := add(st, store.DefaultTenantID, ids[0], "member", "admin", nil); !errors.Is(err, store.ErrDefaultTenantMembership) {
			t.Fatalf("default tenant: %v", err)
		}
		// An unknown person or tenant is refused.
		if _, err := add(st, tenB, "nobody", "member", "admin", nil); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown person: %v", err)
		}
		if _, err := add(st, tenB, ids[1], "owner", "invite", nil); !errors.Is(err, store.ErrInvalidMembership) {
			t.Fatalf("bad role: %v", err)
		}
		if _, err := add(st, tenB, ids[1], "member", "nonsense", nil); !errors.Is(err, store.ErrInvalidMembership) {
			t.Fatalf("bad via: %v", err)
		}
		if _, err := add(st, tenB, ids[1], "viewer", "domain", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMembershipRole(ctx, q, tenB, ids[1], "member", "idp:P:admin"); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, q, tenB, ids[1]); m.Role != "member" || m.RoleSource != "idp:P:admin" {
			t.Fatalf("%+v", m)
		}
		if err := store.SetMembershipState(ctx, q, tenB, ids[1], "suspended"); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, q, tenB, ids[1]); m.State != "suspended" {
			t.Fatalf("%+v", m)
		}
		if err := store.SetMembershipState(ctx, q, tenB, ids[1], "gone"); !errors.Is(err, store.ErrInvalidMembership) {
			t.Fatalf("bad state: %v", err)
		}
		if err := store.SetMembershipRole(ctx, q, tenB, "nobody", "member", ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("role of a stranger: %v", err)
		}

		// A person's memberships, by tenant; the home is never listed.
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T000000003", Slug: "other", Name: "Other", Created: time.Now(), Updated: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := add(st, "T000000003", ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		ms, err := store.ListMemberships(ctx, q, ids[0])
		if err != nil || len(ms) != 2 || ms[0].TenantID != tenB || ms[1].TenantID != "T000000003" {
			t.Fatalf("%+v %v", ms, err)
		}

		if err := store.RemoveMembership(ctx, q, tenB, ids[1]); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, q, tenB, ids[1]); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("twice: %v", err)
		}
	})
}

func TestListMembersPagesByKeyset(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 7)
		base := time.Now().Add(-time.Hour)
		for i, id := range ids {
			role := "member"
			if i%3 == 0 {
				role = "admin"
			}
			err := st.Tx(ctx, func(q store.Q) error {
				// Two people join at the same moment: the id breaks the tie.
				_, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tenB, User: id, Role: role, Via: "invite", Now: base.Add(time.Duration(i/2) * time.Minute)})
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, sort := range []string{store.MembersByJoined, store.MembersByName} {
			var got []string
			var after *store.MemberCursor
			for pages := 0; pages < 10; pages++ {
				page, next, err := store.ListTenantMembers(ctx, st.Q(), tenB, store.MemberQuery{Sort: sort, After: after, Limit: 3})
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range page {
					got = append(got, m.UserID)
				}
				if next == nil {
					break
				}
				after = next
			}
			if fmt.Sprint(got) != fmt.Sprint(ids) {
				t.Fatalf("%s: %v want %v", sort, got, ids)
			}
		}
		page, next, err := store.ListTenantMembers(ctx, st.Q(), tenB, store.MemberQuery{Sort: store.MembersByJoined, Role: "admin", Limit: 10})
		if err != nil || next != nil || len(page) != 3 {
			t.Fatalf("admins: %d %v %v", len(page), next, err)
		}
	})
}

// An account made in a tenant by the service holds a membership; a tenant's
// people are the ones the cap counts.
func TestMembershipQuotaHoldsUnderConcurrency(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 50)
		cap := int64(10)
		var added, refused atomic.Int64
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := add(st, tenB, id, "member", "domain", &cap)
				switch {
				case errors.Is(err, store.ErrPeopleLimit):
					refused.Add(1)
				case err != nil:
					t.Error(err)
				case ok:
					added.Add(1)
				}
			}()
		}
		wg.Wait()
		if added.Load() != 10 || refused.Load() != 40 {
			t.Fatalf("added %d, refused %d", added.Load(), refused.Load())
		}
		if n := count(t, st, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ?`, tenB); n != 10 {
			t.Fatalf("%d rows", n)
		}
		// A person who is in already is no new one: the cap does not refuse them.
		var in string
		if err := st.Q().QueryRow(ctx, `SELECT user_id FROM tenant_members WHERE tenant_id = ? LIMIT 1`, tenB).Scan(&in); err != nil {
			t.Fatal(err)
		}
		if ok, err := add(st, tenB, in, "member", "domain", &cap); err != nil || ok {
			t.Fatalf("a member again: %v %v", ok, err)
		}
		// A suspended person is no one of the cap.
		if err := store.SetMembershipState(ctx, st.Q(), tenB, in, "suspended"); err != nil {
			t.Fatal(err)
		}
		var out string
		for _, id := range ids {
			if _, err := store.GetMembership(ctx, st.Q(), tenB, id); errors.Is(err, store.ErrNotFound) {
				out = id
				break
			}
		}
		if ok, err := add(st, tenB, out, "member", "domain", &cap); err != nil || !ok {
			t.Fatalf("one in the place of a suspended one: %v %v", ok, err)
		}
	})
}

func TestEmergencyCapIsTwoUnderConcurrency(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 8)
		for _, id := range ids[:7] {
			if _, err := add(st, tenB, id, "admin", "admin", nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := add(st, tenB, ids[7], "member", "admin", nil); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			ready(t, st, id, false)
		}
		// A member is no emergency account.
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[7], true); !errors.Is(err, store.ErrInvalidMembership) {
			t.Fatalf("a member: %v", err)
		}
		var on, full atomic.Int64
		var wg sync.WaitGroup
		for _, id := range ids[:7] {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := store.SetEmergency(ctx, st.Q(), tenB, id, true)
				switch {
				case errors.Is(err, store.ErrEmergencyLimit):
					full.Add(1)
				case err != nil:
					t.Error(err)
				default:
					on.Add(1)
				}
			}()
		}
		wg.Wait()
		if on.Load() != 2 || full.Load() != 5 {
			t.Fatalf("on %d, full %d", on.Load(), full.Load())
		}
		if n := count(t, st, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND emergency = 1`, tenB); n != 2 {
			t.Fatalf("%d emergency rows", n)
		}
		// Turning one off makes room; an emergency account that is made a member is no longer one.
		var first string
		if err := st.Q().QueryRow(ctx, `SELECT user_id FROM tenant_members WHERE tenant_id = ? AND emergency = 1 ORDER BY user_id LIMIT 1`, tenB).Scan(&first); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMembershipRole(ctx, st.Q(), tenB, first, "member", ""); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, first); m.Emergency {
			t.Fatal("a member is still an emergency account")
		}
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[6], true); err != nil && !errors.Is(err, store.ErrEmergencyLimit) {
			t.Fatal(err)
		}
	})
}

// A custom role is held only by someone who is in the tenant.
func TestRoleGrantNeedsAMembership(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		now := time.Now()
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "R1", TenantID: tenB, Scope: store.RoleScopeTenant, Name: "r", Keys: nil, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		g := store.RoleGrant{RoleID: "R1", SubjectKind: store.GrantToUser, SubjectID: ids[0], TenantID: tenB, Created: now}
		if err := store.InsertRoleGrant(ctx, st.Q(), g); !errors.Is(err, store.ErrNotMember) {
			t.Fatalf("a stranger: %v", err)
		}
		if _, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRoleGrant(ctx, st.Q(), g); err != nil {
			t.Fatal(err)
		}
		// The tenant of the role counts when the grant names none.
		g2 := store.RoleGrant{RoleID: "R1", SubjectKind: store.GrantToUser, SubjectID: ids[1], Created: now}
		if err := store.InsertRoleGrant(ctx, st.Q(), g2); !errors.Is(err, store.ErrNotMember) {
			t.Fatalf("a stranger by the role's tenant: %v", err)
		}
		// Leaving takes the grants along.
		if err := store.RemoveMembership(ctx, st.Q(), tenB, ids[0]); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM role_grants WHERE subject_id = ?`, ids[0]); n != 0 {
			t.Fatalf("%d grants outlived the membership", n)
		}
	})
}

// The role and name of a person stay as the membership has them while the
// account columns are still written (the dual write).
func TestAccountColumnsAndMembershipStayTogether(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenB, Slug: "acme", Name: "Acme", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error {
			if err := storetest.InsertUserIn(ctx, q, store.User{ID: "Ux", Username: "ux", Name: "Ux", Role: "member", Created: now}, tenB); err != nil {
				return err
			}
			_, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tenB, User: "Ux", Role: "member", Via: "invite", Now: now})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMembershipRole(ctx, st.Q(), tenB, "Ux", "admin", ""); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, "Ux"); m.Role != "admin" || m.RoleSource != "" {
			t.Fatalf("%+v", m)
		}
		if err := store.SetRoleFromIdP(ctx, st.Q(), tenB, "Ux", "admin", "", "member", "idp:P:admin"); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, "Ux"); m.Role != "member" || m.RoleSource != "idp:P:admin" {
			t.Fatalf("%+v", m)
		}
		if err := store.UpdateProfile(ctx, st.Q(), "Ux", "Zed Quinn", "", false, time.Now()); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, "Ux"); m.NameKey != store.FoldName("Zed Quinn") {
			t.Fatalf("%+v", m)
		}
		if bad, err := store.MembershipMismatches(ctx, st.Q()); err != nil || len(bad) != 0 {
			t.Fatalf("%v %v", bad, err)
		}
	})
}

// A purged person keeps no name anywhere: the copy of it in their memberships
// is blanked with the account's.
func TestPurgeBlanksTheNameCopiedIntoMemberships(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 1)
		if _, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET deleted_at = ?, recycle_item = 'R1' WHERE id = ?`, time.Now().UnixMilli(), ids[0]); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, ids[0], "R1", time.Now()) }); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ? AND name_key <> ''`, ids[0]); n != 0 {
			t.Fatalf("%d memberships keep the name", n)
		}
	})
}

// A grant in a space is held in the space's tenant: it needs a membership
// there, and leaving takes it along.
func TestSpaceGrantsNeedAndFollowTheMembership(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		now := time.Now()
		if err := store.InsertSpace(ctx, st.Q(), tenB, "SP1", "Space", "", "", now); err != nil {
			t.Fatal(err)
		}
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "RS", Scope: store.RoleScopeSpace, Name: "rs", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		g := store.RoleGrant{RoleID: "RS", SubjectKind: store.GrantToUser, SubjectID: ids[0], SpaceID: "SP1", Created: now}
		if err := store.InsertRoleGrant(ctx, st.Q(), g); !errors.Is(err, store.ErrNotMember) {
			t.Fatalf("a stranger in the space: %v", err)
		}
		if _, err := add(st, tenB, ids[0], "member", "invite", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRoleGrant(ctx, st.Q(), g); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, st.Q(), tenB, ids[0]); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM role_grants WHERE subject_id = ?`, ids[0]); n != 0 {
			t.Fatalf("%d space grants outlived the membership", n)
		}
	})
}

// A grant written while the membership is removed never outlives it.
func TestGrantAndRemovalAtTheSameTimeLeaveNoOrphan(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const n = 20
		ids := orgWithPeople(t, st, tenB, n)
		now := time.Now()
		if err := st.InsertRole(ctx, st.Q(), store.Role{ID: "R1", TenantID: tenB, Scope: store.RoleScopeTenant, Name: "r", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(2)
			go func() {
				defer wg.Done()
				err := store.InsertRoleGrant(ctx, st.Q(), store.RoleGrant{RoleID: "R1", SubjectKind: store.GrantToUser, SubjectID: id, TenantID: tenB, Created: now})
				if err != nil && !errors.Is(err, store.ErrNotMember) {
					t.Error(err)
				}
			}()
			go func() {
				defer wg.Done()
				if err := store.RemoveMembership(ctx, st.Q(), tenB, id); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if k := count(t, st, `SELECT COUNT(*) FROM role_grants g WHERE NOT EXISTS (SELECT 1 FROM tenant_members m WHERE m.tenant_id = g.tenant_id AND m.user_id = g.subject_id)`); k != 0 {
			t.Fatalf("%d grants without a membership", k)
		}
	})
}

// Two administrators of a tenant who demote, suspend or remove each other at
// the same time leave it one: the last-administrator check is counted in the
// transaction of the write, under the tenant's lock.
func TestAdministratorsChangingEachOtherAtOnceLeaveOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		x, y := ids[0], ids[1]
		member, suspended := "member", store.MemberSuspended
		changes := map[string]func(user string) error{
			"demote": func(user string) error {
				return store.ChangeMembership(ctx, st.Q(), tenB, user, store.MembershipChange{Role: &member, KeepAdmin: true})
			},
			"suspend": func(user string) error {
				return store.ChangeMembership(ctx, st.Q(), tenB, user, store.MembershipChange{State: &suspended, KeepAdmin: true})
			},
			"remove": func(user string) error {
				return store.RemoveMembershipKeeping(ctx, st.Q(), tenB, user, true)
			},
		}
		for name, change := range changes {
			for round := 0; round < 5; round++ {
				for _, id := range []string{x, y} {
					if err := st.Tx(ctx, func(q store.Q) error { return store.RemoveMembership(ctx, q, tenB, id) }); err != nil && !errors.Is(err, store.ErrNotFound) {
						t.Fatal(err)
					}
					if _, err := add(st, tenB, id, "admin", "invite", nil); err != nil {
						t.Fatal(err)
					}
				}
				var wg sync.WaitGroup
				errs := make([]error, 2)
				for i, id := range []string{x, y} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						errs[i] = change(id)
					}()
				}
				wg.Wait()
				refused := 0
				for _, err := range errs {
					switch {
					case errors.Is(err, store.ErrLastAdmin):
						refused++
					case err != nil:
						t.Fatalf("%s: %v", name, err)
					}
				}
				if _, total, err := store.TenantAdmins(ctx, st.Q(), store.InTenant(tenB), 5); err != nil || total != 1 || refused != 1 {
					t.Fatalf("%s round %d: %d administrators left, %d refused, %v", name, round, total, refused, err)
				}
			}
		}
	})
}

// A person who left an organisation is put back only by their own act (an
// invitation they accept, a request they made): the automatic ways in (a
// domain's automatic join, an organisation's single sign-on) are refused while
// join_declined says they left, and leave the row as it is.
func TestAutomaticWaysInNeverPutBackAPersonWhoLeft(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		if _, err := add(st, tenB, ids[1], "admin", store.ViaCreated, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := add(st, tenB, ids[0], "member", store.ViaInvite, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RemoveMembershipFull(ctx, st.Q(), tenB, ids[0], true, time.Now()); err != nil {
			t.Fatal(err)
		}
		for _, via := range []string{store.ViaSSO, store.ViaDomain} {
			var ok bool
			err := st.Tx(ctx, func(q store.Q) error {
				var err error
				ok, err = store.AddMembership(ctx, q, store.NewMembership{Tenant: tenB, User: ids[0], Role: "member", Via: via, Now: time.Now(), Automatic: true})
				return err
			})
			if !errors.Is(err, store.ErrJoinDeclined) || ok {
				t.Fatalf("%s: %v %v", via, ok, err)
			}
			if n := count(t, st, `SELECT COUNT(*) FROM join_declined WHERE user_id = ? AND tenant_id = ?`, ids[0], tenB); n != 1 {
				t.Fatalf("%s: the row went (%d)", via, n)
			}
			if _, err := store.GetMembership(ctx, st.Q(), tenB, ids[0]); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: a membership: %v", via, err)
			}
		}
		// Their own act is how they come back (asking, even where the domain joins
		// at once), and it ends the row.
		if ok, err := add(st, tenB, ids[0], "member", store.ViaDomain, nil); err != nil || !ok {
			t.Fatalf("request: %v %v", ok, err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM join_declined WHERE user_id = ?`, ids[0]); n != 0 {
			t.Fatalf("the row stays: %d", n)
		}
	})
}
