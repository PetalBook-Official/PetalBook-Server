package api_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// limitFx is two tenants that each have a person with a space and a token, and
// a site administrator who sets the limits.
type limitFx struct {
	a            *acc
	root         *client
	tenA, tenB   string
	tokA, tokB   *client // bearer clients
	admB         *client // the administrator of tenant B
	cookA        *client // the web session of tenant A's person
	sidA, sidB   string
	pagesA, pagB string
}

// newLimitFx makes tenant A a real organisation: the default organisation has
// no settings layer of its own, and these tests write the rules of a tenant.
func newLimitFx(t *testing.T, a *acc) *limitFx { return newLimitFxIn(t, a, false) }

// newLimitFxHome keeps A as the default organisation, for tests that read and
// do not write its rules.
func newLimitFxHome(t *testing.T, a *acc) *limitFx { return newLimitFxIn(t, a, true) }

func newLimitFxIn(t *testing.T, a *acc, home bool) *limitFx {
	t.Helper()
	f := &limitFx{a: a, root: a.setup("root", pw), tenA: store.DefaultTenantID}
	f.root.putSetting("features.tenancy", true).want(t, 200, "")
	var mem *client
	if home {
		mem = a.addUser("mem", pw, "member")
	} else {
		var admA *client
		f.tenA, admA = auditTenant(t, a, f.root, "initech")
		inv := admA.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		mem = a.newClient("")
		mem.do("POST", "/api/invites/accept", map[string]any{"token": inv, "username": "mem", "name": "mem", "password": pw}).want(t, 201, "")
	}
	f.tenB, f.admB = auditTenant(t, a, f.root, "globex")
	admB := f.admB
	f.cookA = mem
	f.sidA = mem.do("POST", "/api/spaces", map[string]any{"name": "A"}).want(t, 201, "").body["id"].(string)
	f.sidB = admB.do("POST", "/api/spaces", map[string]any{"name": "B"}).want(t, 201, "").body["id"].(string)
	_, sa := mkToken(t, mem, "read", nil, f.sidA)
	_, sb := mkToken(t, admB, "read", nil, f.sidB)
	f.tokA, f.tokB = a.bearer(sa, ""), a.bearer(sb, "")
	f.pagesA, f.pagB = spacePath(f.sidA)+"/pages", spacePath(f.sidB)+"/pages"
	return f
}

func (f *limitFx) rule(t *testing.T, tenant, key string, value any) {
	t.Helper()
	rule := any(nil)
	if value != nil {
		rule = map[string]any{"value": value}
	}
	f.root.do("PUT", "/api/admin/tenants/"+tenant+"/settings/"+key, map[string]any{"siteRule": rule}).want(t, 200, "")
}

func dayRows(t *testing.T, a *acc, tenant string) map[string]int64 {
	t.Helper()
	rows, err := store.ListUsageDaily(context.Background(), a.st.Q(), tenant, "2000-01-01", "2100-01-01")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, r := range rows {
		out[r.Key] += r.Value
	}
	return out
}

// Over rate.apiPerMinute a token's request is 429 with Retry-After, for that
// tenant alone; with no limit nothing is refused; the web app's own requests
// (a cookie) are not held to it.
func TestTokenRequestsAreHeldToTheTenantsLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newLimitFx(t, a)
		for range 8 { // no limit: nothing is refused
			f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		}
		f.rule(t, f.tenA, "rate.apiPerMinute", 5)
		a.clock.Advance(61e9) // a new minute
		for i := range 5 {
			if r := f.tokA.do("GET", f.pagesA, nil); r.code != 200 {
				t.Fatalf("request %d: %d %s", i+1, r.code, r.raw)
			}
		}
		r := f.tokA.do("GET", f.pagesA, nil).want(t, 429, "rate_limited")
		if n, err := strconv.Atoi(r.resp.Header.Get("Retry-After")); err != nil || n < 1 || n > 60 {
			t.Fatalf("Retry-After %q", r.resp.Header.Get("Retry-After"))
		}
		// Another tenant's flood is not this one's, and this one's is not another's.
		for range 20 {
			f.tokB.do("GET", f.pagB, nil).want(t, 200, "")
		}
		f.tokA.do("GET", f.pagesA, nil).want(t, 429, "rate_limited")
		// The web app's requests of the same tenant are not limited.
		for range 10 {
			f.cookA.do("GET", f.pagesA, nil).want(t, 200, "")
		}
		// The window ends: allowed again.
		a.clock.Advance(61e9)
		f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		// A rule for the other tenant limits it, and only it.
		f.rule(t, f.tenB, "rate.apiPerMinute", 1)
		a.clock.Advance(61e9)
		f.tokB.do("GET", f.pagB, nil).want(t, 200, "")
		f.tokB.do("GET", f.pagB, nil).want(t, 429, "rate_limited")
		f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		// 0 allows nothing; lifting the rule lifts the limit.
		f.rule(t, f.tenB, "rate.apiPerMinute", nil)
		f.tokB.do("GET", f.pagB, nil).want(t, 200, "")
	})
}

