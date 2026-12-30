package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// countedQ counts the statements that read the counters.
type countedQ struct {
	store.Q
	n *int
}

func (q countedQ) count(query string) {
	if strings.Contains(query, "publish_traffic") {
		*q.n++
	}
}

func (q countedQ) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.count(query)
	return q.Q.Query(ctx, query, args...)
}

func (q countedQ) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	q.count(query)
	return q.Q.QueryRow(ctx, query, args...)
}

// The page, the count and the number of active sites are read at once, and are
// right when the page is empty.
func TestTheListOfTrafficIsOneRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		const org = "0000000ORG"
		if _, err := st.Q().Exec(ctx, `INSERT INTO tenants(id, name, slug, created, updated) VALUES (?, 'o', 'o', 0, 0)`, org); err != nil {
			t.Fatal(err)
		}
		for i, tenant := range []string{store.DefaultTenantID, store.DefaultTenantID, store.DefaultTenantID, org} {
			id := fmt.Sprintf("s%d", i)
			if _, err := st.Q().Exec(ctx, `INSERT INTO spaces(id, tenant_id, name, name_key, created, attachments) VALUES (?, ?, ?, ?, 0, 'git')`, id, tenant, id, id); err != nil {
				t.Fatal(err)
			}
			// s2 sent only before today.
			day := now
			if i == 2 {
				day = now.AddDate(0, 0, -3)
			}
			if err := store.AddPublishTraffic(ctx, st.Q(), store.UsageDay(day), id, store.Traffic{Sent: int64(10 - i)}); err != nil {
				t.Fatal(err)
			}
		}
		list := func(sc store.Scope, f store.TrafficFilter) (ids []string, count, active int64, next string) {
			t.Helper()
			f.Period, f.Sort = "today", "sent"
			n := 0
			rows, count, active, next, err := store.ListPublishTraffic(ctx, countedQ{st.Q(), &n}, sc, now, f)
			if err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Fatalf("%d reads", n)
			}
			for _, r := range rows {
				ids = append(ids, r.SpaceID)
			}
			return ids, count, active, next
		}
		sc := store.InTenant(store.DefaultTenantID)
		ids, count, active, next := list(sc, store.TrafficFilter{Limit: 2})
		if fmt.Sprint(ids) != "[s0 s1]" || count != 3 || active != 2 || next == "" {
			t.Fatal(ids, count, active, next)
		}
		if ids, count, active, _ = list(sc, store.TrafficFilter{Limit: 2, Query: "s2"}); fmt.Sprint(ids) != "[s2]" || count != 1 || active != 2 {
			t.Fatal(ids, count, active)
		}
		if ids, count, active, next = list(sc, store.TrafficFilter{Limit: 2, Query: "nothing"}); len(ids) != 0 || count != 0 || active != 2 || next != "" {
			t.Fatal(ids, count, active, next)
		}
		// A cursor past the last site: an empty page of a list that is not empty.
		if ids, count, active, next = list(sc, store.TrafficFilter{Limit: 2, After: "traffic.today.sent.desc:0:0:zz"}); len(ids) != 0 || count != 3 || active != 2 || next != "" {
			t.Fatal(ids, count, active, next)
		}
		if ids, count, active, _ = list(store.AllTenants(), store.TrafficFilter{Limit: 9}); fmt.Sprint(ids) != "[s0 s1 s3 s2]" || count != 4 || active != 3 {
			t.Fatal(ids, count, active)
		}
	})
}

// Few and many spaces are read in different ways, to the same result: what is
// of no space any more is left out of both.
func TestTheTrafficOfFewAndOfManySpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		const org = "0000000ORG"
		if _, err := st.Q().Exec(ctx, `INSERT INTO tenants(id, name, slug, created, updated) VALUES (?, 'o', 'o', 0, 0)`, org); err != nil {
			t.Fatal(err)
		}
		space := func(q store.Q, id, tenant string) {
			t.Helper()
			if _, err := q.Exec(ctx, `INSERT INTO spaces(id, tenant_id, name, name_key, created, attachments) VALUES (?, ?, ?, ?, 0, 'git')`, id, tenant, id, id); err != nil {
				t.Fatal(err)
			}
		}
		space(st.Q(), "a", org)
		space(st.Q(), "b", store.DefaultTenantID)
		// "gone" has no space; the days 29 and 30 ago are the last kept and the first not.
		for i, id := range []string{"a", "b", "gone"} {
			for _, ago := range []int{0, 29, 30} {
				if err := store.AddPublishTraffic(ctx, st.Q(), store.UsageDay(now.AddDate(0, 0, -ago)), id, store.Traffic{Sent: int64(100*i + ago + 1), Views: 1}); err != nil {
					t.Fatal(err)
				}
			}
		}
		read := func() string {
			t.Helper()
			var out []any
			for _, sc := range []store.Scope{store.AllTenants(), store.InTenant(org), store.InTenant(store.DefaultTenantID)} {
				series, err := store.PublishTrafficSeries(ctx, st.Q(), sc, now, "")
				if err != nil {
					t.Fatal(err)
				}
				rows, count, active, _, err := store.ListPublishTraffic(ctx, st.Q(), sc, now, store.TrafficFilter{Period: "days30", Sort: "sent", Limit: 9})
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, series[0].Sent, series[29].Sent, count, active)
				for _, r := range rows {
					out = append(out, r.SpaceID, r.Now.Sent)
				}
			}
			one, err := store.PublishTrafficSeries(ctx, st.Q(), store.AllTenants(), now, "b")
			if err != nil {
				t.Fatal(err)
			}
			days, err := store.PublishTrafficDaysSent(ctx, st.Q(), now, []string{"b"})
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprint(append(out, one[0].Sent, one[29].Sent, days["b"][0], days["b"][29]))
		}
		const want = "[160 102 2 2 b 231 a 31 30 1 1 1 a 31 130 101 1 1 b 231 130 101 130 101]"
		if got := read(); got != want {
			t.Fatalf("few: %s, want %s", got, want)
		}
		if err := store.Atomically(ctx, st.Q(), func(q store.Q) error {
			for i := range 2001 {
				space(q, fmt.Sprintf("x%d", i), org)
				space(q, fmt.Sprintf("y%d", i), store.DefaultTenantID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := read(); got != want {
			t.Fatalf("many: %s, want %s", got, want)
		}
	})
}
