package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// homeLive is what the home's counter stands for, counted the slow way: the live
// accounts with no active membership of an organisation.
func homeLive(t *testing.T, st *store.Store) int {
	t.Helper()
	return count(t, st, `SELECT COUNT(*) FROM users u WHERE u.deleted_at IS NULL AND NOT EXISTS
		(SELECT 1 FROM tenant_members m WHERE m.user_id = u.id AND m.tenant_id <> ? AND m.state = 'active')`, store.DefaultTenantID)
}

// orgLive is an organisation's people the slow way: its active memberships of
// live accounts.
func orgLive(t *testing.T, st *store.Store, tenant string) int {
	t.Helper()
	return count(t, st, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL WHERE m.tenant_id = ? AND m.state = 'active'`, tenant)
}

// peopleAre checks every counter against the slow count, and the recount for
// drift.
func peopleAre(t *testing.T, st *store.Store, step string, tenants ...string) {
	t.Helper()
	got, err := store.CountHomePeople(ctx, st.Q())
	if err != nil {
		t.Fatal(err)
	}
	if want := homeLive(t, st); got != int64(want) {
		t.Fatalf("%s: the home counts %d, the accounts of no organisation are %d", step, got, want)
	}
	for _, tn := range tenants {
		if u := mustUsage(t, st, store.UsageTenant, tn); u.People != int64(orgLive(t, st, tn)) {
			t.Fatalf("%s: %s counts %d people, its active members are %d", step, tn, u.People, orgLive(t, st, tn))
		}
	}
	consistent(t, st)
}

// The home's counter and every organisation's people stay exact as accounts are
// made and people move between having no organisation, one, and several.
func TestHomePeopleCounterFollowsMembershipChanges(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 4)
		now := time.Now()
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenA, Slug: "org-a", Name: "Org A", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "four accounts", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 4 {
			t.Fatalf("home %d", n)
		}
		p := ids[0]
		if ok, err := add(st, tenB, p, "member", "admin", nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
		peopleAre(t, st, "joined B", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 3 {
			t.Fatalf("home %d after joining an organisation", n)
		}
		if ok, err := add(st, tenA, p, "member", "admin", nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
		peopleAre(t, st, "joined A as well", tenA, tenB)
		// Leaving one of two does not bring them back to the home.
		if err := store.RemoveMembership(ctx, st.Q(), tenA, p); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "left A", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 3 {
			t.Fatalf("home %d", n)
		}
		// A suspended membership is no one of the organisation, and the person is
		// back in the home when it was their only one.
		if err := store.SetMembershipState(ctx, st.Q(), tenB, p, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "suspended in B", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 4 {
			t.Fatalf("home %d with the only membership suspended", n)
		}
		// Suspending twice, and lifting it, change it once.
		if err := store.SetMembershipState(ctx, st.Q(), tenB, p, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "suspended again", tenA, tenB)
		active := store.MemberActive
		if err := store.ChangeMembership(ctx, st.Q(), tenB, p, store.MembershipChange{State: &active}); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "active again", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 3 {
			t.Fatalf("home %d", n)
		}
		// Removing a suspended membership, and the last one.
		if err := store.SetMembershipState(ctx, st.Q(), tenB, p, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveMembership(ctx, st.Q(), tenB, p); err != nil {
			t.Fatal(err)
		}
		peopleAre(t, st, "removed while suspended", tenA, tenB)
		if err := store.RemoveMembership(ctx, st.Q(), tenB, p); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("removing twice: %v", err)
		}
		peopleAre(t, st, "removed twice", tenA, tenB)
		// The site's whole is the home's together with those in an organisation.
		if _, err := add(st, tenB, ids[1], "member", "admin", nil); err != nil {
			t.Fatal(err)
		}
		sum, err := store.GetStorageSummary(ctx, st.Q(), store.AllTenants())
		if err != nil || sum.People != 4 {
			t.Fatalf("the site has %d people, want 4: %v", sum.People, err)
		}
		peopleAre(t, st, "end", tenA, tenB)
	})
}

// The recount puts a drifted counter right, at start and every hour.
func TestRecountCorrectsTheHomeCounter(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 5)
		if _, err := add(st, tenB, ids[0], "member", "admin", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE usage SET people = 999, org_people = 7 WHERE kind = 'tenant' AND id = ?`, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		if n, err := st.RecountUsage(ctx); err != nil || n == 0 {
			t.Fatalf("corrected %d: %v", n, err)
		}
		peopleAre(t, st, "recounted", tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 4 {
			t.Fatalf("home %d", n)
		}
	})
}

