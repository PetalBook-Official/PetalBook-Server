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

// A person is counted active in an organisation on a day they acted in that
// organisation, once however often they act, and once a day for the server; an
// organisation they are not an active member of (another one, one they left or
// are suspended from), or the personal home for someone in an organisation, is
// not credited. A membership made later in a day counts that day, and a note that
// crosses midnight inside the hour starts the next day's count.
func TestNoteActiveCountsOncePerPersonPerOrganisationPerDay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		d1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "Uc", Username: "user-c", Name: "User c", Role: "member", Created: d1}, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		note := func(id, tenant string, at time.Time) {
			t.Helper()
			if err := st.NoteActive(ctx, id, tenant, at); err != nil {
				t.Fatal(err)
			}
		}
		day := store.UsageDay(d1)
		want := func(when string, tenants map[string]int64, site int64) {
			t.Helper()
			for tn, n := range tenants {
				if got := dayVal(t, st, tn, day, store.UsageKeyActivePeople); got != n {
					t.Errorf("%s: tenant %s has %d active, want %d", when, tn, got, n)
				}
			}
			if got := siteVal(t, st, day, store.SiteKeyActiveAccounts); got != site {
				t.Errorf("%s: the site has %d accounts, want %d", when, got, site)
			}
		}
		note("Ua", tenA, d1)
		note("Ua", tenA, d1.Add(10*time.Minute)) // within the hour
		note("Ua", tenA, d1.Add(90*time.Minute)) // an hour on, the same day
		note("Ua", store.DefaultTenantID, d1.Add(20*time.Minute))
		note("Ua", "", d1.Add(30*time.Minute)) // no organisation: the last use only
		note("Ub", tenA, d1)                   // not a member of A
		want("A's member in A", map[string]int64{tenA: 1, tenB: 0, store.DefaultTenantID: 0}, 2)
		note("Ub", tenB, d1.Add(5*time.Minute))
		note("Uc", store.DefaultTenantID, d1)
		want("each in their own", map[string]int64{tenA: 1, tenB: 1, store.DefaultTenantID: 1}, 3)
		// Uc joins B later the same day, after their first use of it: counted in B that day.
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: tenB, User: "Uc", Role: "member", Via: "admin", Now: d1.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		note("Uc", tenB, d1.Add(2*time.Hour))
		want("a new membership", map[string]int64{tenB: 2}, 3)
		// A suspended member, and one who left, are not credited.
		if err := store.SetMembershipState(ctx, st.Q(), tenB, "Ub", "suspended"); err != nil {
			t.Fatal(err)
		}
		d2 := d1.AddDate(0, 0, 1)
		note("Ub", tenB, d2)
		note("Uc", tenB, d2)
		if got := dayVal(t, st, tenB, store.UsageDay(d2), store.UsageKeyActivePeople); got != 1 {
			t.Errorf("a suspended member counted: %d in B, want 1", got)
		}
		// 23:50 and then 00:10: ten minutes apart, two days.
		note("Ua", tenA, time.Date(2026, 6, 2, 23, 50, 0, 0, time.UTC))
		note("Ua", tenA, time.Date(2026, 6, 3, 0, 10, 0, 0, time.UTC))
		note("Ua", tenA, time.Date(2026, 6, 3, 12, 0, 0, 0, time.UTC))
		d3 := "2026-06-03"
		if got := dayVal(t, st, tenA, d3, store.UsageKeyActivePeople); got != 1 {
			t.Errorf("after midnight: %d in the tenant, want 1", got)
		}
		if got := siteVal(t, st, d3, store.SiteKeyActiveAccounts); got != 1 {
			t.Errorf("after midnight: %d accounts, want 1", got)
		}
		want("the first day afterwards", map[string]int64{tenA: 1, tenB: 2, store.DefaultTenantID: 1}, 3)
		// A person who does not exist is not counted.
		note("nobody", tenA, d1)
		want("an unknown person", map[string]int64{tenA: 1}, 3)
	})
}

