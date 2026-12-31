package store_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestInviteMailsOfAnAddressAreCounted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx, q := context.Background(), st.Q()
		now := time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC)
		count := func(hash string, at time.Time, want bool) {
			t.Helper()
			if ok, err := store.CountInviteMail(ctx, q, hash, at, 2); err != nil || ok != want {
				t.Fatalf("%s: %v %v, want %v", hash, ok, err, want)
			}
		}
		refused := func(want bool) {
			t.Helper()
			if got, err := store.InviteMailRefused(ctx, q, "a"); err != nil || got != want {
				t.Fatalf("refused %v %v, want %v", got, err, want)
			}
		}
		refused(false)
		count("a", now, true)
		count("a", now, true)
		count("a", now, false)
		count("a", now, false)
		count("b", now, true)
		count("a", now.Add(2*time.Hour), true) // the next day
		// A refusal holds, also past the sweep, and undoing it gives no mail of the day back.
		for range 2 {
			if err := store.RefuseInviteMail(ctx, q, "a", true, now); err != nil {
				t.Fatal(err)
			}
		}
		refused(true)
		count("a", now.Add(48*time.Hour), false)
		if err := store.RefuseInviteMail(ctx, q, "c", true, now); err != nil { // one never mailed
			t.Fatal(err)
		}
		count("c", now, false)
		if err := store.SweepInvitedAddresses(ctx, q, now.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		n := func() (n int) {
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM invited_addresses`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n() != 3 {
			t.Fatalf("%d rows, want 3", n())
		}
		if err := store.SweepInvitedAddresses(ctx, q, now.Add(5*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n() != 2 {
			t.Fatalf("%d rows, want the 2 refusals", n())
		}
		if err := store.RefuseInviteMail(ctx, q, "a", false, now); err != nil {
			t.Fatal(err)
		}
		refused(false)
		count("a", now.Add(2*time.Hour), true)
		count("a", now.Add(2*time.Hour), false)
	})
}