// signUps makes tries accounts at once against the home's cap (the people of
// the home, counted after the account is) and reports how many were admitted.
func signUps(t *testing.T, st *store.Store, tries, cap int, extra func(*sync.WaitGroup)) (made, refused int64) {
	t.Helper()
	now := time.Now()
	var m, r atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < tries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := st.Tx(ctx, func(q store.Q) error {
				if err := store.InsertUser(ctx, q, store.User{ID: fmt.Sprintf("N%03d", i), Username: fmt.Sprintf("new%d", i), Name: "New", Role: "member", Created: now}); err != nil {
					return err
				}
				n, err := store.CountHomePeople(ctx, q)
				if err != nil {
					return err
				}
				if n > int64(cap) {
					return store.ErrPeopleLimit
				}
				return nil
			})
			switch {
			case errors.Is(err, store.ErrPeopleLimit):
				r.Add(1)
			case err != nil:
				t.Error(err)
			default:
				m.Add(1)
			}
		}()
	}
	if extra != nil {
		extra(&wg)
	}
	wg.Wait()
	return m.Load(), r.Load()
}

// Accounts made at once against the home's cap admit exactly the cap, counting
// only the accounts in no organisation.
func TestHomeCapAdmitsExactlyTheCapUnderConcurrentSignUps(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 6)
		// Six accounts exist; three of them are in the organisation, so the home
		// has three, and a cap of ten leaves room for seven.
		for _, id := range ids[:3] {
			if _, err := add(st, tenB, id, "member", "admin", nil); err != nil {
				t.Fatal(err)
			}
		}
		made, refused := signUps(t, st, 40, 10, nil)
		if made != 7 || refused != 33 {
			t.Fatalf("made %d, refused %d, want 7 and 33", made, refused)
		}
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 10 {
			t.Fatalf("home %d", n)
		}
		peopleAre(t, st, "after the sign-ups", tenB)
	})
}

// People moving between the home and an organisation while accounts are made
// neither deadlock nor drift the counter.
func TestHomeCounterIsExactWhileSignUpsAndMovesRace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 6)
		made, refused := signUps(t, st, 30, 1000, func(wg *sync.WaitGroup) {
			for _, id := range ids[:4] {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for k := 0; k < 4; k++ {
						if _, err := add(st, tenB, id, "member", "admin", nil); err != nil {
							t.Error(err)
							return
						}
						if err := store.SetMembershipState(ctx, st.Q(), tenB, id, store.MemberSuspended); err != nil {
							t.Error(err)
							return
						}
						if err := store.RemoveMembership(ctx, st.Q(), tenB, id); err != nil {
							t.Error(err)
							return
						}
					}
				}()
			}
		})
		if made != 30 || refused != 0 {
			t.Fatalf("made %d, refused %d", made, refused)
		}
		peopleAre(t, st, "after the race", tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 36 {
			t.Fatalf("home %d", n)
		}
	})
}

