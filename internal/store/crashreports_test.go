package store_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Crash reports: equal crashes are one row, the table is bounded, and old rows go.

var crashBase = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func crashRow(i int) store.CrashReport {
	return store.CrashReport{ID: fmt.Sprintf("ID%016d", i), Signature: fmt.Sprintf("sig-%d", i), App: "desktop", Version: "1.0",
		Kind: "engine_stopped", Message: "it stopped", Report: `{"app":"desktop"}`}
}

func TestCrashReportsCountEqualCrashesAndKeepTheNewest(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		add := func(r store.CrashReport, at time.Time) {
			t.Helper()
			if err := store.AddCrashReport(ctx, st.Q(), r, at); err != nil {
				t.Fatal(err)
			}
		}
		add(crashRow(1), crashBase)
		add(crashRow(2), crashBase.Add(time.Minute))
		again := crashRow(1)
		again.ID, again.Message, again.Report = "IDOTHER", "it stopped again", `{"app":"desktop","x":1}`
		add(again, crashBase.Add(time.Hour))
		list, err := store.ListCrashReports(ctx, st.Q(), 0, "", 10)
		if err != nil || len(list) != 2 {
			t.Fatal(list, err)
		}
		got := list[0]
		if got.ID != crashRow(1).ID || got.Count != 2 || got.Message != "it stopped again" || got.Report != again.Report ||
			!got.First.Equal(crashBase) || !got.Last.Equal(crashBase.Add(time.Hour)) {
			t.Fatalf("%+v", got)
		}
		next, err := store.ListCrashReports(ctx, st.Q(), got.Last.UnixMilli(), got.ID, 10)
		if err != nil || len(next) != 1 || next[0].ID != crashRow(2).ID {
			t.Fatal(next, err)
		}
		if n, err := store.PruneCrashReports(ctx, st.Q(), crashBase.Add(30*time.Minute)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if _, err := store.GetCrashReport(ctx, st.Q(), crashRow(2).ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if err := store.DeleteCrashReport(ctx, st.Q(), got.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteCrashReport(ctx, st.Q(), got.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestAFullCrashReportTableGivesUpOnlyWhatWasSentOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		err := st.Tx(ctx, func(q store.Q) error {
			for i := 0; i < store.CrashReportRows; i++ {
				if err := store.AddCrashReport(ctx, q, crashRow(i), crashBase.Add(time.Duration(i)*time.Second)); err != nil {
					return err
				}
			}
			// The oldest was sent twice: the second oldest makes room.
			if err := store.AddCrashReport(ctx, q, crashRow(0), crashBase); err != nil {
				return err
			}
			return store.AddCrashReport(ctx, q, crashRow(5000), crashBase.Add(time.Hour))
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetCrashReport(ctx, st.Q(), crashRow(1).ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("the oldest sent once is still there:", err)
		}
		if _, err := store.GetCrashReport(ctx, st.Q(), crashRow(0).ID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE crash_reports SET times = 2`); err != nil {
			t.Fatal(err)
		}
		if err := store.AddCrashReport(ctx, st.Q(), crashRow(6000), crashBase.Add(2*time.Hour)); !errors.Is(err, store.ErrCrashReportsFull) {
			t.Fatal(err)
		}
	})
}
