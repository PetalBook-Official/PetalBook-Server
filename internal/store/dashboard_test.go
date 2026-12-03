package store_test

import (
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func dayVal(t *testing.T, st *store.Store, tenant, day, key string) int64 {
	t.Helper()
	n, err := store.UsageDailyValue(ctx, st.Q(), tenant, day, key)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func siteVal(t *testing.T, st *store.Store, day, key string) int64 {
	t.Helper()
	var n int64
	rows, err := store.ListSiteUsageDaily(ctx, st.Q(), day, day)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Key == key {
			n = r.Value
		}
	}
	return n
}

// A person is counted active once a day in each tenant they have a row in and
// once for the server, however often they are noted, and a note that crosses
// midnight inside the hour starts the next day's count.
func TestNoteActiveCountsOncePerPersonPerDay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		d1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		note := func(id string, at time.Time) {
			t.Helper()
			if err := st.NoteActive(ctx, id, at); err != nil {
				t.Fatal(err)
			}
		}
		note("Ua", d1)
		note("Ua", d1.Add(10*time.Minute)) // within the hour
		note("Ua", d1.Add(90*time.Minute)) // an hour on, the same day
		note("Ub", d1)
		day := store.UsageDay(d1)
		for _, c := range []struct {
			tenant string
			want   int64
		}{{tenA, 1}, {tenB, 1}, {store.DefaultTenantID, 2}} {
			if got := dayVal(t, st, c.tenant, day, store.UsageKeyActivePeople); got != c.want {
				t.Errorf("tenant %s: %d active, want %d", c.tenant, got, c.want)
			}
		}
		if got := siteVal(t, st, day, store.SiteKeyActiveAccounts); got != 2 {
			t.Errorf("site: %d accounts, want 2", got)
		}
		// 23:50 and then 00:10: ten minutes apart, two days.
		note("Ua", time.Date(2026, 6, 1, 23, 50, 0, 0, time.UTC))
		note("Ua", time.Date(2026, 6, 2, 0, 10, 0, 0, time.UTC))
		note("Ua", time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC))
		d2 := "2026-06-02"
		if got := dayVal(t, st, tenA, d2, store.UsageKeyActivePeople); got != 1 {
			t.Errorf("after midnight: %d in the tenant, want 1", got)
		}
		if got := siteVal(t, st, d2, store.SiteKeyActiveAccounts); got != 1 {
			t.Errorf("after midnight: %d accounts, want 1", got)
		}
		if got := siteVal(t, st, day, store.SiteKeyActiveAccounts); got != 2 {
			t.Errorf("the first day changed: %d", got)
		}
		// A person who does not exist is not counted.
		note("nobody", d1)
		if got := siteVal(t, st, day, store.SiteKeyActiveAccounts); got != 2 {
			t.Errorf("an unknown person counted: %d", got)
		}
	})
}

func TestServerDailyRowsAddAndSet(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		for i := 0; i < 3; i++ {
			if err := store.AddSiteUsageDaily(ctx, q, "2026-06-01", store.UsageKeyEdits, 2); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetSiteUsageDaily(ctx, q, "2026-06-01", store.UsageKeyBytes, 5); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSiteUsageDaily(ctx, q, "2026-06-01", store.UsageKeyBytes, 7); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSiteUsageDaily(ctx, q, "2026-06-03", store.UsageKeyEdits, 1); err != nil {
			t.Fatal(err)
		}
		rows, err := store.ListSiteUsageDaily(ctx, q, "2026-06-01", "2026-06-02")
		if err != nil || fmt.Sprint(rows) != "[{ 2026-06-01 bytes 7} { 2026-06-01 edits 6}]" {
			t.Fatalf("%v %v", rows, err)
		}
	})
}

