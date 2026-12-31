package api_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// What administrators see and end of connected apps and API tokens (Core's
// docs/api.md, "Third-party apps and tokens: who limits them, who disconnects them").

type adminThirdPartyFx struct {
	*thirdPartyFx
	// The grants: of mem-a in A at one.example, of mem-b in B at bee.example,
	// and of the site's administrator in their personal home at home.example.
	a1, b1, h1 granted
	memBToken  *client
}

func newAdminThirdPartyFx(t *testing.T, a *acc) *adminThirdPartyFx {
	t.Helper()
	f := &adminThirdPartyFx{thirdPartyFx: newThirdPartyFx(t, a)}
	f.a1 = grantAt(t, a, f.memA, "one.example", "write", f.spaceA)
	f.b1 = grantAt(t, a, f.memB, "bee.example", "write", f.spaceB)
	f.h1 = grantAt(t, a, f.root, "home.example", "read", f.root.personalSpace())
	_, secret := mkToken(t, f.memB, "read", nil, f.spaceB)
	f.memBToken = a.bearer(secret, "")
	return f
}

// theirs is what only tenant B and the personal home have: none of it may be in
// an answer to an administrator of A.
func (f *adminThirdPartyFx) theirs(t *testing.T, r result) {
	t.Helper()
	for _, s := range []string{"bee.example", "home.example", f.tenB, f.spaceB, f.userB, mustUserID(t, f.a, "root"), "mem-b", "Member B"} {
		if strings.Contains(r.raw, s) {
			t.Fatalf("an answer names %q: %s", s, r.raw)
		}
	}
}

func (f *adminThirdPartyFx) live(t *testing.T, g granted, want bool) {
	t.Helper()
	r := f.a.bearer(g.access, "").rpc("tools/list", nil)
	if (r.code == 200) != want {
		t.Fatalf("live %v: %d %s", want, r.code, r.raw)
	}
}

func appsOf(t *testing.T, r result) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, m := range objects(t, r.body["items"]) {
		out[m["app"].(string)] = m
	}
	return out
}

