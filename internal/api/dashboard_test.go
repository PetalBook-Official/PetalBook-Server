package api_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

const dashPath = "/api/admin/dashboard"

// dashFx is limitFx with problems in it: a space of the personal home whose sync
// failed, one of tenant B that is unreachable, a job of B that failed, B over a
// total with someone near a limit, and a sensitive action in each.
type dashFx struct {
	*limitFx
}

func newDashFx(t *testing.T, a *acc) *dashFx {
	t.Helper()
	f := &dashFx{newLimitFxHome(t, a)}
	f.rule(t, f.tenB, "features.tenantAudit", true)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := a.st.Q().Exec(ctx, q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	now := time.Now().UnixMilli()
	exec(`UPDATE spaces SET remote_via = 'git', remote_state = 'error' WHERE id = ?`, f.sidA)
	exec(`UPDATE spaces SET remote_via = 'git', remote_state = 'offline' WHERE id = ?`, f.sidB)
	exec(`INSERT INTO jobs(id, tenant_id, kind, state, failed, created, updated) VALUES ('Jb1', ?, 'bulk', 'failed', '[]', ?, ?)`, f.tenB, now, now)
	exec(`UPDATE usage SET over = 'bytes' WHERE kind = 'tenant' AND id = ?`, f.tenB)
	exec(`UPDATE usage SET near = 'spaces' WHERE kind = 'user' AND tenant_id = ?`, f.tenB)
	a.auth.Audit(auth.AuditEvent{Kind: "emergency_set", Tenant: f.tenB})
	a.auth.Audit(auth.AuditEvent{Kind: "emergency_set", Tenant: store.DefaultTenantID})
	a.auth.FlushAudit(ctx)
	return f
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func kindsOf(body map[string]any) []string {
	var out []string
	for _, it := range asList(body["attention"].(map[string]any)["items"]) {
		out = append(out, it.(map[string]any)["kind"].(string))
	}
	return out
}

func checkedOf(body map[string]any) []string {
	var out []string
	for _, k := range asList(body["attention"].(map[string]any)["checked"]) {
		out = append(out, k.(string))
	}
	return out
}

func item(body map[string]any, kind string) map[string]any {
	for _, it := range asList(body["attention"].(map[string]any)["items"]) {
		if m := it.(map[string]any); m["kind"] == kind {
			return m
		}
	}
	return nil
}

// A site administrator sees every block, with the problems of every tenant.
func TestDashboardOfTheSite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		b := f.root.do("GET", dashPath, nil).want(t, 200, "").body
		if b["scope"] != "site" || b["tenant"] != nil || b["at"] == nil {
			t.Fatalf("%v", b)
		}
		for _, blk := range []string{"attention", "capacity", "activity", "sensitive", "server"} {
			if b[blk] == nil {
				t.Errorf("the site's home lacks %s", blk)
			}
		}
		got := kindsOf(b)
		for _, want := range []string{"syncFailed", "remoteOffline", "jobsFailed", "tenantsOver"} {
			if !slices.Contains(got, want) {
				t.Errorf("no %s item in %v", want, got)
			}
		}
		// Each is told with the tenant it is in, by name.
		sf := item(b, "syncFailed")["sample"].([]any)[0].(map[string]any)
		if sf["id"] != f.sidA || sf["tenant"].(map[string]any)["id"] != store.DefaultTenantID {
			t.Fatalf("%v", sf)
		}
		off := item(b, "remoteOffline")["sample"].([]any)[0].(map[string]any)
		if off["tenant"].(map[string]any)["name"] != "globex" {
			t.Fatalf("%v", off)
		}
		if n := item(b, "tenantsOver")["count"]; n != float64(1) {
			t.Fatalf("tenants over %v", n)
		}
		cap := b["capacity"].(map[string]any)
		people := cap["people"].(map[string]any)
		if people["count"] != float64(1) || len(asList(cap["limits"])) == 0 {
			t.Fatalf("%v", cap)
		}
		if series := cap["series"].(map[string]any); len(asList(series["days"])) != 30 || len(asList(series["bytes"])) != 30 {
			t.Fatalf("%v", series)
		}
		if cap["projection"] != nil {
			t.Fatalf("a site has no projection: %v", cap["projection"])
		}
		srv := b["server"].(map[string]any)
		if srv["database"] == "" || srv["memory"] == nil || srv["rebuilds"].(map[string]any)["slots"].(float64) < 1 {
			t.Fatalf("%v", srv)
		}
		// Both tenants' sensitive actions.
		items := asList(b["sensitive"].(map[string]any)["items"])
		if len(items) < 2 {
			t.Fatalf("%d sensitive rows", len(items))
		}
		if len(asList(b["activity"].(map[string]any)["days"])) != 30 {
			t.Fatalf("%v", b["activity"])
		}
	})
}

