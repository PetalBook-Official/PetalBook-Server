package store_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func send(to, tenant, key, user, category, rev string, now time.Time) store.ReportSend {
	return store.ReportSend{
		Report: store.Report{To: to, Tenant: tenant, Kind: store.ReportPage, SpaceID: "S1", PageID: "P1", TargetKey: key, Title: "T"},
		User:   user, Category: category, Text: "words of " + user, Now: now, RespondWithin: 72 * time.Hour,
		Copy: store.ReportCopy{Rev: rev, Format: store.ReportMarkdown, Body: "v" + rev, Files: []store.ReportFile{{Name: "a.png", File: "f-" + rev}}},
	}
}

func mustSend(t *testing.T, st *store.Store, s store.ReportSend) store.ReportSent {
	t.Helper()
	out, err := store.SendReport(ctx, st.Q(), s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Sendings of one target at once open one report, and a person's twenty a day hold against sending at once.
func TestSendingsAtOnceOpenOneReportAndKeepTheDay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		twoTenants(t, st)
		storetest.Race(t, st, 8, func(i int) error {
			_, err := store.SendReport(ctx, st.Q(), send("organisation", tenA, "page:S1:P1", fmt.Sprintf("u%d", i), "spam", "r1", now))
			if err != nil {
				t.Error(err)
			}
			return nil
		})
		if n := count(t, st, `SELECT COUNT(*) FROM reports`); n != 1 {
			t.Fatal(n, "reports")
		}
		if n := count(t, st, `SELECT entries FROM reports`); n != 8 {
			t.Fatal(n, "entries")
		}
		if n := count(t, st, `SELECT COUNT(*) FROM report_copies`); n != 1 {
			t.Fatal(n, "copies")
		}

		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "Flood", Username: "flood", Name: "flood", Role: "member", Created: now}, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		for i := range store.ReportsPerDay - 4 {
			mustSend(t, st, send("organisation", tenA, fmt.Sprintf("page:S1:y%d", i), "Flood", "spam", "r1", now))
		}
		errs := storetest.Race(t, st, 12, func(i int) error {
			_, err := store.SendReport(ctx, st.Q(), send("organisation", tenA, fmt.Sprintf("page:S1:x%d", i%25), "Flood", "spam", "r1", now))
			return err
		})
		refused := 0
		for _, err := range errs {
			var lim *store.ReportLimitError
			if errors.As(err, &lim) {
				refused++
			} else if err != nil {
				t.Error(err)
			}
		}
		if refused != 12-4 {
			t.Fatal(refused, "refused")
		}
		// The twenty are used: more at once are all refused.
		for _, err := range storetest.Race(t, st, 5, func(i int) error {
			_, err := store.SendReport(ctx, st.Q(), send("organisation", tenA, "page:S1:more", "Flood", "spam", "r1", now))
			return err
		}) {
			var lim *store.ReportLimitError
			if !errors.As(err, &lim) {
				t.Fatal(err)
			}
		}
	})
}

// The first entries keep their text, three versions stay (the first always), and a child safety sending raises the
// open report.
func TestAReportKeepsItsFirstTextsAndThreeVersions(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		var id string
		for i := range store.ReportEntryTexts + 3 {
			id = mustSend(t, st, send("site", store.DefaultTenantID, "k", fmt.Sprintf("u%03d", i), "spam", "r1", now.Add(time.Duration(i)*time.Millisecond))).ReportID
		}
		if n := count(t, st, `SELECT COUNT(*) FROM report_entries WHERE body <> ''`); n != store.ReportEntryTexts {
			t.Fatal(n, "texts")
		}
		var dropped []string
		for _, rev := range []string{"r2", "r3", "r4", "r5"} {
			dropped = append(dropped, mustSend(t, st, send("site", store.DefaultTenantID, "k", "u-"+rev, "spam", rev, now)).Dropped...)
		}
		copies, err := store.ReportCopiesOf(ctx, st.Q(), id)
		if err != nil || len(copies) != 3 || copies[0].Rev != "r1" || copies[1].Rev != "r2" || copies[2].Rev != "r5" {
			t.Fatal(copies, err)
		}
		if fmt.Sprint(dropped) != "[f-r3 f-r4]" {
			t.Fatal(dropped)
		}
		out := mustSend(t, st, send("site", store.DefaultTenantID, "k", "urgent", store.ReportChildSafety, "r1", now))
		r, err := store.ReportByID(ctx, st.Q(), id)
		if err != nil || !out.Escalated || r.Category != store.ReportChildSafety || r.DueAt != r.Created {
			t.Fatal(out, r, err)
		}
	})
}