func TestWhoReachesTheAdministrationOfApps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newAdminThirdPartyFx(t, a)
		id := grantOf(t, f.memB, "bee.example")["id"].(string)
		rootID := grantOf(t, f.root, "home.example")["id"].(string)
		routes := []struct {
			method, path string
			body         any
		}{
			{"GET", "/api/admin/third-party/apps", nil},
			{"GET", "/api/admin/grants", nil},
			{"GET", "/api/admin/tokens", nil},
			{"GET", "/api/admin/third-party/policy", nil},
			{"POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}},
			{"POST", "/api/admin/tokens/revoke", map[string]any{"all": true}},
			{"DELETE", "/api/admin/grants/" + id, map[string]any{}},
			{"DELETE", "/api/admin/tokens/x", map[string]any{}},
		}
		phone := a.signInApp(t, "adm-a")
		for _, r := range routes {
			a.newClient("").do(r.method, r.path, r.body).want(t, 401, "unauthenticated")
			f.memA.do(r.method, r.path, r.body).want(t, 403, "forbidden")
			f.token.do(r.method, r.path, r.body).want(t, 403, "token_scope")
			if got := f.oauth().do(r.method, r.path, r.body); got.code != 403 {
				t.Fatal(r.method, r.path, got.code, got.raw)
			}
			var body io.Reader
			if r.body != nil {
				body = strings.NewReader(`{"all":true}`)
			}
			if got := phone.send(r.method, r.path, "application/json", body); got.code != 403 {
				t.Fatal(r.method, r.path, got.code, string(got.raw))
			}
		}
		// Another organization is not there for an administrator, and nor is what is bound to it.
		for _, p := range []string{"/api/admin/third-party/apps", "/api/admin/grants", "/api/admin/tokens", "/api/admin/third-party/policy"} {
			f.admA.do("GET", p+"?tenant="+f.tenB, nil).want(t, 404, "not_found")
			f.theirs(t, f.admA.do("GET", p, nil).want(t, 200, ""))
		}
		for _, p := range []string{"/api/admin/third-party/disconnect", "/api/admin/tokens/revoke"} {
			f.admA.do("POST", p+"?tenant="+f.tenB, map[string]any{"all": true}).want(t, 404, "not_found")
		}
		f.admA.do("DELETE", "/api/admin/grants/"+id, nil).want(t, 404, "not_found")
		f.admA.do("DELETE", "/api/admin/grants/"+rootID, nil).want(t, 404, "not_found")
		for _, q := range []string{"?user=" + f.userB, "?user=" + mustUserID(t, a, "root"), "?app=bee.example", "?q=mem-b", "?space=" + f.spaceB} {
			if got := f.admA.do("GET", "/api/admin/grants"+q, nil).want(t, 200, ""); len(objects(t, got.body["items"])) != 0 {
				t.Fatal(q, got.raw)
			}
		}
		got := f.admA.do("GET", "/api/admin/third-party/apps?user="+f.userB, nil).want(t, 200, "")
		if len(objects(t, got.body["items"])) != 0 || fmt.Sprint(got.body["total"]) != "map[apps:0 grants:0 people:0]" {
			t.Fatal(got.raw)
		}
		// Naming what is not theirs ends nothing, and says nothing of it.
		for _, body := range []map[string]any{{"user": f.userB}, {"app": "bee.example"}, {"app": "home.example"}, {"user": "nobody"}} {
			r := f.admA.do("POST", "/api/admin/third-party/disconnect", body).want(t, 200, "")
			if r.body["ended"] != float64(0) || r.body["people"] != float64(0) || r.body["kept"] != float64(0) {
				t.Fatal(body, r.raw)
			}
		}
		if r := f.admA.do("POST", "/api/admin/tokens/revoke", map[string]any{"user": f.userB}).want(t, 200, ""); r.body["ended"] != float64(0) {
			t.Fatal(r.raw)
		}
		f.live(t, f.b1, true)
		f.live(t, f.h1, true)
		f.memBToken.do("GET", spacePath(f.spaceB)+"/pages", nil).want(t, 200, "")
		// The site's administrator sees all of it, or one organization's.
		if got := appsOf(t, f.root.do("GET", "/api/admin/third-party/apps", nil).want(t, 200, "")); got["bee.example"] == nil || got["one.example"] == nil || got["home.example"] == nil {
			t.Fatal(got)
		}
		if got := appsOf(t, f.root.do("GET", "/api/admin/third-party/apps?tenant="+f.tenB, nil).want(t, 200, "")); len(got) != 2 || got["bee.example"] == nil || got["one.example"] != nil {
			t.Fatal(got)
		}
		f.admB.do("DELETE", "/api/admin/grants/"+id, nil).want(t, 204, "")
		f.live(t, f.b1, false)
	})
}

func TestTheListOfConnectedApps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newAdminThirdPartyFx(t, a)
		grantAt(t, a, f.admA, "one.example", "read", f.spaceA)
		grantAt(t, a, f.memA, "two.example", "read", f.spaceA)
		f.org(t, "thirdParty.apps", map[string]any{"mode": "any", "block": []any{"two.example"}})
		r := f.admA.do("GET", "/api/admin/third-party/apps?sort=people", nil).want(t, 200, "")
		items := objects(t, r.body["items"])
		if len(items) != 3 || items[0]["app"] != "one.example" || items[0]["people"] != float64(2) || items[0]["grants"] != float64(2) {
			t.Fatal(r.raw)
		}
		if items[0]["allowed"] != true || items[0]["blockedBy"] != nil || fmt.Sprint(items[0]["names"]) != "[Helper at one.example]" || items[0]["lastUsed"] == nil {
			t.Fatal(r.raw)
		}
		two := appsOf(t, r)["two.example"]
		if two["allowed"] != false || two["blockedBy"] != "tenant" {
			t.Fatal(two)
		}
		if fmt.Sprint(r.body["total"]) != "map[apps:3 grants:4 people:2]" {
			t.Fatal(r.raw)
		}
		for _, sort := range []string{"people", "used", "app"} {
			var seen []string
			cursor := ""
			for range 5 {
				p := f.admA.do("GET", "/api/admin/third-party/apps?limit=1&sort="+sort+"&cursor="+cursor, nil).want(t, 200, "")
				for _, m := range objects(t, p.body["items"]) {
					seen = append(seen, m["app"].(string))
				}
				if cursor, _ = p.body["next"].(string); cursor == "" {
					break
				}
			}
			if len(seen) != 3 {
				t.Fatal(sort, seen)
			}
		}
		if got := appsOf(t, f.admA.do("GET", "/api/admin/third-party/apps?q=TWO", nil).want(t, 200, "")); len(got) != 1 || got["two.example"] == nil {
			t.Fatal(got)
		}
		for _, bad := range []string{"limit=0", "limit=201", "sort=x", "cursor=!!"} {
			f.admA.do("GET", "/api/admin/third-party/apps?"+bad, nil).want(t, 400, "invalid")
		}
		g := f.admA.do("GET", "/api/admin/grants?app=two.example", nil).want(t, 200, "")
		row := objects(t, g.body["items"])
		if len(row) != 1 || row[0]["effective"] != "off" || row[0]["reason"] != "app_not_allowed" || row[0]["owner"].(map[string]any)["username"] != "mem-a" {
			t.Fatal(g.raw)
		}
		if got := f.admA.do("GET", "/api/admin/grants?q=member+a&space="+f.spaceA, nil).want(t, 200, ""); len(objects(t, got.body["items"])) != 3 {
			t.Fatal(got.raw)
		}
	})
}