// An organisation's people are its active members, as the members list shows
// them: a suspended one is listed and not counted.
func TestOrganisationPeopleMatchTheMembersList(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 6)
		for _, id := range ids {
			if _, err := add(st, tenB, id, "member", "admin", nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range ids[:2] {
			if err := store.SetMembershipState(ctx, st.Q(), tenB, id, store.MemberSuspended); err != nil {
				t.Fatal(err)
			}
		}
		page, _, err := store.ListTenantMembers(ctx, st.Q(), tenB, store.MemberQuery{Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		active := 0
		for _, m := range page {
			if m.State == store.MemberActive {
				active++
			}
		}
		if len(page) != 6 || active != 4 {
			t.Fatalf("the list has %d members, %d active", len(page), active)
		}
		if u := mustUsage(t, st, store.UsageTenant, tenB); u.People != int64(active) {
			t.Fatalf("the tenant counts %d people, the list has %d active", u.People, active)
		}
		peopleAre(t, st, "list", tenB)
	})
}

// A dual member's usage is charged to the tenant of the space, and a space's
// owner leaving the organisation takes their row of it away once nothing counts
// on it.
func TestUsageIsChargedToTheSpacesTenantForADualMember(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		// Ua is in tenA; give them tenB as well, and an owned space in each.
		if _, err := add(st, tenB, "Ua", "member", "admin", nil); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, st.Q(), tenA, "Sa2", "Second", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		for _, sp := range []string{"Sa", "Sa2", "Sb"} {
			if err := store.AddMember(ctx, st.Q(), sp, "Ua", "owner", now); err != nil {
				t.Fatal(err)
			}
		}
		measure(t, st, "Sa", 100, 1)
		measure(t, st, "Sa2", 200, 2)
		measure(t, st, "Sb", 4000, 40)
		inA, _ := store.GetUserUsage(ctx, st.Q(), tenA, "Ua")
		inB, _ := store.GetUserUsage(ctx, st.Q(), tenB, "Ua")
		home, _ := store.GetUserUsage(ctx, st.Q(), store.DefaultTenantID, "Ua")
		if inA.Spaces != 2 || inA.Bytes != 300 || inA.Pages != 3 {
			t.Fatalf("in A: %+v", inA)
		}
		if inB.Spaces != 1 || inB.Bytes != 4000 || inB.Pages != 40 {
			t.Fatalf("in B: %+v", inB)
		}
		if home.Spaces != 0 || home.Bytes != 0 {
			t.Fatalf("the home was charged: %+v", home)
		}
		// Each tenant's own total is its spaces' alone.
		if u := mustUsage(t, st, store.UsageTenant, tenA); u.Bytes != 300 {
			t.Fatalf("A: %+v", u)
		}
		if u := mustUsage(t, st, store.UsageTenant, tenB); u.Bytes != 4000 {
			t.Fatalf("B: %+v", u)
		}
		// A's list shows the person with what they hold in A.
		list, _, err := store.ListUserUsage(ctx, st.Q(), store.InTenant(tenA), store.UsageFilter{Limit: 10})
		if err != nil || len(list) != 1 || list[0].ID != "Ua" || list[0].Bytes != 300 || list[0].TenantID != tenA {
			t.Fatalf("A's list: %+v %v", list, err)
		}
		list, _, err = store.ListUserUsage(ctx, st.Q(), store.InTenant(tenB), store.UsageFilter{Limit: 10})
		if err != nil || len(list) == 0 || list[0].ID != "Ua" || list[0].Bytes != 4000 {
			t.Fatalf("B's list: %+v %v", list, err)
		}
		// Dormant is the person's, once, whichever tenant: writing in one clears
		// it in every place they are counted.
		if err := st.NoteWrite(ctx, "Ua", now); err != nil {
			t.Fatal(err)
		}
		for _, tn := range []string{tenA, tenB} {
			if u := count(t, st, `SELECT dormant FROM usage WHERE kind = 'user' AND id = 'Ua' AND tenant_id = ?`, tn); u != 0 {
				t.Fatalf("dormant still set in %s", tn)
			}
		}
		// tenA holds only Ua, who is not dormant now; tenB holds Ub (dormant) too.
		if d := count(t, st, `SELECT dormant FROM usage WHERE kind = 'tenant' AND id = ?`, tenA); d != 0 {
			t.Fatalf("%s counts %d dormant people", tenA, d)
		}
		if d := count(t, st, `SELECT dormant FROM usage WHERE kind = 'tenant' AND id = ?`, tenB); d != 1 {
			t.Fatalf("%s counts %d dormant people, want Ub alone", tenB, d)
		}
		consistent(t, st)
	})
}