// An organisation's administrator sees their own tenant's problems, none of the
// server's, and nothing of another tenant.
func TestDashboardOfATenantAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		b := f.admB.do("GET", dashPath, nil).want(t, 200, "").body
		if b["scope"] != "tenant" || b["tenant"].(map[string]any)["id"] != f.tenB || b["server"] != nil {
			t.Fatalf("%v", b)
		}
		got := kindsOf(b)
		if slices.Contains(got, "syncFailed") {
			t.Errorf("another tenant's failing space: %v", got)
		}
		for _, want := range []string{"remoteOffline", "jobsFailed", "orgOver"} {
			if !slices.Contains(got, want) {
				t.Errorf("no %s in %v", want, got)
			}
		}
		for _, siteOnly := range []string{"tenantsOver", "tokenExpiring", "repoProviderFailing"} {
			if slices.Contains(checkedOf(b), siteOnly) {
				t.Errorf("a tenant administrator checks %s", siteOnly)
			}
		}
		if off := item(b, "remoteOffline")["sample"].([]any)[0].(map[string]any); off["tenant"] != nil {
			t.Errorf("a tenant's own scope names the tenant of each row: %v", off)
		}
		if items := asList(b["sensitive"].(map[string]any)["items"]); len(items) != 1 {
			t.Fatalf("the tenant's sensitive rows: %v", items)
		}
		// One limit meter for each total, with its state in words.
		if b["capacity"] == nil {
			t.Fatalf("no capacity: %v", b)
		}
		lim := b["capacity"].(map[string]any)["limits"].([]any)
		keys := []string{}
		for _, l := range lim {
			keys = append(keys, l.(map[string]any)["key"].(string))
		}
		if fmt.Sprint(keys) != "[people spaces bytes pages]" {
			t.Fatalf("%v", keys)
		}
		// A site administrator who enters the tenant's scope sees the same, no more.
		in := f.root.do("GET", dashPath, nil, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 200, "").body
		if in["scope"] != "tenant" || in["server"] != nil || fmt.Sprint(kindsOf(in)) != fmt.Sprint(got) {
			t.Fatalf("in the scope: %v, want %v", kindsOf(in), got)
		}
		if slices.Contains(checkedOf(in), "tenantsOver") {
			t.Fatal("a tenant's scope gathers the site's problems")
		}
	})
}

// A person without an administrator's key is refused, and a custom role that
// holds one key sees the blocks of that key alone.
func TestDashboardFollowsTheKeysTheCallerHolds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		f.cookA.do("GET", dashPath, nil).want(t, 403, "forbidden")
		grantRole(t, a, "RS", store.RoleScopeTenant, store.DefaultTenantID, store.GrantToUser, mustUserID(t, a, "mem"), "tenant.spaces.read")
		b := f.cookA.do("GET", dashPath, nil).want(t, 200, "").body
		if fmt.Sprint(checkedOf(b)) != "[syncFailed remoteOffline contentSetAside]" {
			t.Fatalf("checked %v", checkedOf(b))
		}
		for _, blk := range []string{"capacity", "activity", "sensitive", "server"} {
			if _, there := b[blk]; there {
				t.Errorf("%s is shown to a role that holds only tenant.spaces.read", blk)
			}
		}
		// The failing space of the home is theirs to see.
		if it := item(b, "syncFailed"); it == nil || it["count"] != float64(1) {
			t.Fatalf("%v", b["attention"])
		}
	})
}

