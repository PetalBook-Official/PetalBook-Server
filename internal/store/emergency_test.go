package store_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// ready gives a person what an emergency account has: a password and a passkey
// that presents (unpresented: one added without presenting another).
func ready(t *testing.T, st *store.Store, id string, unpresented bool) {
	t.Helper()
	now := time.Now()
	if err := store.SetPasswordHash(ctx, st.Q(), id, "hash", now); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertPasskey(ctx, st.Q(), store.PasskeyRow{ID: "K" + id, UserID: id, CredentialID: "cred-" + id, Credential: "{}", Name: "key", RPID: "localhost", Unpresented: unpresented, Created: now}); err != nil {
		t.Fatal(err)
	}
}

// ssoOnlyStored stores the organisation's signin.ssoOnly as its administrators write it.
func ssoOnlyStored(t *testing.T, st *store.Store, tenant string) {
	t.Helper()
	if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: store.LayeredTenant, LayerID: tenant, Key: "signin.ssoOnly", Source: store.SourceManual, Value: "true", Updated: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func admins(t *testing.T, st *store.Store, tenant string, n int) []string {
	t.Helper()
	ids := orgWithPeople(t, st, tenant, n)
	for _, id := range ids {
		if _, err := add(st, tenant, id, "admin", "admin", nil); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// An emergency account has a password and a passkey that presents, is an active
// administrator, and the organisation has two at most.
func TestAnEmergencyAccountIsReadyAndAnAdministrator(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := admins(t, st, tenB, 4)
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[0], true); !errors.Is(err, store.ErrEmergencyNotReady) {
			t.Fatalf("no password, no passkey: %v", err)
		}
		if err := store.SetPasswordHash(ctx, st.Q(), ids[0], "hash", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[0], true); !errors.Is(err, store.ErrEmergencyNotReady) {
			t.Fatalf("a password only: %v", err)
		}
		ready(t, st, ids[1], true)
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[1], true); !errors.Is(err, store.ErrEmergencyNotReady) {
			t.Fatalf("a passkey that was added without presenting one gives no emergency entry: %v", err)
		}
		for _, id := range ids[2:] {
			ready(t, st, id, false)
		}
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[2], true); err != nil {
			t.Fatal(err)
		}
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[3], true); err != nil {
			t.Fatal(err)
		}
		// A third is refused (a ready one, so it is the limit that speaks).
		extra := orgWithPeople2(t, st, "Ux", tenB, "admin")
		ready(t, st, extra, false)
		if err := store.SetEmergency(ctx, st.Q(), tenB, extra, true); !errors.Is(err, store.ErrEmergencyLimit) {
			t.Fatalf("a third: %v", err)
		}
		// A member is no emergency account, and a suspended administrator is none.
		m := orgWithPeople2(t, st, "Um", tenB, "member")
		ready(t, st, m, false)
		if err := store.SetEmergency(ctx, st.Q(), tenB, m, true); !errors.Is(err, store.ErrInvalidMembership) {
			t.Fatalf("a member: %v", err)
		}
		if ok, _ := store.EmergencyReady(ctx, st.Q(), ids[2]); !ok {
			t.Fatal("not ready")
		}
	})
}

