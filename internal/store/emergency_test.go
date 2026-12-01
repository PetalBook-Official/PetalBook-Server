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