func toldOf(t *testing.T, c *client) []map[string]any {
	t.Helper()
	all, _, _ := noteItems(t, c, "?limit=100")
	var out []map[string]any
	for _, n := range all {
		if n["kind"] == "app_disconnected" {
			out = append(out, n)
		}
	}
	return out
}

func TestAnAdministratorDisconnects(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newAdminThirdPartyFx(t, a)
		grantAt(t, a, f.memA, "two.example", "read", f.spaceA)
		for _, body := range []map[string]any{{}, {"all": true, "app": "one.example"}, {"all": true, "user": f.userA}, {"user": f.userA, "block": true}, {"all": false}, {"app": "https://one.example/x"}} {
			f.admA.do("POST", "/api/admin/third-party/disconnect", body).want(t, 400, "invalid")
		}
		// The site keeps organizations from writing their list: nothing is ended.
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"value": map[string]any{"mode": "any", "allow": []any{}, "block": []any{}},
			"base": map[string]any{"mode": "any", "allow": []any{}, "block": []any{}}, "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"app": "one.example", "block": true}); r.code < 400 {
			t.Fatal(r.raw)
		}
		f.live(t, f.a1, true)
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"lower": map[string]any{"mode": "allow"}}).want(t, 200, "")

		r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"app": "ONE.example", "block": true}).want(t, 200, "")
		if r.body["ended"] != float64(1) || r.body["people"] != float64(1) || r.body["kept"] != float64(0) {
			t.Fatal(r.raw)
		}
		f.live(t, f.a1, false)
		rules := f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "").raw
		if !strings.Contains(rules, `"one.example"`) {
			t.Fatal(rules)
		}
		if r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"app": "one.example", "block": true}).want(t, 200, ""); r.body["ended"] != float64(0) {
			t.Fatal(r.raw)
		}
		n := toldOf(t, f.memA)
		if len(n) != 1 {
			t.Fatal(n)
		}
		p := n[0]["payload"].(map[string]any)
		if n[0]["ref"] != f.tenA || p["by"] != "admin" || fmt.Sprint(p["apps"]) != "[one.example]" || p["tokens"] != float64(0) || p["blocked"] != true || p["tenant"] != "Globex" {
			t.Fatal(n[0])
		}

		if r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(2) {
			t.Fatal(r.raw) // the fixture's grant of @local and the one of two.example
		}
		if n := toldOf(t, f.memA); len(n) != 2 {
			t.Fatal(n)
		}
		rows := f.root.do("GET", "/api/admin/audit?kind=grant_revoked", nil).want(t, 200, "").raw
		if strings.Count(rows, `"by":"admin"`) != 3 || !strings.Contains(rows, `"app":"two.example"`) {
			t.Fatal(rows)
		}

		if r := f.admA.do("POST", "/api/admin/tokens/revoke", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(2) || r.body["people"] != float64(1) {
			t.Fatal(r.raw)
		}
		f.token.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 401, "token_revoked")
		f.memBToken.do("GET", spacePath(f.spaceB)+"/pages", nil).want(t, 200, "")
		if r := f.admA.do("POST", "/api/admin/tokens/revoke", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(0) {
			t.Fatal(r.raw)
		}
		if n := toldOf(t, f.memA); len(n) != 3 || n[0]["payload"].(map[string]any)["tokens"] != float64(2) {
			t.Fatal(n)
		}
		if rows := f.root.do("GET", "/api/admin/audit?kind=token_revoked", nil).want(t, 200, "").raw; !strings.Contains(rows, `"by":"admin"`) {
			t.Fatal(rows)
		}
		for _, body := range []map[string]any{{}, {"all": true, "user": f.userA}} {
			f.admA.do("POST", "/api/admin/tokens/revoke", body).want(t, 400, "invalid")
		}
	})
}