// A person added to the organisation by id with the role.
func orgWithPeople2(t *testing.T, st *store.Store, id, tenant, role string) string {
	t.Helper()
	if err := store.InsertUser(ctx, st.Q(), store.User{ID: id, Username: "u" + id, Name: "Person " + id, Role: "member", Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := add(st, tenant, id, role, "admin", nil); err != nil {
		t.Fatal(err)
	}
	return id
}

// While the organisation's ssoOnly is stored, the last emergency account is
// kept whatever takes it out of use: releasing it, demoting, suspending,
// removing; before ssoOnly, and with a second one, each is allowed. Turning
// ssoOnly on needs one.
func TestTheLastEmergencyAccountStaysWhileSSOOnlyHolds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := admins(t, st, tenB, 3)
		for _, id := range ids {
			ready(t, st, id, false)
		}
		if err := store.RequireEmergency(ctx, st.Q(), tenB); !errors.Is(err, store.ErrEmergencyRequired) {
			t.Fatalf("none yet: %v", err)
		}
		for _, id := range ids[:2] {
			if err := store.SetEmergency(ctx, st.Q(), tenB, id, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RequireEmergency(ctx, st.Q(), tenB); err != nil {
			t.Fatal(err)
		}
		ssoOnlyStored(t, st, tenB)
		// Two: one may go, by each way.
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[0], false); err != nil {
			t.Fatal(err)
		}
		last := ids[1]
		if err := store.SetEmergency(ctx, st.Q(), tenB, last, false); !errors.Is(err, store.ErrLastEmergency) {
			t.Fatalf("releasing the last: %v", err)
		}
		demote, suspend := "member", store.MemberSuspended
		if err := store.ChangeMembership(ctx, st.Q(), tenB, last, store.MembershipChange{Role: &demote}); !errors.Is(err, store.ErrLastEmergency) {
			t.Fatalf("demoting the last: %v", err)
		}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, last, store.MembershipChange{State: &suspend}); !errors.Is(err, store.ErrLastEmergency) {
			t.Fatalf("suspending the last: %v", err)
		}
		if _, err := store.RemoveMembershipFull(ctx, st.Q(), tenB, last, false, time.Now()); !errors.Is(err, store.ErrLastEmergency) {
			t.Fatalf("removing the last: %v", err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, last); !m.Emergency || m.Role != "admin" || m.State != store.MemberActive {
			t.Fatalf("it was changed: %+v", m)
		}
		// Another is designated: the first may go now, and the flag goes with the suspension.
		if err := store.SetEmergency(ctx, st.Q(), tenB, ids[2], true); err != nil {
			t.Fatal(err)
		}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, last, store.MembershipChange{State: &suspend}); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.GetMembership(ctx, st.Q(), tenB, last); m.Emergency {
			t.Fatal("a suspended administrator is still an emergency account")
		}
	})
}

// Two administrators who release the last two emergency accounts at once, with
// ssoOnly stored, leave one; two who are demoted, suspended or removed likewise.
func TestAConcurrentReleaseOfBothEmergencyAccountsLeavesOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := admins(t, st, tenB, 2)
		for _, id := range ids {
			ready(t, st, id, false)
			if err := store.SetEmergency(ctx, st.Q(), tenB, id, true); err != nil {
				t.Fatal(err)
			}
		}
		ssoOnlyStored(t, st, tenB)
		demote := "member"
		releases := []func(id string) error{
			func(id string) error { return store.SetEmergency(ctx, st.Q(), tenB, id, false) },
			func(id string) error {
				return store.ChangeMembership(ctx, st.Q(), tenB, id, store.MembershipChange{Role: &demote})
			},
		}
		var kept, refused atomic.Int64
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch err := releases[i](id); {
				case errors.Is(err, store.ErrLastEmergency):
					refused.Add(1)
				case err != nil:
					t.Error(err)
				default:
					kept.Add(1)
				}
			}()
		}
		wg.Wait()
		if kept.Load() != 1 || refused.Load() != 1 {
			t.Fatalf("released %d, refused %d", kept.Load(), refused.Load())
		}
		if n, err := store.EmergencyCount(ctx, st.Q(), tenB); err != nil || n != 1 {
			t.Fatalf("%d emergency accounts left: %v", n, err)
		}
	})
}