// A tenant that has switched the audit off has no sensitive block, as its audit
// routes refuse it.
func TestDashboardHasNoSensitiveBlockWithoutTheAudit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		if f.admB.do("GET", dashPath, nil).want(t, 200, "").body["sensitive"] == nil {
			t.Fatal("no sensitive block with the audit on")
		}
		f.rule(t, f.tenB, "features.tenantAudit", false)
		b := f.admB.do("GET", dashPath, nil).want(t, 200, "").body
		if _, there := b["sensitive"]; there {
			t.Fatalf("a sensitive block without the audit: %v", b["sensitive"])
		}
		if slices.Contains(checkedOf(b), "mailNotSent") {
			t.Logf("the mail check stays for its own key: %v", checkedOf(b))
		}
	})
}

// The site's sums are read once a minute, not on every request.
func TestDashboardKeepsTheSitesSumsForAMinute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		spaces := func() float64 {
			for _, l := range f.root.do("GET", dashPath, nil).want(t, 200, "").body["capacity"].(map[string]any)["limits"].([]any) {
				if m := l.(map[string]any); m["key"] == "spaces" {
					return m["used"].(float64)
				}
			}
			t.Fatal("no spaces meter")
			return 0
		}
		first := spaces()
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE usage SET spaces = spaces + 100 WHERE kind = 'tenant' AND id = ?`, store.DefaultTenantID); err != nil {
			t.Fatal(err)
		}
		if got := spaces(); got != first {
			t.Fatalf("the sum was read again within the minute: %v, was %v", got, first)
		}
		// A tenant's own numbers are its row, read each time.
		tenantSpaces := func() float64 {
			for _, l := range f.admB.do("GET", dashPath, nil).want(t, 200, "").body["capacity"].(map[string]any)["limits"].([]any) {
				if m := l.(map[string]any); m["key"] == "spaces" {
					return m["used"].(float64)
				}
			}
			return -1
		}
		before := tenantSpaces()
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE usage SET spaces = spaces + 7 WHERE kind = 'tenant' AND id = ?`, f.tenB); err != nil {
			t.Fatal(err)
		}
		if got := tenantSpaces(); got != before+7 {
			t.Fatalf("%v, want %v", got, before+7)
		}
	})
}

// The home is not for an emergency proof, and the route says so by not being in
// the list.
func TestDashboardIsNotAnEmergencyRoute(t *testing.T) {
	t.Parallel()
	for _, k := range []string{"GET /api/admin/dashboard"} {
		if api.EmergencyRouteListed(k) {
			t.Errorf("%s is reachable with an emergency proof", k)
		}
	}
}