// A merge hands the source's reports to the target, joins the open ones of one target, and to the site when the
// target is the default organisation.
func TestMergingOrganisationsMovesAndJoinsReports(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		twoTenants(t, st)
		old := mustSend(t, st, send("organisation", tenA, "k", "a", "spam", "r1", now.Add(-time.Hour))).ReportID
		mustSend(t, st, send("organisation", tenB, "k", "a", "spam", "r2", now))
		mustSend(t, st, send("organisation", tenB, "k", "b", store.ReportChildSafety, "r2", now))
		closed := mustSend(t, st, send("organisation", tenA, "c", "a", "spam", "r1", now)).ReportID
		if err := store.CloseReport(ctx, st.Q(), closed, "x", nil, "", "", time.Hour, now); err != nil {
			t.Fatal(err)
		}
		dropped, err := store.MoveReportsTenant(ctx, st.Q(), tenA, tenB)
		if err != nil || len(dropped) != 0 {
			t.Fatal(dropped, err)
		}
		r, err := store.ReportByID(ctx, st.Q(), old)
		if err != nil || r.Tenant != tenB || r.Entries != 2 || r.Category != store.ReportChildSafety {
			t.Fatal(r, err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM reports WHERE tenant_id = '`+tenB+`'`); n != 2 {
			t.Fatal(n)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM report_copies WHERE report_id = '`+old+`'`); n != 2 {
			t.Fatal(n)
		}
		if _, err := store.MoveReportsTenant(ctx, st.Q(), tenB, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM reports WHERE to_kind = 'site' AND tenant_id = '`+store.DefaultTenantID+`'`); n != 2 {
			t.Fatal(n)
		}
	})
}

// The list, its count, the day's count of a person, the open report of a target and the sweep read their indexes.
func TestReportQueriesUseTheirIndexes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		twoTenants(t, st)
		bulk(t, st, "reports", "id, to_kind, tenant_id, kind, target_key, category, last_at, due_at, state, expires, created", 3000, 200, func(i int) []any {
			state, expires := "open", int64(0)
			if i%2 == 0 {
				state, expires = "closed", now.UnixMilli()+int64(i)
			}
			return []any{fmt.Sprintf("R%05d", i), "organisation", []string{store.DefaultTenantID, tenA, tenB}[i%3], "page", fmt.Sprintf("k%d", i), "spam", i, i, state, expires, i}
		})
		bulk(t, st, "report_entries", "id, report_id, user_id, category, last_at, created", 3000, 200, func(i int) []any {
			return []any{fmt.Sprintf("E%05d", i), fmt.Sprintf("R%05d", i), fmt.Sprintf("u%d", i%100), "spam", i, i}
		})
		if _, err := st.Q().Exec(ctx, `ANALYZE`); err != nil {
			t.Fatal(err)
		}
		v := store.ReportViewer{To: "organisation", Tenant: tenA, User: "me"}
		withDearScans(t, st, func(q store.Q) {
			pq := &planQ{Q: q, d: st.Dialect()}
			for _, state := range []string{"open", "closed"} {
				if _, err := store.ListReports(ctx, pq, store.ReportFilter{Viewer: v, State: state, After: true, AfterDue: 1500, AfterID: "R01500", Limit: 50}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.CountOverdueReports(ctx, pq, v, now); err != nil {
				t.Fatal(err)
			}
			if err := store.CheckReportLimit(ctx, pq, "u1", time.UnixMilli(2000)); err != nil {
				var lim *store.ReportLimitError
				if !errors.As(err, &lim) {
					t.Fatal(err)
				}
			}
			if _, err := store.ReportHasCopy(ctx, pq, "organisation", tenA, "k1", "r1"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.DeleteExpiredReports(ctx, pq, time.UnixMilli(1), 10); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ReportByID(ctx, pq, "R00001"); err != nil {
				t.Fatal(err)
			}
			if len(pq.plans) == 0 {
				t.Fatal("no query was planned")
			}
			for _, plan := range pq.plans {
				for _, table := range []string{"r", "reports", "report_entries", "c", "report_copies"} {
					if !readsSorting(st, plan, table, false) {
						t.Errorf("walks or sorts %s:\n%s", table, plan)
					}
				}
			}
		})
	})
}

// A person's purge keeps what was said and takes their name off it; an organisation's deletion takes its reports.
func TestPurgingAPersonAndDeletingAnOrganisationWithReports(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T000000002", Slug: "two", Name: "Two", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "gone", Username: "gone", Name: "gone", Role: "member", Created: now}, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		mustSend(t, st, send("organisation", "T000000002", "k", "gone", "spam", "r1", now))
		mustSend(t, st, send("site", store.DefaultTenantID, "k", "gone", "spam", "r1", now))
		if _, err := st.Q().Exec(ctx, `UPDATE users SET deleted_at = ?, recycle_item = 'R1' WHERE id = 'gone'`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "gone", "R1", now) }); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM report_entries WHERE user_id = '' AND body <> ''`); n != 2 {
			t.Fatal(n)
		}
		if err := st.DeleteTenant(ctx, "T000000002"); err != nil {
			t.Fatal(err)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM reports`); n != 1 {
			t.Fatal(n)
		}
		if n := count(t, st, `SELECT COUNT(*) FROM report_copies`); n != 1 {
			t.Fatal(n)
		}
	})
}
