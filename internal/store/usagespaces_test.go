package store_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The spaces a person's numbers are made of: only the ones counted for them, in
// the tenant asked, the most bytes first, and their sum is the person's row.
func TestSpacesCountedForAddUpToThePersonsRow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		q, now := st.Q(), time.Now()
		list := func(tenant, user string, limit int) (string, bool) {
			t.Helper()
			l, more, err := store.SpacesCountedFor(ctx, q, store.InTenant(tenant), user, limit)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, s := range l {
				out = append(out, fmt.Sprintf("%s %d/%d/%d %s %v", s.ID, s.Bytes, s.Assets, s.Pages, s.Location, s.Measured))
			}
			return strings.Join(out, ", "), more
		}
		is := func(got string, more bool) func(string, bool) {
			return func(want string, wantMore bool) {
				t.Helper()
				if got != want || more != wantMore {
					t.Fatalf("%q %v, want %q %v", got, more, want, wantMore)
				}
			}
		}
		is(list(tenA, "Ua", 10))("", false)
		if err := store.AddMember(ctx, q, "Sa", "Ua", "owner", now); err != nil {
			t.Fatal(err)
		}
		is(list(tenA, "Ua", 10))("Sa 0/0/0 server false", false)
		for _, id := range []string{"S1", "S2", "S3"} {
			if err := store.InsertSpace(ctx, q, tenA, id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, q, id, "Ua", "owner", now); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.RecordMeasurement(ctx, "S1", store.Measurement{Bytes: 900, AssetBytes: 700, Pages: 3, HavePages: true, At: now}); err != nil {
			t.Fatal(err)
		}
		measure(t, st, "Sa", 1000, 4)
		measure(t, st, "S2", 5000, 6)
		putRemote(t, st, "S2", "ok") // in a repository of the person's own: listed, and takes nothing here
		is(list(tenA, "Ua", 10))("Sa 1000/0/4 server true, S1 900/700/3 server true, S2 0/0/6 own true, S3 0/0/0 server false", false)
		is(list(tenA, "Ua", 2))("Sa 1000/0/4 server true, S1 900/700/3 server true", true)
		is(list(tenA, "Ua", 4))("Sa 1000/0/4 server true, S1 900/700/3 server true, S2 0/0/6 own true, S3 0/0/0 server false", false)
		usageIs(t, st, store.UsageUser, "Ua", 4, 1900, 13)

		// A second owner's, another person's, another tenant's: none of them.
		if err := storetest.InsertUserIn(ctx, q, store.User{ID: "Uc", Username: "uc", Name: "Uc", Role: "member", Created: now}, tenA); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sa", "Uc", "owner", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		is(list(tenA, "Uc", 10))("", false)
		is(list(tenB, "Ua", 10))("", false)
		// Sb has no owner and is counted for "": that is nobody's list.
		is(list(tenB, "", 10))("", false)
	})
}

// What the list costs a person with 1,000 spaces on a server of 41,000: set
// PETALBOOK_PERF=1 to print it, and always the plan, a range of the person's
// index.
func TestSpacesCountedForReadsOnlyThePersonsRange(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("makes thousands of rows")
	}
	const own = 1000
	others := 7000
	if os.Getenv("PETALBOOK_PERF") != "" {
		others = 40000
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, size_bytes, usage_bytes, usage_assets, page_count, usage_user, attachments", own+others, 100, func(i int) []any {
			user := "Umany"
			if i >= own {
				user = fmt.Sprintf("U%07d", i%4000)
			}
			n := i * 7919 % 1_000_003
			return []any{fmt.Sprintf("S%07d", i), fmt.Sprintf("Space %d", i), fmt.Sprintf("space %d", i), now.UnixMilli(), store.DefaultTenantID, n, n, n / 2, i % 90, user, store.AttachmentsGit}
		})
		if _, err := st.Q().Exec(ctx, `ANALYZE`); err != nil {
			t.Fatal(err)
		}
		pq := &planQ{Q: st.Q(), d: st.Dialect()}
		l, more, err := store.SpacesCountedFor(ctx, pq, store.InTenant(store.DefaultTenantID), "Umany", own)
		if err != nil || len(l) != own || more {
			t.Fatal(err, len(l), more)
		}
		for i := 1; i < len(l); i++ {
			if l[i].Bytes > l[i-1].Bytes {
				t.Fatalf("not the largest first at %d", i)
			}
		}
		if len(pq.plans) != 1 {
			t.Fatalf("%d queries, want one", len(pq.plans))
		}
		if why := planProblem(st.Dialect(), pq.plans[0], false); why != "" || !strings.Contains(pq.plans[0], "spaces_owner") {
			t.Fatalf("%s\n%s", why, pq.plans[0])
		}
		if os.Getenv("PETALBOOK_PERF") == "" {
			return
		}
		t.Logf("PERF plan\n%s", pq.plans[0])
		for _, user := range []string{"Umany", "U0000007"} {
			start := time.Now()
			for range 200 {
				if _, _, err := store.SpacesCountedFor(ctx, st.Q(), store.InTenant(store.DefaultTenantID), user, own); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("PERF the spaces of %s: %s each", user, (time.Since(start) / 200).Round(time.Microsecond))
		}
	})
}