// What the home costs does not grow with the number of spaces: the same call at
// 1,000 and at 100,000 spaces (a fiftieth of them failing) takes about as long.
func TestDashboardCostIsFlatInSpaces(t *testing.T) {
	t.Parallel()
	if os.Getenv("PETALBOOK_PERF") == "" {
		t.Skip("set PETALBOOK_PERF=1 to measure")
	}
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ctx := context.Background()
		measure := func(c *client, header ...string) time.Duration {
			best := time.Hour
			for range 15 {
				start := time.Now()
				c.do("GET", dashPath, nil, header...).want(t, 200, "")
				best = min(best, time.Since(start))
			}
			return best
		}
		grow := func(from, to int) {
			if err := a.st.Tx(ctx, func(q store.Q) error {
				for i := from; i < to; i++ {
					state := "ok"
					if i%50 == 0 {
						state = "error"
					}
					tn := store.DefaultTenantID
					if i%3 == 0 {
						tn = f.tenB
					}
					if _, err := q.Exec(ctx, `INSERT INTO spaces(id, name, name_key, created, tenant_id, remote_via, remote_state, attachments) VALUES (?, ?, ?, ?, ?, 'git', ?, 'git')`,
						fmt.Sprintf("PS%07d", i), "s", "s", time.Now().UnixMilli()+int64(i), tn, state); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := a.st.Q().Exec(ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
		}
		grow(0, 1000)
		smallSite, smallOrg := measure(f.root), measure(f.admB)
		grow(1000, 100000)
		bigSite, bigOrg := measure(f.root), measure(f.admB)
		t.Logf("PERF site 1k %s, 100k %s; organisation 1k %s, 100k %s", smallSite, bigSite, smallOrg, bigOrg)
		if bigSite > 3*smallSite+25*time.Millisecond || bigOrg > 3*smallOrg+25*time.Millisecond {
			t.Fatalf("the home grew with the spaces: site %s -> %s, organisation %s -> %s", smallSite, bigSite, smallOrg, bigOrg)
		}
	})
}

// usageIDs is every person@tenant a caller's GET /api/admin/usage lists with
// the query given (all its pages).
func usageIDs(t *testing.T, c *client, query string, header ...string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	cursor := ""
	for {
		p := c.do("GET", "/api/admin/usage?limit=200"+query+"&cursor="+cursor, nil, header...).want(t, 200, "")
		for _, it := range asList(p.body["items"]) {
			m := it.(map[string]any)
			out[m["user"].(map[string]any)["id"].(string)+"@"+m["tenant"].(string)] = true
		}
		if cursor, _ = p.body["next"].(string); cursor == "" {
			return out
		}
	}
}

// The people the home names near or over a limit, and the usage list's near=1
// and over=1, never name someone the caller's plain usage list does not: for
// every scope and caller of the fixture, each is a subset of GET
// /api/admin/usage. The marks are on every person's row in every tenant (an
// organisation's member's home row too), and a former member of B still has a
// row there (they own a space in it).
func TestDashboardNamesOnlyPeopleTheUsageListShows(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ctx := context.Background()
		mem := mustUserID(t, a, "mem")
		grantRole(t, a, "RU", store.RoleScopeTenant, store.DefaultTenantID, store.GrantToUser, mem, "tenant.usage.read")
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := a.st.Q().Exec(ctx, q, args...); err != nil {
				t.Fatal(q, err)
			}
		}
		exec(`INSERT INTO usage(kind, id, tenant_id, spaces) VALUES ('user', ?, ?, 1)`, mem, f.tenB)
		exec(`UPDATE usage SET near = 'bytes' WHERE kind = 'user'`)
		exec(`UPDATE usage SET over = 'spaces' WHERE kind = 'user' AND tenant_id = ?`, f.tenB)
		for _, c := range []struct {
			name   string
			c      *client
			header []string
		}{
			{"site", f.root, nil},
			{"site in B's scope", f.root, []string{"PetalBook-Scope", "tenant:" + f.tenB}},
			{"B's administrator", f.admB, nil},
			{"a role with tenant.usage.read in the home", f.cookA, nil},
		} {
			t.Run(c.name, func(t *testing.T) {
				plain := usageIDs(t, c.c, "", c.header...)
				people := asList(c.c.do("GET", dashPath, nil, c.header...).want(t, 200, "").body["capacity"].(map[string]any)["people"].(map[string]any)["sample"])
				if len(people) == 0 {
					t.Fatal("the fixture names nobody: the test proves nothing")
				}
				for _, p := range people {
					m := p.(map[string]any)
					if id := m["user"].(map[string]any)["id"].(string) + "@" + m["tenant"].(string); !plain[id] {
						t.Errorf("the home names %s, whom the usage list %v does not", id, plain)
					}
				}
				for _, q := range []string{"&near=1", "&over=1", "&near=1&over=1"} {
					got := usageIDs(t, c.c, q, c.header...)
					for id := range got {
						if !plain[id] {
							t.Errorf("%s names %s, whom the usage list %v does not", q, id, plain)
						}
					}
					if q == "&near=1&over=1" {
						for id := range got {
							if !usageIDs(t, c.c, "&over=1", c.header...)[id] {
								t.Errorf("near=1&over=1 names %s, who is not over a limit", id)
							}
						}
					}
				}
			})
		}
	})
}

func series(t *testing.T, v any) []*float64 {
	t.Helper()
	var out []*float64
	for _, x := range asList(v) {
		if x == nil {
			out = append(out, nil)
			continue
		}
		f := x.(float64)
		out = append(out, &f)
	}
	return out
}