// Every layer that can put the organisation's ssoOnly in effect keeps its last
// emergency account, read under the lock: the site's rule for it (undated or
// dated), billing's rule, and a rule of its plan. IsLastEmergency, which the
// plans shown to the console ask, agrees.
func TestTheLastEmergencyAccountStaysWhateverLayerHoldsSSOOnly(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for name, row := range map[string]func(st *store.Store, tenant string) store.LayeredRow{
		"site rule": func(*store.Store, string) store.LayeredRow {
			return store.LayeredRow{Layer: store.LayeredSite, LayerID: tenB, Source: store.SourceManual}
		},
		"dated rule": func(*store.Store, string) store.LayeredRow {
			return store.LayeredRow{Layer: store.LayeredSite, LayerID: tenB, Source: store.SourceManual, Starts: now.Add(-time.Hour), Ends: now.Add(time.Hour)}
		},
		"billing": func(*store.Store, string) store.LayeredRow {
			return store.LayeredRow{Layer: store.LayeredSite, LayerID: tenB, Source: store.SourceBilling}
		},
		"plan": func(st *store.Store, tenant string) store.LayeredRow {
			if err := store.InsertPlan(ctx, st.Q(), store.Plan{ID: "P1", Slug: "strict", Name: "Strict"}); err != nil {
				t.Fatal(err)
			}
			if err := store.SetTenantPlan(ctx, st.Q(), tenant, "P1"); err != nil {
				t.Fatal(err)
			}
			return store.LayeredRow{Layer: store.LayeredPlan, LayerID: "P1", Source: store.SourcePlan}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				ids := admins(t, st, tenB, 1)
				ready(t, st, ids[0], false)
				if err := store.SetEmergency(ctx, st.Q(), tenB, ids[0], true); err != nil {
					t.Fatal(err)
				}
				r := row(st, tenB)
				r.Key, r.Value, r.Updated = "signin.ssoOnly", "true", now
				if err := store.PutLayered(ctx, st.Q(), r); err != nil {
					t.Fatal(err)
				}
				m, _ := store.GetMembership(ctx, st.Q(), tenB, ids[0])
				if last, err := store.IsLastEmergency(ctx, st.Q(), tenB, m); err != nil || !last {
					t.Fatalf("the plan does not see the last one: %v %v", last, err)
				}
				if err := store.SetEmergency(ctx, st.Q(), tenB, ids[0], false); !errors.Is(err, store.ErrLastEmergency) {
					t.Fatalf("releasing the last: %v", err)
				}
				if _, err := store.RemoveMembershipFull(ctx, st.Q(), tenB, ids[0], false, now); !errors.Is(err, store.ErrLastEmergency) {
					t.Fatalf("removing the last: %v", err)
				}
			})
		})
	}
}

// The organisations a change of a plan (or of one tenant's rules) leaves with
// ssoOnly stored and no ready emergency account: one query, a capped list by
// slug and the count of all. An emergency account that is not ready does not
// cover its organisation.
func TestTheOrganisationsLeftWithoutAnEmergencyAccountAreCounted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		if err := store.InsertPlan(ctx, st.Q(), store.Plan{ID: "P1", Slug: "strict", Name: "Strict"}); err != nil {
			t.Fatal(err)
		}
		org := func(id string, plan bool) {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: "org-" + id, Name: "Org " + id, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
			if plan {
				if err := store.SetTenantPlan(ctx, st.Q(), id, "P1"); err != nil {
					t.Fatal(err)
				}
			}
		}
		org("T1", true)
		org("T2", true)
		org("T3", true)
		org("T4", true)
		org("T5", false)
		// T1 has a ready emergency account; T2 has one whose passkey was added without presenting one.
		for i, ten := range []string{"T1", "T2"} {
			id := orgWithPeople2(t, st, "E"+ten, ten, "admin")
			ready(t, st, id, false)
			if err := store.SetEmergency(ctx, st.Q(), ten, id, true); err != nil {
				t.Fatal(err)
			}
			if i == 1 {
				if _, err := st.Q().Exec(ctx, `UPDATE passkeys SET unpresented = 1 WHERE user_id = ?`, id); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: store.LayeredPlan, LayerID: "P1", Key: "signin.ssoOnly", Source: store.SourcePlan, Value: "true", Updated: now}); err != nil {
			t.Fatal(err)
		}
		got, n, err := store.SSOOnlyUncovered(ctx, st.Q(), "P1", "", 2)
		if err != nil {
			t.Fatal(err)
		}
		if n != 3 || len(got) != 2 || got[0].ID != "T2" || got[1].ID != "T3" || got[0].Slug != "org-T2" || got[0].Name != "Org T2" {
			t.Fatalf("by the plan: %d %+v", n, got)
		}
		if got, n, err := store.SSOOnlyUncovered(ctx, st.Q(), "", "T1", 20); err != nil || n != 0 || len(got) != 0 {
			t.Fatalf("T1 is covered: %d %+v %v", n, got, err)
		}
		if got, n, err := store.SSOOnlyUncovered(ctx, st.Q(), "", "T4", 20); err != nil || n != 1 || len(got) != 1 || got[0].ID != "T4" {
			t.Fatalf("T4 is not: %d %+v %v", n, got, err)
		}
		// T5 has no plan; billing's rule turns it on.
		if got, n, err := store.SSOOnlyUncovered(ctx, st.Q(), "", "T5", 20); err != nil || n != 0 || len(got) != 0 {
			t.Fatalf("T5 without a rule: %d %+v %v", n, got, err)
		}
		if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: store.LayeredSite, LayerID: "T5", Key: "signin.ssoOnly", Source: store.SourceBilling, Value: "true", Updated: now}); err != nil {
			t.Fatal(err)
		}
		if got, n, err := store.SSOOnlyUncovered(ctx, st.Q(), "", "T5", 20); err != nil || n != 1 || len(got) != 1 {
			t.Fatalf("T5 by billing: %d %+v %v", n, got, err)
		}
	})
}