func TestASiteAdministratorsGrantsAreKept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newAdminThirdPartyFx(t, a)
		f.root.do("PATCH", "/api/users/"+f.userA, map[string]any{"siteAdmin": true, "role": "admin"}).want(t, 200, "")
		id := grantOf(t, f.memA, "one.example")["id"].(string)
		f.admA.do("DELETE", "/api/admin/grants/"+id, nil).want(t, 403, "forbidden")
		r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}).want(t, 200, "")
		if r.body["ended"] != float64(0) || r.body["kept"] != float64(2) {
			t.Fatal(r.raw)
		}
		if r := f.admA.do("POST", "/api/admin/tokens/revoke", map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(0) || r.body["kept"] != float64(2) {
			t.Fatal(r.raw)
		}
		f.live(t, f.a1, true)
		if r := f.root.do("POST", "/api/admin/third-party/disconnect?tenant="+f.tenA, map[string]any{"all": true}).want(t, 200, ""); r.body["ended"] != float64(2) || r.body["kept"] != float64(0) {
			t.Fatal(r.raw)
		}
	})
}

func TestThePolicyInOneAnswer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"value": map[string]any{"mode": "any", "block": []any{"bad.example"}}, "base": map[string]any{"mode": "any", "allow": []any{}, "block": []any{}}}).want(t, 200, "")
		f.org(t, "thirdParty.apps", map[string]any{"mode": "listed", "allow": []any{"good.example"}})
		keys := func(r result) map[string]map[string]any {
			out := map[string]map[string]any{}
			for _, m := range objects(t, r.body["settings"]) {
				out[m["key"].(string)] = m
			}
			if len(out) != 5 {
				t.Fatal(r.raw)
			}
			return out
		}
		r := f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "")
		got := keys(r)
		if got["thirdParty.access"]["effective"] != "write" || got["thirdParty.access"]["editable"] != true {
			t.Fatal(r.raw)
		}
		if fmt.Sprint(got["thirdParty.apps"]["entries"]) != "[map[app:bad.example by:site list:block] map[app:good.example by:tenant list:allow]]" {
			t.Fatal(got["thirdParty.apps"]["entries"])
		}
		if fmt.Sprint(got["thirdParty.apps"]["limit"]) != "map[mode:any]" {
			t.Fatal(got["thirdParty.apps"]["limit"])
		}
		f.root.do("PUT", "/api/admin/settings/tokens.access", map[string]any{"lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if got := keys(f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "")); got["tokens.access"]["editable"] != false || got["tokens.access"]["reason"] == nil {
			t.Fatal(got["tokens.access"])
		}
		site := keys(f.root.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, ""))
		if site["thirdParty.apps"]["limit"] != nil {
			t.Fatal(site["thirdParty.apps"]["limit"])
		}
		if site["thirdParty.apps"]["editable"] != true || fmt.Sprint(site["thirdParty.apps"]["entries"]) != "[map[app:bad.example by:site list:block]]" {
			t.Fatal(site["thirdParty.apps"])
		}
		// A rule of the site for this organization stands in place of the site's own list.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/thirdParty.apps", map[string]any{"siteRule": map[string]any{"value": map[string]any{"mode": "listed", "allow": []any{"only.example"}, "block": []any{}}}}).want(t, 200, "")
		ruled := keys(f.root.do("GET", "/api/admin/third-party/policy?tenant="+f.tenA, nil).want(t, 200, ""))
		if fmt.Sprint(ruled["thirdParty.apps"]["limit"]) != "map[mode:listed]" || fmt.Sprint(ruled["thirdParty.apps"]["entries"]) != "[map[app:only.example by:site list:allow] map[app:good.example by:tenant list:allow]]" {
			t.Fatal(ruled["thirdParty.apps"])
		}
		f.root.do("GET", "/api/admin/third-party/policy?tenant=nothing", nil).want(t, 404, "not_found")
	})
}