// A second store (another process, or this one after a restart) forgets what
// it noted: the database still counts each person once a day in each
// organisation.
func TestNoteActiveCountsOnceAcrossRestarts(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		d1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		if err := st.NoteActive(ctx, "Ua", tenA, d1); err != nil {
			t.Fatal(err)
		}
		st.ForgetNoted()
		if err := st.NoteActive(ctx, "Ua", tenA, d1.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got := dayVal(t, st, tenA, store.UsageDay(d1), store.UsageKeyActivePeople); got != 1 {
			t.Errorf("%d active, want 1", got)
		}
		if got := siteVal(t, st, store.UsageDay(d1), store.SiteKeyActiveAccounts); got != 1 {
			t.Errorf("site: %d, want 1", got)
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
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, remote_via, remote_state, attachments", n, 50, func(i int) []any {
			state := "error"
			switch {
			case i%10 == 9:
				state = "offline"
			case i%10 == 8:
				state = "rewritten"
			}
			return []any{fmt.Sprintf("F%04d", i), fmt.Sprintf("Failing %d", i), fmt.Sprintf("failing %d", i), now + int64(i), tenA, "git", state, store.AttachmentsGit}
		})
		// One in error elsewhere, one rescued (listed apart), one personal.
		bulk(t, st, "spaces", "id, name, name_key, created, tenant_id, remote_via, remote_state, attachments", 1, 1, func(int) []any {
			return []any{"Fother", "Other", "other", now, tenB, "git", "error", store.AttachmentsGit}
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
		// Oldest first, the rescued F0000 among them (the spaces list's remote=error has it), saying so.
		if c.Items[0].ID != "F0000" || c.Items[0].Detail != "rescued" || c.Items[1].ID != "F0001" || c.Items[0].TenantID != tenA {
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
		if c.Items[1].ID != "F0002" {
			t.Fatalf("a personal space is listed: %+v", c.Items)
		}
		c, _ = store.FailingRemotes(ctx, q, store.InTenant(tenA), []string{"error", "rewritten"}, 5)
		if c.Items[1].ID != "F0001" {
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
			if _, err := st.Q().Exec(ctx, `INSERT INTO join_requests(id, tenant_id, name, email, email_key, domain, token_hash, state, created, expires) VALUES (?, ?, 'U', ?, ?, 'x.test', ?, ?, ?, ?)`,
				fmt.Sprintf("R%d", i), x.tenant, fmt.Sprintf("u%d@x.test", i), fmt.Sprintf("u%d@x.test", i), fmt.Sprintf("th%d", i), x.state, ms+int64(i), now.Add(x.expires).UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		p, err := store.PendingJoins(ctx, st.Q(), tenA, now, 5)
		if err != nil || p.Count != 1 || p.Items[0].ID != "R0" {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

// The day counting began for a tenant, and for the server, is its first daily
// row of any key; none is "".
func TestFirstUsageDayIsTheFirstRowOfAnyKey(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		q := st.Q()
		for _, f := range []func() (string, error){
			func() (string, error) { return store.FirstUsageDay(ctx, q, tenA) },
			func() (string, error) { return store.FirstSiteUsageDay(ctx, q) },
		} {
			if d, err := f(); err != nil || d != "" {
				t.Fatalf("no rows: %q %v", d, err)
			}
		}
		for _, r := range []struct{ tenant, day, key string }{{tenA, "2026-06-03", store.UsageKeyEdits}, {tenA, "2026-05-30", store.UsageKeyBytes}, {tenB, "2026-01-01", store.UsageKeyEdits}} {
			if err := store.AddUsageDaily(ctx, q, r.tenant, r.day, r.key, 1); err != nil {
				t.Fatal(err)
			}
		}
		if d, err := store.FirstUsageDay(ctx, q, tenA); err != nil || d != "2026-05-30" {
			t.Fatalf("tenant A: %q %v", d, err)
		}
		for _, day := range []string{"2026-04-02", "2026-03-09"} {
			if err := store.AddSiteUsageDaily(ctx, q, day, store.UsageKeyEdits, 1); err != nil {
				t.Fatal(err)
			}
		}
		if d, err := store.FirstSiteUsageDay(ctx, q); err != nil || d != "2026-03-09" {
			t.Fatalf("site: %q %v", d, err)
		}
	})
}