// A counter (people active, changes saved, calls) is 0 on a day nothing was
// counted, from the first day the scope has a daily row up to today; a day
// before counting began has no value. A total (bytes, spaces, people) is what
// was stored: a day without its row has none.
func TestDashboardCountersAreZeroOnQuietDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ctx := context.Background()
		days := asList(f.admB.do("GET", dashPath, nil).want(t, 200, "").body["activity"].(map[string]any)["days"])
		day := func(i int) string { return days[i].(string) }
		// B's first row: 10 days ago, a total; 5 changes saved 3 days ago.
		if err := store.SetUsageDaily(ctx, a.st.Q(), f.tenB, day(19), store.UsageKeyPeople, 4); err != nil {
			t.Fatal(err)
		}
		if err := store.AddUsageDaily(ctx, a.st.Q(), f.tenB, day(26), store.UsageKeyEdits, 5); err != nil {
			t.Fatal(err)
		}
		b := f.admB.do("GET", dashPath, nil).want(t, 200, "").body
		act := b["activity"].(map[string]any)
		for _, key := range []string{"activePeople", "edits"} {
			v := series(t, act[key])
			for i := range 19 {
				if v[i] != nil {
					t.Fatalf("%s on %s, before counting began: %v", key, day(i), *v[i])
				}
			}
			for i := 19; i < 30; i++ {
				if v[i] == nil {
					t.Fatalf("%s on %s is no value: a quiet day is 0", key, day(i))
				}
			}
			if key == "edits" && (*v[26] != 5 || *v[25] != 0 || *v[28] != 0) {
				t.Fatalf("edits %v %v %v", *v[25], *v[26], *v[28])
			}
			if key == "activePeople" && *v[28] != 0 {
				t.Fatalf("yesterday: %v people, want 0", *v[28])
			}
		}
		// A total keeps the days it was stored on.
		people := series(t, b["capacity"].(map[string]any)["series"].(map[string]any)["people"])
		if people[19] == nil || *people[19] != 4 || people[20] != nil {
			t.Fatalf("people %v %v", people[19], people[20])
		}
		// The site: counting began before the window, so every day of it has a value.
		first, err := time.Parse(time.DateOnly, day(0))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetSiteUsageDaily(ctx, a.st.Q(), store.UsageDay(first.AddDate(0, 0, -10)), store.UsageKeyBytes, 1); err != nil {
			t.Fatal(err)
		}
		site := f.root.do("GET", dashPath, nil).want(t, 200, "").body["activity"].(map[string]any)
		for _, key := range []string{"activePeople", "edits"} {
			for i, v := range series(t, site[key]) {
				if v == nil {
					t.Fatalf("site %s on %s is no value", key, day(i))
				}
			}
		}
	})
}

// More sensitive actions than the home shows: it says older ones exist.
func TestDashboardSaysWhenThereAreMoreSensitiveActions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		more := func() bool {
			return f.admB.do("GET", dashPath, nil).want(t, 200, "").body["sensitive"].(map[string]any)["more"].(bool)
		}
		if more() {
			t.Fatal("one sensitive action, and more is said")
		}
		for range 6 {
			a.auth.Audit(auth.AuditEvent{Kind: "emergency_set", Tenant: f.tenB})
		}
		a.auth.FlushAudit(context.Background())
		if !more() {
			t.Fatal("seven sensitive actions, five shown, and no more")
		}
	})
}

// Site administrators asking at once share the minute's sums without writing
// into them (run under -race).
func TestDashboardSiteCallersShareTheSumsSafely(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		var wg sync.WaitGroup
		const callers, calls = 24, 4
		names := make(chan any, callers*calls)
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range calls {
					r := f.root.do("GET", dashPath, nil)
					if r.code != 200 {
						names <- r.raw
						return
					}
					names <- item(r.body, "tenantsOver")["sample"].([]any)[0].(map[string]any)["name"]
				}
			}()
		}
		wg.Wait()
		close(names)
		for n := range names {
			if n != "globex" {
				t.Fatalf("the tenant over a limit is named %v", n)
			}
		}
	})
}

// A person of a session is counted active in the organisation their requests
// act in, not in every tenant they have a row in: B's administrator in B, the
// home's member in the home, and B's administrator not in the home.
func TestActivePeopleAreCountedWhereTheyAct(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		f.admB.do("GET", "/api/spaces", nil).want(t, 200, "")
		f.cookA.do("GET", "/api/spaces", nil).want(t, 200, "")
		if got := dayRows(t, a, f.tenB)[store.UsageKeyActivePeople]; got != 1 {
			t.Errorf("B: %d active, want 1 (its administrator)", got)
		}
		// The home's people: mem, and root (no organisation either); not B's administrator.
		if got := dayRows(t, a, store.DefaultTenantID)[store.UsageKeyActivePeople]; got != 2 {
			t.Errorf("the home: %d active, want 2", got)
		}
	})
}