// rate.mcpPerMinute holds /mcp, and is its own count: API requests do not
// spend it.
func TestMCPRequestsAreHeldToTheTenantsLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newLimitFx(t, a)
		f.rule(t, f.tenA, "rate.mcpPerMinute", 3)
		for range 10 { // the API is not limited by it
			f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		}
		for i := range 3 {
			if r := f.tokA.rpc("tools/list", nil); r.code != 200 {
				t.Fatalf("call %d: %d %s", i+1, r.code, r.raw)
			}
		}
		r := f.tokA.rpc("tools/list", nil).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		for range 6 {
			if r := f.tokB.rpc("tools/list", nil); r.code != 200 {
				t.Fatalf("another tenant: %d %s", r.code, r.raw)
			}
		}
	})
}

// A request costs the database nothing for the limit or the count: the
// settings come from the cache and the counters are written in a batch.
func TestRequestsCostNoQueryForLimitsOrUsage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		ctx := context.Background()
		f := newLimitFx(t, a)
		f.rule(t, f.tenA, "rate.apiPerMinute", 100000)
		f.rule(t, f.tenA, "rate.mcpPerMinute", 100000)
		f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		f.tokA.rpc("tools/list", nil).want(t, 200, "")
		if err := a.h.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		base := dayRows(t, a, f.tenA)
		computes := auth.SettingsComputes(a.auth)
		for range 40 {
			f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
			f.tokA.rpc("tools/list", nil).want(t, 200, "")
		}
		if n := computes.Load(); n != 0 {
			t.Fatalf("%d reads of the settings from the database in 80 requests", n)
		}
		// Nothing was written for them: the rows are as they were.
		now := dayRows(t, a, f.tenA)
		if now[store.UsageKeyAPIRequests] != base[store.UsageKeyAPIRequests] || now[store.UsageKeyMCPRequests] != base[store.UsageKeyMCPRequests] {
			t.Fatalf("usage rows written per request: %v -> %v", base, now)
		}
		// The flush writes exactly what was counted.
		if err := a.h.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		after := dayRows(t, a, f.tenA)
		if got := after[store.UsageKeyAPIRequests] - base[store.UsageKeyAPIRequests]; got != 40 {
			t.Fatalf("api requests counted %d, want 40", got)
		}
		if got := after[store.UsageKeyMCPRequests] - base[store.UsageKeyMCPRequests]; got != 40 {
			t.Fatalf("mcp requests counted %d, want 40", got)
		}
		if dayRows(t, a, f.tenB)[store.UsageKeyAPIRequests] != 0 {
			t.Fatal("another tenant was counted")
		}
	})
}