// On PostgreSQL, the release of one of the last two emergency accounts that has
// checked and written but not committed holds the other's release at the
// tenant's lock, which then sees it and refuses: without the lock the second
// reads the first account as still designated and both go. Each pair of ways is
// forced into that order (the first held open until the second had its chance).
func TestAReleaseHeldOpenMakesTheOtherWaitAtTheTenantLock(t *testing.T) {
	t.Parallel()
	demote := "member"
	release := func(q store.Q, id string) error { return store.SetEmergency(ctx, q, tenB, id, false) }
	demoting := func(q store.Q, id string) error {
		return store.ChangeMembership(ctx, q, tenB, id, store.MembershipChange{Role: &demote})
	}
	for name, pair := range map[string][2]func(store.Q, string) error{
		"release, release": {release, release},
		"demote, release":  {demoting, release},
		"release, demote":  {release, demoting},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				if st.Dialect() != store.Postgres {
					t.Skip("SQLite has one writer: its transactions take turns anyway")
				}
				ids := admins(t, st, tenB, 2)
				for _, id := range ids {
					ready(t, st, id, false)
					if err := store.SetEmergency(ctx, st.Q(), tenB, id, true); err != nil {
						t.Fatal(err)
					}
				}
				ssoOnlyStored(t, st, tenB)
				held, open := make(chan struct{}), make(chan struct{})
				first := make(chan error, 1)
				go func() {
					first <- st.Tx(ctx, func(q store.Q) error {
						if err := pair[0](q, ids[0]); err != nil {
							close(held)
							return err
						}
						close(held)
						<-open
						return nil
					})
				}()
				<-held
				second := make(chan error, 1)
				go func() { second <- pair[1](st.Q(), ids[1]) }()
				select {
				case err := <-second:
					close(open)
					t.Fatalf("the second did not wait for the first (%v): %v", <-first, err)
				case <-time.After(300 * time.Millisecond):
				}
				close(open)
				if err := <-first; err != nil {
					t.Fatalf("the first: %v", err)
				}
				if err := <-second; !errors.Is(err, store.ErrLastEmergency) {
					t.Fatalf("the second: %v", err)
				}
				if n, err := store.EmergencyCount(ctx, st.Q(), tenB); err != nil || n != 1 {
					t.Fatalf("%d emergency accounts left: %v", n, err)
				}
			})
		})
	}
}
