package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestTheSignInsOfApps(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx, q := context.Background(), st.Q()
		now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		for _, u := range []string{"Ua", "Ub"} {
			if err := store.InsertUser(ctx, q, store.User{ID: u, Username: "u" + u, Role: "member", Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		add := func(id, user string, at time.Time) *store.AppDevice {
			t.Helper()
			d := &store.AppDevice{ID: id, UserID: user, Platform: "ios", OS: "ios", Name: "A phone", Created: at, SignedIn: at, LastSeen: at, RefreshHash: "h0",
				Proofs: map[string]store.Proof{store.DefaultTenantID: {Method: store.ProofPassword, At: at.UnixMilli()}}}
			if _, err := store.SignInAppDevice(ctx, q, d, ""); err != nil {
				t.Fatal(err)
			}
			return d
		}
		// Two at once for the last place: one gets it.
		for i := range store.MaxNewAppDevices - 1 {
			add("D"+string(rune('0'+i)), "Ua", now)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = store.SignInAppDevice(ctx, q, &store.AppDevice{ID: "Dx" + string(rune('0'+i)), UserID: "Ua", Platform: "ios", OS: "ios", Name: "x", Created: now, SignedIn: now, LastSeen: now, RefreshHash: "h"}, "")
			})
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), store.ErrDeviceLimit) {
			t.Fatalf("%v", errs)
		}
		// Of two refreshes at once one is stored.
		d, err := store.GetAppDevice(ctx, q, "D0")
		if err != nil || d.Proofs[store.DefaultTenantID].Method != store.ProofPassword {
			t.Fatalf("%+v %v", d, err)
		}
		won := make([]bool, 2)
		for i := range won {
			wg.Go(func() { won[i], errs[i] = store.RotateAppRefresh(ctx, q, d, "h0", "h1"+string(rune('0'+i))) })
		}
		wg.Wait()
		if won[0] == won[1] || errs[0] != nil || errs[1] != nil {
			t.Fatalf("%v %v", won, errs)
		}
		if d, _ = store.GetAppDevice(ctx, q, "D0"); d.RefreshGen != 1 || !d.Holds("h0") || d.Holds("") {
			t.Fatalf("%+v", d)
		}
		// Unused and old ones end; what ended is forgotten later, but not a removal.
		add("E1", "Ub", now)
		add("E2", "Ub", now.Add(50*24*time.Hour))
		add("E3", "Ub", now.Add(50*24*time.Hour))
		later := now.Add(91 * 24 * time.Hour)
		l, err := store.ExpireAppDevices(ctx, q, later.Add(-90*24*time.Hour), time.Time{}, later)
		if err != nil || len(l) != store.MaxNewAppDevices+1 {
			t.Fatalf("%d %v", len(l), err)
		}
		if l, err = store.EndAppDevices(ctx, q, "Ub", []string{"E1", "E2", "D0"}, "self", store.AppSignedOut, later); err != nil || len(l) != 1 || l[0].ID != "E2" {
			t.Fatalf("%+v %v", l, err)
		}
		if err := store.SweepAppDevices(ctx, q, later.Add(91*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		left, err := store.AppDevicesOf(ctx, q, "Ub")
		if err != nil || len(left) != 1 || left[0].ID != "E3" {
			t.Fatalf("%+v %v", left, err)
		}
		if _, err := q.Exec(ctx, `UPDATE users SET deleted_at = 1, recycle_item = 'I1' WHERE id = 'Ub'`); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "Ub", "I1", later) }); err != nil {
			t.Fatal(err)
		}
		if err := store.SweepAppDevices(ctx, q, later.Add(399*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if d, err = store.GetAppDevice(ctx, q, "E3"); err != nil || d.EndReason != store.AppAccountDeleted || d.Copies != store.CopiesRemove || d.Name != "" || len(d.Proofs) != 0 {
			t.Fatalf("%+v %v", d, err)
		}
		if n, err := store.SweepTombstones(ctx, q, 10); err != nil || n != 0 {
			t.Fatalf("the person's row went before their devices were told: %d %v", n, err)
		}
	})
}
