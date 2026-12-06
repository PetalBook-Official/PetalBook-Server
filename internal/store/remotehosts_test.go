package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestRemoteHostsAreKeptByHostAndReplacedByTheLatestCheck(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		if rows, err := store.ListRemoteHosts(ctx, q); err != nil || len(rows) != 0 {
			t.Fatalf("%+v %v", rows, err)
		}
		t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
		for _, h := range []store.RemoteHost{
			{Host: "github.com", Partial: store.PartialYes, Checked: t0},
			{Host: "git.example.org:8443", Partial: store.PartialNo, Checked: t0.Add(time.Hour)},
		} {
			if err := store.PutRemoteHost(ctx, q, h); err != nil {
				t.Fatal(err)
			}
		}
		// A second check of a host replaces the first.
		if err := store.PutRemoteHost(ctx, q, store.RemoteHost{Host: "github.com", Partial: store.PartialNo, Checked: t0.Add(48 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		rows, err := store.ListRemoteHosts(ctx, q)
		if err != nil || len(rows) != 2 {
			t.Fatalf("%+v %v", rows, err)
		}
		if rows[0].Host != "git.example.org:8443" || rows[0].Partial != "no" || !rows[0].Checked.Equal(t0.Add(time.Hour)) ||
			rows[1].Host != "github.com" || rows[1].Partial != "no" || !rows[1].Checked.Equal(t0.Add(48*time.Hour)) {
			t.Fatalf("%+v", rows)
		}
		// Only the three answers are stored.
		if err := store.PutRemoteHost(ctx, q, store.RemoteHost{Host: "x", Partial: "maybe", Checked: t0}); err == nil {
			t.Fatal("an answer that is not yes, no or unknown was stored")
		}
	})
}
