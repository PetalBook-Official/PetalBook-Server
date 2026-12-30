package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestASpacesOwnAutoCleanValuesFollowUntilSetAndGoWhenBothAreCleared(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "One", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if got, err := store.GetAutoClean(ctx, st.Q(), "S1"); err != nil || got.Enabled != nil || got.Days != nil {
			t.Fatalf("%+v %v", got, err)
		}
		yes, d := true, 14
		got, err := store.SetAutoClean(ctx, st.Q(), "S1", store.AutoCleanChange{Enabled: &yes, EnabledSet: true, Days: &d, DaysSet: true})
		if err != nil || got.Enabled == nil || !*got.Enabled || got.Days == nil || *got.Days != 14 {
			t.Fatalf("%+v %v", got, err)
		}
		// One key leaves the other alone.
		got, err = store.SetAutoClean(ctx, st.Q(), "S1", store.AutoCleanChange{DaysSet: true})
		if err != nil || got.Days != nil || got.Enabled == nil || !*got.Enabled {
			t.Fatalf("%+v %v", got, err)
		}
		got, err = store.SetAutoClean(ctx, st.Q(), "S1", store.AutoCleanChange{EnabledSet: true})
		if err != nil || got.Enabled != nil || got.Days != nil {
			t.Fatalf("%+v %v", got, err)
		}
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM space_autoclean`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a row with nothing in it is kept: %d %v", n, err)
		}
	})
}

func TestTheSpacesTheDailyPassMayCleanAreFoundByTheirOwnRowsAndTheLayersDefault(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		for _, id := range []string{"S1", "S2", "S3", "S4", "S5", "S6", "S7", "S8", "S9"} {
			if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
			if id == "S8" {
				continue // never measured
			}
			if _, err := st.Q().Exec(ctx, `UPDATE space_measure SET size_at = ?, measured_at = ? WHERE space_id = ?`, now.UnixMilli(), now.UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
			if id != "S7" && id != "S9" { // S7 was measured with no attachments; S9 is a partial clone, measured at none
				if _, err := st.Q().Exec(ctx, `UPDATE spaces SET asset_size = 10 WHERE id = ?`, id); err != nil {
					t.Fatal(err)
				}
			}
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET cache_state = 'partial' WHERE id = 'S9'`); err != nil {
			t.Fatal(err)
		}
		yes, no, d := true, false, 90
		set := func(id string, on *bool, days *int) {
			t.Helper()
			if _, err := store.SetAutoClean(ctx, st.Q(), id, store.AutoCleanChange{Enabled: on, EnabledSet: true, Days: days, DaysSet: true}); err != nil {
				t.Fatal(err)
			}
		}
		set("S1", &yes, &d) // on, 90 days
		set("S2", &no, nil) // off
		set("S3", &yes, nil)
		set("S7", &yes, nil)
		set("S8", &yes, nil)
		set("S9", &yes, nil)
		set("S4", &yes, nil) // evicted
		set("S5", &yes, nil) // remote needs attention
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET cache_state = 'evicted' WHERE id = 'S4'`); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET remote_state = 'error' WHERE id = 'S5'`); err != nil {
			t.Fatal(err)
		}
		ids := func(mode string, after string, limit int) []string {
			t.Helper()
			l, err := store.AutoCleanSpaces(ctx, st.Q(), store.DefaultTenantID, mode, after, limit)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, s := range l {
				out = append(out, s.ID)
			}
			return out
		}
		eq := func(got []string, want ...string) {
			t.Helper()
			if len(got) != len(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
		}
		eq(ids(store.AutoCleanOwnOn, "", 10), "S1", "S3", "S8", "S9")
		eq(ids(store.AutoCleanUnlessOff, "", 10), "S1", "S3", "S6", "S8", "S9")
		eq(ids(store.AutoCleanAll, "", 10), "S1", "S2", "S3", "S6", "S8", "S9")
		// By id, a page at a time.
		eq(ids(store.AutoCleanAll, "", 2), "S1", "S2")
		eq(ids(store.AutoCleanAll, "S2", 2), "S3", "S6")
		l, _ := store.AutoCleanSpaces(ctx, st.Q(), store.DefaultTenantID, store.AutoCleanOwnOn, "", 10)
		if l[0].Days == nil || *l[0].Days != 90 || l[1].Days != nil {
			t.Fatalf("days: %+v", l)
		}
		if _, err := store.AutoCleanSpaces(ctx, st.Q(), store.DefaultTenantID, "x", "", 1); err == nil {
			t.Fatal("an unknown mode")
		}
		// Another tenant's spaces are not in the list.
		if got, _ := store.AutoCleanSpaces(ctx, st.Q(), "6ZZZZZZZZZ", store.AutoCleanAll, "", 10); len(got) != 0 {
			t.Fatalf("%v", got)
		}
	})
}

func TestTheLastJobOfAKindAndTheHoldOfALockAreOneIndexedRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		if _, ok, err := store.LastJobCreated(ctx, st.Q(), store.DefaultTenantID, "k"); err != nil || ok {
			t.Fatalf("%v %v", ok, err)
		}
		t1 := time.Now().Add(-48 * time.Hour).Truncate(time.Millisecond)
		t2 := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
		for i, at := range []time.Time{t1, t2} {
			j := store.Job{ID: "J" + string(rune('1'+i)), TenantID: store.DefaultTenantID, Kind: "k", Created: at, State: store.JobDone}
			if err := store.InsertJob(ctx, st.Q(), j); err != nil {
				t.Fatal(err)
			}
		}
		got, ok, err := store.LastJobCreated(ctx, st.Q(), store.DefaultTenantID, "k")
		if err != nil || !ok || !got.Equal(t2) {
			t.Fatalf("%v %v %v", got, ok, err)
		}
		if held, err := store.JobLockHeld(ctx, st.Q(), "lk"); err != nil || held {
			t.Fatalf("%v %v", held, err)
		}
		if err := store.InsertJob(ctx, st.Q(), store.Job{ID: "J3", TenantID: store.DefaultTenantID, Kind: "k", LockKey: "lk", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if held, err := store.JobLockHeld(ctx, st.Q(), "lk"); err != nil || !held {
			t.Fatalf("%v %v", held, err)
		}
	})
}
