package api_test

import (
	"context"
	"fmt"
	"os"
	"slices"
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
	f := &dashFx{newLimitFx(t, a)}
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
					if _, err := q.Exec(ctx, `INSERT INTO spaces(id, name, name_key, created, tenant_id, remote_via, remote_state) VALUES (?, ?, ?, ?, ?, 'git', ?)`,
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
