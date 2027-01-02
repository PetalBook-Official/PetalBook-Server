package store_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Crash reports: equal crashes are one row, the table is bounded, and old rows go.

var crashBase = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func crashRow(i int) store.CrashReport {
	return store.CrashReport{ID: fmt.Sprintf("ID%016d", i), Signature: fmt.Sprintf("sig-%d", i), App: "desktop", Version: "1.0",
		Kind: "engine_stopped", Message: "it stopped", Place: "index.go:412", Report: `{"app":"desktop"}`}
}

func addCrash(t *testing.T, st *store.Store, r store.CrashReport, note string, at time.Time) {
	t.Helper()
	if err := st.Tx(ctx, func(q store.Q) error { return store.AddCrashReport(ctx, q, r, note, at) }); err != nil {
		t.Error(err)
	}
}

func listCrashes(t *testing.T, st *store.Store, f store.CrashReportFilter) []store.CrashReport {
	t.Helper()
	f.Limit = 10
	list, err := store.ListCrashReports(ctx, st.Q(), f)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func solveCrash(t *testing.T, st *store.Store, id string, solved bool, at time.Time) {
	t.Helper()
	if err := st.Tx(ctx, func(q store.Q) error { _, err := store.SetCrashReportSolved(ctx, q, id, solved, at); return err }); err != nil {
		t.Fatal(err)
	}
}

func TestCrashReportsCountEqualCrashesAndKeepTheFirstAndTheNewest(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		addCrash(t, st, crashRow(1), "first words", crashBase)
		addCrash(t, st, crashRow(2), "", crashBase.Add(time.Minute))
		again := crashRow(1)
		again.ID, again.Message, again.Report, again.Version = "IDOTHER", "it stopped again", `{"app":"desktop","x":1}`, "1.2"
		for i := range store.CrashReportNotes {
			addCrash(t, st, again, fmt.Sprint("words ", i), crashBase.Add(time.Hour+time.Duration(i)*time.Second))
		}
		again.Version = "0.9"
		addCrash(t, st, again, "", crashBase.Add(2*time.Hour))

		list := listCrashes(t, st, store.CrashReportFilter{})
		if len(list) != 2 || list[0].ID != crashRow(1).ID || list[0].Report != "" {
			t.Fatalf("%+v", list)
		}
		got, err := store.GetCrashReport(ctx, st.Q(), crashRow(1).ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Count != 12 || got.Message != "it stopped again" || got.Report != again.Report || got.FirstReport != crashRow(1).Report ||
			got.FirstVersion != "0.9" || got.Version != "1.2" || !got.First.Equal(crashBase) || !got.Last.Equal(crashBase.Add(2*time.Hour)) {
			t.Fatalf("%+v", got)
		}
		// The oldest words went first.
		if len(got.Notes) != store.CrashReportNotes || got.Notes[0].Text != "words 0" || got.Notes[9].Text != "words 9" {
			t.Fatalf("%+v", got.Notes)
		}
		next := listCrashes(t, st, store.CrashReportFilter{Seen: list[0].Last.UnixMilli(), ID: list[0].ID})
		if len(next) != 1 || next[0].ID != crashRow(2).ID {
			t.Fatal(next)
		}
		if n, err := store.PruneCrashReports(ctx, st.Q(), crashBase.Add(30*time.Minute)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if err := store.DeleteCrashReport(ctx, st.Q(), got.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteCrashReport(ctx, st.Q(), got.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := store.GetCrashReport(ctx, st.Q(), got.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestASolvedCrashComesBackFromAVersionThatIsNotOlder(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for i, c := range []struct {
			solvedIn, sentFrom string
			back               bool
		}{{"1.1", "1.0", false}, {"1.1", "1.1", true}, {"1.1", "1.2", true}, {"1.1", "1.1-rc.1", false}, {"2031f4a", "9a1b2c3", true}, {"1.1", "abc", true}} {
			r := crashRow(i)
			r.Version = c.solvedIn
			addCrash(t, st, r, "", crashBase)
			solveCrash(t, st, r.ID, true, crashBase.Add(time.Minute))
			r.Version = c.sentFrom
			addCrash(t, st, r, "", crashBase.Add(time.Hour))
			got, err := store.GetCrashReport(ctx, st.Q(), r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Returned != c.back || got.Solved.IsZero() != c.back || got.Count != 2 {
				t.Errorf("solved in %s, sent from %s: %+v", c.solvedIn, c.sentFrom, got)
			}
		}
		if n, err := store.CountOpenCrashReports(ctx, st.Q()); err != nil || n != 4 {
			t.Fatal(n, err)
		}
		if l := listCrashes(t, st, store.CrashReportFilter{Solved: true}); len(l) != 2 {
			t.Fatal(l)
		}
		// Open again by hand: no longer "back".
		solveCrash(t, st, crashRow(1).ID, true, crashBase.Add(2*time.Hour))
		solveCrash(t, st, crashRow(1).ID, false, crashBase.Add(3*time.Hour))
		if got, _ := store.GetCrashReport(ctx, st.Q(), crashRow(1).ID); got.Returned || !got.Solved.IsZero() {
			t.Fatalf("%+v", got)
		}
		err := st.Tx(ctx, func(q store.Q) error {
			_, err := store.SetCrashReportSolved(ctx, q, "NOPE", true, crashBase)
			return err
		})
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestCrashReportsAreSearchedInMessageAndPlace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, b := crashRow(1), crashRow(2)
		a.Message, a.Place = "Cannot read properties", "PageTitle.tsx:41"
		b.Message, b.Place = "100% gone_", "save.go:88"
		addCrash(t, st, a, "", crashBase)
		addCrash(t, st, b, "", crashBase)
		for q, want := range map[string][]string{"cannot": {a.ID}, "pagetitle": {a.ID}, "0%": {b.ID}, "_": {b.ID}, `\`: {}, "save.go": {b.ID}} {
			got := []string{}
			for _, r := range listCrashes(t, st, store.CrashReportFilter{Query: q}) {
				got = append(got, r.ID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%q: %v", q, got)
			}
		}
	})
}

// A full table takes every new crash: a solved one makes room first, then the one sent least often, then the longest
// unseen; and many at once leave it at its size.
func TestAFullCrashReportTableAlwaysTakesTheNewCrash(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		err := st.Tx(ctx, func(q store.Q) error {
			for i := 0; i < store.CrashReportRows; i++ {
				if err := store.AddCrashReport(ctx, q, crashRow(i), "", crashBase.Add(time.Duration(i)*time.Second)); err != nil {
					return err
				}
			}
			// As somebody who invents crashes and sends each twice leaves the table.
			_, err := q.Exec(ctx, `UPDATE crash_reports SET times = 2`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		gone := func(i int) bool {
			_, err := store.GetCrashReport(ctx, st.Q(), crashRow(i).ID)
			return errors.Is(err, store.ErrNotFound)
		}
		solveCrash(t, st, crashRow(500).ID, true, crashBase.Add(time.Hour))
		addCrash(t, st, crashRow(5000), "", crashBase.Add(time.Hour))
		if !gone(500) || gone(5000) {
			t.Fatal("the solved one did not make room")
		}
		// Now the one sent once is the least.
		addCrash(t, st, crashRow(5001), "", crashBase.Add(time.Hour))
		if !gone(5000) || gone(0) {
			t.Fatal("the one sent least did not make room")
		}
		if _, err := st.Q().Exec(ctx, `UPDATE crash_reports SET times = 2`); err != nil {
			t.Fatal(err)
		}
		addCrash(t, st, crashRow(5002), "", crashBase.Add(time.Hour))
		if !gone(0) {
			t.Fatal("the longest unseen did not make room")
		}
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() { addCrash(t, st, crashRow(6000+i), "", crashBase.Add(2*time.Hour)) })
		}
		wg.Wait()
		var n int
		if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM crash_reports`).Scan(&n); err != nil || n != store.CrashReportRows {
			t.Fatal(n, err)
		}
	})
}