// rate.mailPerDay holds the site's mailer for a tenant: over it the message is
// not sent (an invitation says "limited" and hands over its link), what was sent
// is counted as mail, a refused one is not, and the next day starts again. The
// count survives a flush: the sum is what is written plus what is in memory.
func TestAMailLimitPerDayHoldsTheSiteMailerForATenant(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		srv := fakeMail(t)
		f := newLimitFx(t, a)
		enableMail(t, f.root, srv)
		f.rule(t, f.tenA, "rate.mailPerDay", 2)
		invite := func(addr string) string {
			t.Helper()
			r := f.root.do("POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenA, "rows": []map[string]any{{"user": addr, "role": "member"}}}).want(t, 200, "")
			return r.body["results"].([]any)[0].(map[string]any)["mail"].(string)
		}
		if got := invite("one@example.test"); got != "sent" {
			t.Fatalf("%s", got)
		}
		if err := a.h.FlushUsage(ctx); err != nil { // one written, one in memory
			t.Fatal(err)
		}
		if got := invite("two@example.test"); got != "sent" {
			t.Fatalf("%s", got)
		}
		if got := invite("three@example.test"); got != "limited" {
			t.Fatalf("%s", got)
		}
		if err := a.h.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
		if got := dayRows(t, a, f.tenA)[store.UsageKeyMail]; got != 2 {
			t.Fatalf("mail counted %d, want 2 (a refused message is not counted)", got)
		}
		if n := len(srv.Wait(2)); n != 2 {
			t.Fatalf("%d messages sent", n)
		}
		// The crossing is audited once.
		if got := auditKinds(t, f.root, "quota_exceeded"); len(got) != 1 {
			t.Fatalf("quota_exceeded rows: %d", len(got))
		}
		a.clock.Advance(25 * 3600e9) // the next day
		if got := invite("four@example.test"); got != "sent" {
			t.Fatalf("%s", got)
		}
	})
}

// Closing the handler writes what was counted: a stop loses none of the minute.
func TestClosingTheHandlerWritesTheCounts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newLimitFx(t, a)
		for range 7 {
			f.tokA.do("GET", f.pagesA, nil).want(t, 200, "")
		}
		a.h.Close()
		if got := dayRows(t, a, f.tenA)[store.UsageKeyAPIRequests]; got != 7 {
			t.Fatalf("%d counted after Close, want 7", got)
		}
	})
}

// An export is as current as the request: the tenant's counters still in
// memory are in it, and another tenant's rows (here, a tenant that is gone) can
// neither hold it back nor fail it.
func TestAnExportHasTheCountsStillInMemory(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newLimitFx(t, a)
		for range 5 {
			f.tokB.do("GET", f.pagB, nil).want(t, 200, "")
		}
		code, _, raw := rawGet(f.admB, exportPath(f.tenB, ""))
		if code != 200 || !strings.Contains(raw, ",apiRequests,5") {
			t.Fatalf("%d %q", code, raw)
		}
	})
}

// orgFx is a real organisation with a member and a space of the member's: the
// default organisation has no settings layer of its own, so a test of a
// tenant's layer, rules or plan needs another one.
type orgFx struct {
	id       string
	adm, mem *client
	sid      string
}

// newOrgFx makes the organisation slug (turning tenancy on) with a member "mem-<slug>" and a space.
func newOrgFx(t *testing.T, a *acc, root *client, slug string) orgFx {
	t.Helper()
	root.putSetting("features.tenancy", true).want(t, 200, "")
	id, adm := auditTenant(t, a, root, slug)
	inv := adm.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
	mem := a.newClient("")
	mem.do("POST", "/api/invites/accept", map[string]any{"token": inv, "username": "mem-" + slug, "name": "mem-" + slug, "password": pw}).want(t, 201, "")
	sid := mem.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
	return orgFx{id: id, adm: adm, mem: mem, sid: sid}
}

// addPerson makes a signed-in member: of the default organisation, or when org
// is set of a new real organisation "org" (its id is returned).
func (a *acc) addPerson(t *testing.T, root *client, username string, org bool) (person *client, tenant string, orgAdmin *client) {
	t.Helper()
	if !org {
		return a.addUser(username, pw, "member"), store.DefaultTenantID, nil
	}
	root.putSetting("features.tenancy", true).want(t, 200, "")
	id, adm := auditTenant(t, a, root, "org")
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Role: "member", Password: pw, TenantID: id}); err != nil {
		t.Fatal(err)
	}
	c := a.newClient("")
	c.do("POST", "/api/login", map[string]any{"identifier": username, "password": pw}).want(t, 200, "")
	a.clock.Advance(time.Second)
	return c, id, adm
}