// Near is stored beside over, and a row that is near is what the home lists
// with the ones that are over.
func TestUsageMarksStoreOverAndNear(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		q := st.Q()
		if ch, err := store.SetUsageMarks(ctx, q, store.UsageUser, "Ua", tenA, nil, []string{"bytes"}); err != nil || !ch {
			t.Fatalf("near not stored: %v %v", ch, err)
		}
		if ch, _ := store.SetUsageMarks(ctx, q, store.UsageUser, "Ua", tenA, nil, []string{"bytes"}); ch {
			t.Fatal("the same marks were a change")
		}
		u, err := store.GetUserUsage(ctx, q, tenA, "Ua")
		if err != nil || fmt.Sprint(u.Near) != "[bytes]" || len(u.Over) != 0 {
			t.Fatalf("%+v %v", u, err)
		}
		if _, err := store.SetUsageMarks(ctx, q, store.UsageUser, "Ub", tenB, []string{"spaces"}, nil); err != nil {
			t.Fatal(err)
		}
		got, count, more, err := store.MarkedUsers(ctx, q, store.InTenant(tenA), 5)
		if err != nil || count != 1 || more || len(got) != 1 || got[0].ID != "Ua" || got[0].Username != "user-a" || fmt.Sprint(got[0].Near) != "[bytes]" {
			t.Fatalf("%+v %d %v %v", got, count, more, err)
		}
		got, count, _, _ = store.MarkedUsers(ctx, q, store.AllTenants(), 5)
		if count != 2 || got[0].ID != "Ua" || got[1].ID != "Ub" || fmt.Sprint(got[1].Over) != "[spaces]" {
			t.Fatalf("%+v %d", got, count)
		}
		// The usage list with near=1 keeps the rows that are over or near.
		rows, _, err := store.ListUserUsage(ctx, q, store.AllTenants(), store.UsageFilter{NearOnly: true})
		if err != nil || len(rows) != 2 {
			t.Fatalf("%+v %v", rows, err)
		}
		if _, err := store.SetUsageMarks(ctx, q, store.UsageUser, "Ua", tenA, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, count, _, _ = store.MarkedUsers(ctx, q, store.InTenant(tenA), 5); count != 0 {
			t.Fatalf("a cleared mark is still listed: %d", count)
		}
	})
}