// Working in the console's scope of one's own organisation is using it: the
// member counts there. A site administrator looking into an organisation they
// are no member of does not.
func TestAMemberWorkingInTheConsolesScopeCountsAsActive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ctx := context.Background()
		// As on a new day: nobody counted yet in B (the fixture's own requests were its administrator's), here and
		// in the server's memory.
		if _, err := a.st.Q().Exec(ctx, `UPDATE usage SET active_day = 0 WHERE tenant_id = ?`, f.tenB); err != nil {
			t.Fatal(err)
		}
		if _, err := a.st.Q().Exec(ctx, `DELETE FROM tenant_usage_daily WHERE tenant_id = ? AND key = ?`, f.tenB, store.UsageKeyActivePeople); err != nil {
			t.Fatal(err)
		}
		a.st.ForgetNotedActive()
		f.root.do("GET", dashPath, nil, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 200, "")
		if got := dayRows(t, a, f.tenB)[store.UsageKeyActivePeople]; got != 0 {
			t.Fatalf("B: %d active after a site administrator looked in, want 0", got)
		}
		f.admB.do("GET", dashPath, nil, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 200, "")
		if got := dayRows(t, a, f.tenB)[store.UsageKeyActivePeople]; got != 1 {
			t.Errorf("B: %d active after its administrator worked in its scope, want 1", got)
		}
	})
}

// A card's count is the count of the list its View all opens: "Sync failed" and
// "Remote unreachable" count a space whose content was set aside as the spaces
// list's remote=error and remote=offline do.
func TestDashboardCardsCountWhatTheirListShows(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ctx := context.Background()
		now := time.Now().UnixMilli()
		for _, sid := range []string{f.sidA, f.sidB} {
			if _, err := a.st.Q().Exec(ctx, `INSERT INTO remotes(space_id, role, url, updated, error_kind, state) VALUES (?, 'content', 'https://example.test/r.git', ?, 'rescued', 'error')
				ON CONFLICT (space_id, role) DO UPDATE SET error_kind = 'rescued'`, sid, now); err != nil {
				t.Fatal(err)
			}
		}
		b := f.root.do("GET", dashPath, nil).want(t, 200, "").body
		for kind, filter := range map[string]string{"syncFailed": "error", "remoteOffline": "offline", "contentSetAside": "rescued"} {
			list := len(asList(f.root.do("GET", "/api/admin/spaces?limit=200&remote="+filter, nil).want(t, 200, "").body["items"]))
			n := 0
			if it := item(b, kind); it != nil {
				n = int(it["count"].(float64))
			}
			if n != list || n == 0 {
				t.Errorf("%s counts %d, its list remote=%s shows %d", kind, n, filter, list)
			}
		}
	})
}

// The home is for whom it has something: a person who is not a site
// administrator, and whose role holds only site keys, is not admitted (their
// console is not the site's, and a site key opens no block of a tenant's home).
// A site key beside a tenant key checks nothing it cannot find: the purges of the
// audit are the site's jobs, which a tenant's home never lists.
func TestDashboardAdmitsOnlyWhomItHasSomethingFor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDashFx(t, a)
		ops := a.addUser("ops", pw, "member")
		grantRole(t, a, "RS1", store.RoleScopeSite, "", store.GrantToUser, mustUserID(t, a, "ops"), "site.status.read", "site.audit.purge", "site.mail.manage")
		ops.do("GET", dashPath, nil).want(t, 403, "forbidden")
		grantRole(t, a, "RT1", store.RoleScopeTenant, store.DefaultTenantID, store.GrantToUser, mustUserID(t, a, "ops"), "tenant.spaces.read")
		b := ops.do("GET", dashPath, nil).want(t, 200, "").body
		if slices.Contains(checkedOf(b), "jobsFailed") || b["server"] != nil {
			t.Fatalf("checked %v, server %v", checkedOf(b), b["server"])
		}
		// The site's administrator still sees the purges among the failed jobs.
		if !slices.Contains(checkedOf(f.root.do("GET", dashPath, nil).want(t, 200, "").body), "jobsFailed") {
			t.Fatal("the site does not check its jobs")
		}
	})
}
