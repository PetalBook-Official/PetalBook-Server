package store_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The rows of the hosts an organisation proves and of the tickets that carry a
// session to another host (5.14).

func mkHostTenant(t *testing.T, st *store.Store, id, slug string) {
	t.Helper()
	if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: slug, Name: slug, Created: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyOneTenantHoldsAHostVerifiedEvenWhenTheyRace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkHostTenant(t, st, "TENANT0001", "acme")
		mkHostTenant(t, st, "TENANT0002", "beta")
		now := time.Now().UTC().Truncate(time.Millisecond)
		for _, ten := range []string{"TENANT0001", "TENANT0002"} {
			if err := store.InsertHost(ctx, st.Q(), store.HostRow{TenantID: ten, Host: "docs.example", CodeHash: "h", CodeExpires: now.Add(time.Hour), Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertHost(ctx, st.Q(), store.HostRow{TenantID: "TENANT0001", Host: "docs.example", Created: now, Updated: now}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("a claim twice: %v", err)
		}
		var wg sync.WaitGroup
		res := make([]error, 2)
		ok := make([]bool, 2)
		for i, ten := range []string{"TENANT0001", "TENANT0002"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok[i], res[i] = store.VerifyHost(ctx, st.Q(), ten, "docs.example", "{}", now, now.Add(24*time.Hour))
			}()
		}
		wg.Wait()
		won := 0
		for i := range res {
			switch {
			case res[i] == nil && ok[i]:
				won++
			case res[i] == nil, errors.Is(res[i], store.ErrHostClaimed):
			default:
				t.Fatalf("racer %d: %v", i, res[i])
			}
		}
		if won != 1 {
			t.Fatalf("%d tenants verified the host", won)
		}
		h, err := store.VerifiedHostHolder(ctx, st.Q(), "docs.example")
		if err != nil || !h.Verified() {
			t.Fatalf("%+v %v", h, err)
		}
		if _, err := store.VerifiedHostHolder(ctx, st.Q(), "nobody.example"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestAHandoffTicketIsUsedOnceForItsHostBeforeItEnds(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "alice", "member")
		now := time.Now().UTC().Truncate(time.Millisecond)
		if err := store.InsertSession(ctx, st.Q(), store.Session{ID: "S1", UserID: "U1", Created: now, LastUsed: now}); err != nil {
			t.Fatal(err)
		}
		put := func(id, host string, ttl time.Duration) {
			t.Helper()
			if err := store.InsertHandoff(ctx, st.Q(), id, "S1", host, now, now.Add(ttl)); err != nil {
				t.Fatal(err)
			}
		}
		put("T-ok", "a.example", time.Minute)
		if sid, err := store.TakeHandoff(ctx, st.Q(), "T-ok", "a.example", now); err != nil || sid != "S1" {
			t.Fatalf("%q %v", sid, err)
		}
		if _, err := store.TakeHandoff(ctx, st.Q(), "T-ok", "a.example", now); !errors.Is(err, store.ErrHandoffGone) {
			t.Fatalf("twice: %v", err)
		}
		put("T-host", "a.example", time.Minute)
		if _, err := store.TakeHandoff(ctx, st.Q(), "T-host", "b.example", now); !errors.Is(err, store.ErrHandoffGone) {
			t.Fatalf("another host: %v", err)
		}
		if _, err := store.TakeHandoff(ctx, st.Q(), "T-host", "a.example", now); !errors.Is(err, store.ErrHandoffGone) {
			t.Fatalf("spent by the wrong host: %v", err)
		}
		put("T-late", "a.example", time.Minute)
		if _, err := store.TakeHandoff(ctx, st.Q(), "T-late", "a.example", now.Add(time.Minute)); !errors.Is(err, store.ErrHandoffGone) {
			t.Fatalf("at its end: %v", err)
		}
		// A ticket goes with its session, and the expired ones are swept by the next.
		put("T-gone", "a.example", time.Minute)
		put("T-old", "a.example", time.Second)
		if err := store.InsertHandoff(ctx, st.Q(), "T-new", "S1", "a.example", now.Add(time.Hour), now.Add(time.Hour+time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM session_handoffs WHERE id = 'T-old'`); n != 0 {
			t.Fatalf("an expired ticket is swept: %d", n)
		}
		if err := store.DeleteSession(ctx, st.Q(), "S1"); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM session_handoffs`); n != 0 {
			t.Fatalf("the tickets of a session that ended: %d", n)
		}
	})
}