// A count stops at the cap and says so; the sample is the first rows; a
// tenant's scope leaves the others out and personal spaces follow the scope.
func TestFailingRemotesAreCappedAndScoped(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now().UnixMilli()
		const n = 130
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, remote_via, remote_state", n, 50, func(i int) []any {
			state := "error"
			switch {
			case i%10 == 9:
				state = "offline"
			case i%10 == 8:
				state = "rewritten"
			}
			return []any{fmt.Sprintf("F%04d", i), fmt.Sprintf("Failing %d", i), fmt.Sprintf("failing %d", i), now + int64(i), tenA, "git", state}
		})
		// One in error elsewhere, one rescued (listed apart), one personal.
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, remote_via, remote_state", 1, 1, func(int) []any {
			return []any{"Fother", "Other", "other", now, tenB, "git", "error"}
		})
		bulk(t, st, "remotes", "space_id, role, url, updated, error_kind, state", 1, 1, func(int) []any {
			return []any{"F0000", store.RoleContent, "https://example.test/r.git", now, "rescued", "error"}
		})
		q := st.Q()
		c, err := store.FailingRemotes(ctx, q, store.InTenant(tenA), []string{"error", "rewritten"}, 5)
		if err != nil {
			t.Fatal(err)
		}
		if c.Count != store.DashCap || !c.More || len(c.Items) != 5 {
			t.Fatalf("count %d more %v sample %d", c.Count, c.More, len(c.Items))
		}
		// Oldest first, and the rescued F0000 is not among them.
		if c.Items[0].ID != "F0001" || c.Items[1].ID != "F0002" || c.Items[0].TenantID != tenA {
			t.Fatalf("%+v", c.Items)
		}
		off, err := store.FailingRemotes(ctx, q, store.InTenant(tenA), []string{"offline"}, 5)
		if err != nil || off.Count != 13 || off.More {
			t.Fatalf("%+v %v", off, err)
		}
		site, _ := store.FailingRemotes(ctx, q, store.AllTenants(), []string{"offline"}, 5)
		if site.Count != 13 {
			t.Fatalf("offline across the site: %d", site.Count)
		}
		other, _ := store.FailingRemotes(ctx, q, store.InTenant(tenB), []string{"error", "rewritten"}, 5)
		if other.Count != 1 || other.Items[0].ID != "Fother" {
			t.Fatalf("%+v", other)
		}
		res, err := store.RescuedRemotes(ctx, q, store.AllTenants(), 5)
		if err != nil || res.Count != 1 || res.Items[0].ID != "F0000" || res.Items[0].Detail != "rescued" {
			t.Fatalf("%+v %v", res, err)
		}
		if res, _ = store.RescuedRemotes(ctx, q, store.InTenant(tenB), 5); res.Count != 0 {
			t.Fatalf("another tenant's rescued space: %+v", res)
		}
		// A personal space is left out by a scope that leaves them out.
		if _, err := q.Exec(ctx, `UPDATE spaces SET personal_of = 'Ua' WHERE id = 'F0001'`); err != nil {
			t.Fatal(err)
		}
		c, _ = store.FailingRemotes(ctx, q, store.InTenant(tenA).WithoutPersonal(), []string{"error", "rewritten"}, 5)
		if c.Items[0].ID != "F0002" {
			t.Fatalf("a personal space is listed: %+v", c.Items)
		}
		c, _ = store.FailingRemotes(ctx, q, store.InTenant(tenA), []string{"error", "rewritten"}, 5)
		if c.Items[0].ID != "F0001" {
			t.Fatalf("a scope that sees personal spaces lost one: %+v", c.Items)
		}
	})
}