// A person in two organisations, taken out of both at once, is back among the
// home's people exactly once.
func TestRemovingFromTwoOrganisationsAtOnceCountsThePersonInTheHome(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 30)
		now := time.Now()
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenA, Slug: "org-a", Name: "Org A", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			for _, tn := range []string{tenA, tenB} {
				if _, err := add(st, tn, id, "member", "admin", nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		peopleAre(t, st, "all in two", tenA, tenB)
		var wg sync.WaitGroup
		for _, id := range ids {
			for _, tn := range []string{tenA, tenB} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := store.RemoveMembership(ctx, st.Q(), tn, id); err != nil {
						t.Error(err)
					}
				}()
			}
		}
		wg.Wait()
		peopleAre(t, st, "removed from both", tenA, tenB)
		if n, _ := store.CountHomePeople(ctx, st.Q()); n != 30 {
			t.Fatalf("home %d, want 30", n)
		}
	})
}

// A recount that corrects a person's remote spaces corrects their dormant flag,
// and what the tenants count of it, once.
func TestRecountCorrectsRemoteAndDormantOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		if err := store.AddMember(ctx, st.Q(), "Sa", "Ua", "owner", now); err != nil {
			t.Fatal(err)
		}
		measure(t, st, "Sa", 10, 1)
		putRemote(t, st, "Sa", "ok")
		consistent(t, st)
		// The counters drift: the person's remote spaces and dormant flag, and what
		// their tenant counts of it.
		if _, err := st.Q().Exec(ctx, `UPDATE usage SET remote_spaces = 0, dormant = 1 WHERE kind = 'user' AND id = 'Ua'`); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE usage SET dormant = dormant + 1, remote_spaces = 0 WHERE kind = 'tenant' AND id = ?`, tenA); err != nil {
			t.Fatal(err)
		}
		if n, err := st.RecountUsage(ctx); err != nil || n == 0 {
			t.Fatalf("corrected %d: %v", n, err)
		}
		for _, tn := range []string{store.DefaultTenantID, tenA} {
			if d := count(t, st, `SELECT dormant FROM usage WHERE kind = 'user' AND id = 'Ua' AND tenant_id = ?`, tn); d != 0 {
				t.Fatalf("Ua's dormant in %s is %d, want 0", tn, d)
			}
		}
		if d := count(t, st, `SELECT dormant FROM usage WHERE kind = 'tenant' AND id = ?`, tenA); d != 0 {
			t.Fatalf("%s counts %d dormant", tenA, d)
		}
		if d := count(t, st, `SELECT dormant + org_dormant FROM usage WHERE kind = 'tenant' AND id = ?`, store.DefaultTenantID); d != 1 {
			t.Fatalf("the site counts %d dormant, want Ub alone", d)
		}
		consistent(t, st)
	})
}

// A site administrator's list finds a person over a limit in any organisation,
// pages through every row once, and shows the rows that hold something beside
// the home's.
func TestSiteUsageListFindsRowsOverInAnyOrganisation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		if err := store.AddMember(ctx, st.Q(), "Sa", "Ua", "owner", now); err != nil {
			t.Fatal(err)
		}
		measure(t, st, "Sa", 100, 1)
		if _, err := store.SetUsageMarks(ctx, st.Q(), store.UsageUser, "Ua", tenA, []string{"bytes"}, nil); err != nil {
			t.Fatal(err)
		}
		over, _, err := store.ListUserUsage(ctx, st.Q(), store.AllTenants(), store.UsageFilter{OverOnly: true, Limit: 10})
		if err != nil || len(over) != 1 || over[0].ID != "Ua" || over[0].TenantID != tenA || over[0].Bytes != 100 {
			t.Fatalf("%+v %v", over, err)
		}
		// By pages of one: each row once, the row with bytes first.
		var got []string
		cursor := ""
		for {
			page, next, err := store.ListUserUsage(ctx, st.Q(), store.AllTenants(), store.UsageFilter{After: cursor, Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page {
				got = append(got, e.ID+"@"+e.TenantID)
			}
			if next == "" {
				break
			}
			cursor = next
		}
		want := "Ua@" + tenA + ",Ua@" + store.DefaultTenantID + ",Ub@" + store.DefaultTenantID
		if strings.Join(got, ",") != want {
			t.Fatalf("%v, want %s", got, want)
		}
	})
}