// crowd adds people of tenant A, each a member of Space A with a grant of it.
func crowd(t *testing.T, a *acc, f *thirdPartyFx, from, to int) {
	t.Helper()
	ctx := context.Background()
	now := a.clock.Now()
	err := a.st.Tx(ctx, func(q store.Q) error {
		for i := from; i < to; i++ {
			id := fmt.Sprintf("CR%08d", i)
			if err := store.InsertUser(ctx, q, store.User{ID: id, Username: "crowd" + id, Name: "Crowd " + id, Role: "member", Created: now}); err != nil {
				return err
			}
			if _, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: f.tenA, User: id, Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
				return err
			}
			if err := store.AddMember(ctx, q, f.spaceA, id, "editor", now); err != nil {
				return err
			}
			if err := store.InsertOAuthGrant(ctx, q, store.OAuthGrant{ID: "G" + id, UserID: id, TenantID: f.tenA, ClientID: "c", ClientName: "Crowd", App: fmt.Sprintf("app%d.example", i%7),
				Access: "write", Resource: mcpRes, Created: now.Add(time.Duration(i-1000) * time.Millisecond), LastUsed: now, RefreshHash: id, Spaces: []store.TokenSpace{{ID: f.spaceA}}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// statements is how many statements the database is asked for one GET, once the
// settings and the caller are already in memory.
func statements(t *testing.T, a *acc, c *client, path string) int64 {
	t.Helper()
	c.do("GET", path, nil).want(t, 200, "")
	var n atomic.Int64
	a.st.ObserveQueries(func(string) { n.Add(1) })
	defer a.st.ObserveQueries(nil)
	c.do("GET", path, nil).want(t, 200, "")
	return n.Load()
}

func TestTheListsAskNoMoreOfTheDatabaseForMorePeople(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		crowd(t, a, f, 0, 3)
		type ask struct {
			c    *client
			path string
		}
		asks := []ask{
			{f.admA, "/api/admin/third-party/apps?limit=200"},
			{f.admA, "/api/admin/third-party/apps?q=crowd&sort=used"},
			{f.admA, "/api/admin/grants?limit=200"},
			{f.admA, "/api/admin/grants?q=crowd&space=" + f.spaceA},
			{f.admA, spacePath(f.spaceA) + "/third-party"},
			{f.admA, spacePath(f.spaceA) + "/third-party/grants?limit=200"},
		}
		few := make([]int64, len(asks))
		for i, x := range asks {
			few[i] = statements(t, a, x.c, x.path)
		}
		crowd(t, a, f, 3, 300)
		for i, x := range asks {
			if got := statements(t, a, x.c, x.path); got != few[i] {
				t.Errorf("%s: %d statements for 3 people, %d for 300", x.path, few[i], got)
			}
		}
		r := f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"all": true}).want(t, 200, "")
		if r.body["ended"].(float64) != 301 {
			t.Fatal(r.raw)
		}
	})
}

func TestATokenPastTheAgeLimitIsNotOneOfTheLiveOnes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		ctx := context.Background()
		made := a.clock.Now().Add(-48 * time.Hour)
		for i := range 49 { // and the fixture's one
			id := fmt.Sprintf("OLD%07d", i)
			if err := store.InsertAPIToken(ctx, a.st.Q(), store.APIToken{ID: id, UserID: f.userA, TenantID: f.tenA, Name: id, Prefix: id, Hash: id, Access: "read", Created: made, Spaces: []store.TokenSpace{{ID: f.spaceA}}}); err != nil {
				t.Fatal(err)
			}
		}
		body := map[string]any{"name": "n", "spaces": []string{f.spaceA}}
		f.memA.do("POST", "/api/account/tokens", body).want(t, 400, "token_limit")
		f.org(t, "tokens.maxDays", 1)
		f.memA.do("POST", "/api/account/tokens", body).want(t, 201, "")
	})
}

func TestAnAppIsBlockedWhileTheListIsWritten(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		var wg sync.WaitGroup
		codes := make([]int, 8)
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = f.admA.do("POST", "/api/admin/third-party/disconnect", map[string]any{"app": fmt.Sprintf("b%d.example", i), "block": true}).code
			}()
		}
		wg.Wait()
		got := f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "").raw
		for i, code := range codes {
			if code != 200 || !strings.Contains(got, fmt.Sprintf(`"b%d.example"`, i)) {
				t.Fatal(codes, got)
			}
		}
	})
}