func TestTroubleListsAreScoped(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		ms := now.UnixMilli()
		// Jobs: failed and partly failed count, done and old ones do not.
		type j struct {
			id, tenant, kind, state, failed string
			age                             time.Duration
		}
		for _, x := range []j{
			{"J1", tenA, "bulk", "failed", "[]", time.Hour},
			{"J2", tenA, "export", "done", `[{"id":"x"}]`, 2 * time.Hour},
			{"J3", tenA, "bulk", "done", "[]", time.Hour},
			{"J4", tenA, "bulk", "failed", "[]", 30 * 24 * time.Hour},
			{"J5", tenB, "bulk", "failed", "[]", time.Hour},
		} {
			if _, err := st.Q().Exec(ctx, `INSERT INTO jobs(id, tenant_id, kind, state, failed, created, updated) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				x.id, x.tenant, x.kind, x.state, x.failed, ms, now.Add(-x.age).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		since := now.Add(-7 * 24 * time.Hour)
		c, err := store.TroubleJobs(ctx, st.Q(), store.InTenant(tenA), []string{"bulk", "export"}, since, 5)
		if err != nil || c.Count != 2 || c.Items[0].ID != "J1" || c.Items[1].ID != "J2" {
			t.Fatalf("%+v %v", c, err)
		}
		if c, _ = store.TroubleJobs(ctx, st.Q(), store.InTenant(tenA), []string{"export"}, since, 5); c.Count != 1 {
			t.Fatalf("a kind the caller may not follow: %+v", c)
		}
		if c, _ = store.TroubleJobs(ctx, st.Q(), store.InTenant(tenA), nil, since, 5); c.Count != 0 {
			t.Fatalf("no kind is no job: %+v", c)
		}
		if c, _ = store.TroubleJobs(ctx, st.Q(), store.AllTenants(), []string{"bulk", "export"}, since, 5); c.Count != 3 {
			t.Fatalf("across the site: %+v", c)
		}
		// Domains.
		for _, x := range []struct {
			tenant, domain      string
			lapsed, missing, ok int64
		}{{tenA, "a1.test", ms, 0, 0}, {tenA, "a2.test", 0, ms, 0}, {tenA, "a3.test", 0, 0, ms}, {tenB, "b1.test", ms, 0, 0}} {
			if _, err := st.Q().Exec(ctx, `INSERT INTO tenant_domains(tenant_id, domain, lapsed_at, missing_since, verified_at, created, updated) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				x.tenant, x.domain, x.lapsed, x.missing, x.ok, ms, ms); err != nil {
				t.Fatal(err)
			}
		}
		d, err := store.TroubleDomains(ctx, st.Q(), store.InTenant(tenA), 5)
		if err != nil || d.Count != 2 || d.Items[0].Name != "a1.test" || d.Items[0].Detail != "lapsed" || d.Items[1].Detail != "missing" {
			t.Fatalf("%+v %v", d, err)
		}
		if d, _ = store.TroubleDomains(ctx, st.Q(), store.AllTenants(), 5); d.Count != 3 {
			t.Fatalf("%+v", d)
		}
		// Tokens: soon, later, revoked, never.
		for _, x := range []struct {
			id      string
			expires time.Duration
			revoked int
		}{{"K1", 24 * time.Hour, 0}, {"K2", 3 * 24 * time.Hour, 0}, {"K3", 30 * 24 * time.Hour, 0}, {"K4", 24 * time.Hour, 1}, {"K5", -time.Hour, 0}, {"K6", 0, 0}} {
			exp := int64(0)
			if x.expires != 0 {
				exp = now.Add(x.expires).UnixMilli()
			}
			if _, err := st.Q().Exec(ctx, `INSERT INTO api_tokens(id, user_id, tenant_id, name, prefix, hash, access, created, expires, revoked) VALUES (?, 'Ua', ?, ?, 'p', ?, 'read', ?, ?, ?)`,
				x.id, tenA, "token "+x.id, "h"+x.id, ms, exp, x.revoked); err != nil {
				t.Fatal(err)
			}
		}
		tk, err := store.ExpiringTokens(ctx, st.Q(), store.AllTenants(), now, now.Add(7*24*time.Hour), 5)
		if err != nil || tk.Count != 2 || tk.Items[0].ID != "K1" || tk.Items[1].ID != "K2" {
			t.Fatalf("%+v %v", tk, err)
		}
		// Tenants over a total, and joins waiting.
		if _, err := store.SetUsageMarks(ctx, st.Q(), store.UsageTenant, tenA, tenA, []string{"bytes"}, nil); err != nil {
			t.Fatal(err)
		}
		o, err := store.TenantsOver(ctx, st.Q(), 5)
		if err != nil || o.Count != 1 || o.Items[0].ID != tenA || o.Items[0].Detail != "bytes" {
			t.Fatalf("%+v %v", o, err)
		}
		for i, x := range []struct {
			tenant, state string
			expires       time.Duration
		}{{tenA, "pending", time.Hour}, {tenA, "pending", -time.Hour}, {tenA, "approved", time.Hour}, {tenB, "pending", time.Hour}} {
			if _, err := st.Q().Exec(ctx, `INSERT INTO join_requests(id, tenant_id, username, name, email, email_key, domain, token_hash, state, created, expires) VALUES (?, ?, ?, 'U', ?, ?, 'x.test', ?, ?, ?, ?)`,
				fmt.Sprintf("R%d", i), x.tenant, fmt.Sprintf("ju%d", i), fmt.Sprintf("u%d@x.test", i), fmt.Sprintf("u%d@x.test", i), fmt.Sprintf("th%d", i), x.state, ms+int64(i), now.Add(x.expires).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		p, err := store.PendingJoins(ctx, st.Q(), tenA, now, 5)
		if err != nil || p.Count != 1 || p.Items[0].ID != "R0" {
			t.Fatalf("%+v %v", p, err)
		}
	})
}
