package api_test

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

// A person's connected apps and the consent page (Core's docs/api.md, "Third-party apps
// and tokens: who limits them, who disconnects them").

// grantAt is grant for an app whose answer goes to host: a grant of that app.
func grantAt(t *testing.T, a *acc, c *client, host, access string, spaces ...string) granted {
	t.Helper()
	cb := "https://" + host + "/cb"
	cid := registerClient(t, a, "Helper at "+host, cb)
	v, ch := pkcePair("a")
	p := params(cid, ch)
	p.redirect = cb
	code := approve(t, c, p, access, spaces...)
	r := form(t, a, "grant_type", "authorization_code", "client_id", cid, "code", code, "redirect_uri", cb, "code_verifier", v, "resource", mcpRes).want(t, 200, "")
	return granted{cid: cid, access: r.body["access_token"].(string), refresh: r.body["refresh_token"].(string), verifier: v}
}

// objects are the objects of a list in an answer.
func objects(t *testing.T, v any) []map[string]any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("not a list: %v", v)
	}
	out := make([]map[string]any, len(l))
	for i, x := range l {
		out[i] = x.(map[string]any)
	}
	return out
}

func byID(t *testing.T, v any, id string) map[string]any {
	t.Helper()
	for _, m := range objects(t, v) {
		if m["id"] == id {
			return m
		}
	}
	t.Fatalf("no %s in %v", id, v)
	return nil
}

func myGrants(t *testing.T, c *client) []map[string]any {
	t.Helper()
	return objects(t, c.do("GET", "/api/account/grants", nil).want(t, 200, "").body["grants"])
}

func grantOf(t *testing.T, c *client, app string) map[string]any {
	t.Helper()
	for _, g := range myGrants(t, c) {
		if g["app"] == app {
			return g
		}
	}
	t.Fatalf("no grant of %q", app)
	return nil
}

func isGrant(t *testing.T, g map[string]any, access, effective, reason string) {
	t.Helper()
	got, _ := g["reason"].(string)
	if g["access"] != access || g["effective"] != effective || got != reason {
		t.Fatalf("want %s/%s/%q: %v", access, effective, reason, g)
	}
}

func TestAGrantSaysWhatItCanDoNow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		grantAt(t, a, f.memA, "one.example", "write", f.spaceA, f.own)
		g := grantOf(t, f.memA, "one.example")
		isGrant(t, g, "write", "write", "")
		if g["tenant"] != f.tenA || g["ends"] != nil {
			t.Fatal(g)
		}
		for _, sp := range objects(t, g["spaces"]) {
			if sp["effective"] != "write" || sp["name"] == "" {
				t.Fatal(sp)
			}
		}
		f.org(t, "thirdParty.maxDays", 30)
		if g := grantOf(t, f.memA, "one.example"); g["ends"] == nil {
			t.Fatal(g)
		}
		f.org(t, "thirdParty.access", "read")
		isGrant(t, grantOf(t, f.memA, "one.example"), "write", "read", "third_party_read")
		f.org(t, "thirdParty.apps", map[string]any{"mode": "any", "block": []any{"one.example"}})
		isGrant(t, grantOf(t, f.memA, "one.example"), "write", "off", "app_not_allowed")
		f.org(t, "thirdParty.apps", nil)
		f.org(t, "thirdParty.access", "off")
		isGrant(t, grantOf(t, f.memA, "one.example"), "write", "off", "third_party_off")
		f.org(t, "thirdParty.access", nil)

		f.space(t, f.spaceA, "off")
		g = grantOf(t, f.memA, "one.example")
		isGrant(t, g, "write", "write", "")
		if byID(t, g["spaces"], f.spaceA)["effective"] != "off" || byID(t, g["spaces"], f.own)["effective"] != "write" {
			t.Fatal(g)
		}
		f.space(t, f.own, "read")
		isGrant(t, grantOf(t, f.memA, "one.example"), "write", "read", "third_party_read")
		f.space(t, f.spaceA, nil)
		f.space(t, f.own, nil)

		f.set(t, "off")
		isGrant(t, grantOf(t, f.memA, "one.example"), "write", "off", "export")
	})
}

func TestAPersonMakesAGrantSmallerAndEndsGrants(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		one := grantAt(t, a, f.memA, "one.example", "write", f.spaceA, f.own)
		grantAt(t, a, f.memA, "one.example", "read", f.own)
		grantAt(t, a, f.memA, "two.example", "read", f.own)
		var id string
		for _, g := range myGrants(t, f.memA) {
			if g["app"] == "one.example" && g["access"] == "write" {
				id = g["id"].(string)
			}
		}
		path := "/api/account/grants/" + id
		use := a.bearer(one.access, "")
		f.write(use, f.spaceA).ok(t)

		f.admA.do("PATCH", path, map[string]any{"access": "read"}).want(t, 404, "not_found")
		a.bearer(one.access, "").do("PATCH", path, map[string]any{"access": "read"}).want(t, 403, "token_scope")
		f.token.do("PATCH", path, map[string]any{"access": "read"}).want(t, 403, "token_scope")
		f.token.do("DELETE", "/api/account/grants", nil).want(t, 403, "token_scope")
		f.memA.do("PATCH", path, map[string]any{"spaces": []string{}}).want(t, 400, "invalid")
		f.memA.do("PATCH", path, map[string]any{"spaces": []string{f.other}}).want(t, 400, "invalid")
		f.memA.do("PATCH", path, map[string]any{"access": "all"}).want(t, 400, "invalid")

		g := f.memA.do("PATCH", path, map[string]any{"spaces": []string{f.own}}).want(t, 200, "").body
		if got := listedIDs(t, g["spaces"]); !slices.Equal(got, []string{f.own}) {
			t.Fatal(g)
		}
		use.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).refused(t, "token_scope")
		f.write(use, f.own).ok(t)
		g = f.memA.do("PATCH", path, map[string]any{"access": "read"}).want(t, 200, "").body
		isGrant(t, g, "read", "read", "")
		f.write(use, f.own).refused(t, "token_scope")
		f.memA.do("PATCH", path, map[string]any{"access": "write"}).want(t, 400, "invalid")

		rows := f.root.do("GET", "/api/admin/audit?kind=grant_reduced", nil).want(t, 200, "").raw
		for _, want := range []string{`"grant":"` + id + `"`, `"app":"one.example"`, `"by":"user"`, `"access":"write"`, f.spaceA} {
			if !strings.Contains(rows, want) {
				t.Fatalf("no %s in %s", want, rows)
			}
		}

		r := f.memA.do("DELETE", "/api/account/grants?app=one.example", nil).want(t, 200, "")
		if r.body["ended"] != float64(2) {
			t.Fatal(r.raw)
		}
		use.rpc("tools/list", nil).want(t, 401, "token_revoked")
		if r := f.memA.do("DELETE", "/api/account/grants?app=one.example", nil).want(t, 200, ""); r.body["ended"] != float64(0) {
			t.Fatal(r.raw)
		}
		// Every app: the fixture's own grant and the one of two.example.
		if r := f.memA.do("DELETE", "/api/account/grants", nil).want(t, 200, ""); r.body["ended"] != float64(2) || len(myGrants(t, f.memA)) != 0 {
			t.Fatal(r.raw)
		}
		// Nobody is told of what they ended themselves.
		if n := toldOf(t, f.memA); len(n) != 0 {
			t.Fatal(n)
		}
	})
}

func consentOf(t *testing.T, c *client, p authParams) (string, result) {
	t.Helper()
	req := startConsent(t, c, p)
	return req, c.do("GET", "/api/oauth/consent?req="+url.QueryEscape(req), nil).want(t, 200, "")
}

func TestTheConsentPageSaysWhatMayBeApproved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		p := params(cid, ch)
		at := func(key, id string, r result) (string, string) {
			m := byID(t, r.body[key], id)
			reason, _ := m["reason"].(string)
			return m["access"].(string), reason
		}
		check := func(r result, key, id, access, reason string) {
			t.Helper()
			if got, why := at(key, id, r); got != access || why != reason {
				t.Fatalf("%s %s: %s %q, want %s %q: %s", key, id, got, why, access, reason, r.raw)
			}
		}

		_, r := consentOf(t, f.memA, p)
		if r.body["app"] != "@local" || r.body["maxDays"] != nil {
			t.Fatal(r.raw)
		}
		check(r, "tenants", f.tenA, "write", "")
		check(r, "spaces", f.spaceA, "write", "")

		f.org(t, "thirdParty.maxDays", 90)
		f.org(t, "thirdParty.access", "read")
		req, r := consentOf(t, f.memA, p)
		check(r, "tenants", f.tenA, "read", "third_party_read")
		check(r, "spaces", f.spaceA, "read", "third_party_read")
		if r.body["maxDays"] != float64(90) || byID(t, r.body["tenants"], f.tenA)["maxDays"] != float64(90) {
			t.Fatal(r.raw)
		}
		// More than the level allows is not refused: the level narrows it.
		decide(t, f.memA, req, true, "write", f.spaceA).want(t, 200, "")
		f.org(t, "thirdParty.access", nil)

		f.space(t, f.spaceA, "off")
		req, r = consentOf(t, f.memA, p)
		check(r, "spaces", f.spaceA, "off", "third_party_off")
		check(r, "spaces", f.own, "write", "")
		decide(t, f.memA, req, true, "write", f.spaceA).want(t, 400, "invalid")
		f.space(t, f.spaceA, nil)

		f.org(t, "thirdParty.apps", map[string]any{"mode": "listed", "allow": []any{}})
		req, r = consentOf(t, f.memA, p)
		check(r, "tenants", f.tenA, "off", "app_not_allowed")
		check(r, "spaces", f.own, "off", "app_not_allowed")
		if byID(t, r.body["tenants"], f.tenA)["enabled"] != false {
			t.Fatal(r.raw)
		}
		if got := decide(t, f.memA, req, true, "write", f.own).want(t, 403, "app_not_allowed"); got.body["app"] != "@local" {
			t.Fatal(got.raw)
		}
		f.org(t, "thirdParty.apps", nil)

		f.set(t, "off")
		req, r = consentOf(t, f.memA, p)
		check(r, "spaces", f.spaceA, "off", "export")
		if byID(t, r.body["spaces"], f.spaceA)["canExport"] != false {
			t.Fatal(r.raw)
		}
		decide(t, f.memA, req, true, "write", f.spaceA).want(t, 403, "export_forbidden")
		f.set(t, "readers")

		// Off for the organization: the page is reached and says why, and nothing can be approved there.
		f.org(t, "thirdParty.access", "off")
		req, r = consentOf(t, f.memA, p)
		check(r, "tenants", f.tenA, "off", "third_party_off")
		check(r, "spaces", f.own, "off", "third_party_off")
		if got := decide(t, f.memA, req, true, "write", f.own).want(t, 403, "feature_off"); got.body["feature"] != "thirdParty.access" {
			t.Fatal(got.raw)
		}
	})
}

func TestNothingOfAnOrganisationIsListedForConsentWithoutItsProof(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.passkeyRoles", map[string]any{"value": []string{"member"}}).want(t, 200, "")
		f.memB.headers[tenantHeader] = store.DefaultTenantID
		req, r := consentOf(t, f.memB, params(cid, ch))
		m := byID(t, r.body["tenants"], f.tenB)
		if m["reason"] != "sso" || m["enabled"] != false || m["access"] != "off" {
			t.Fatal(m)
		}
		if strings.Contains(r.raw, f.spaceB) || strings.Contains(r.raw, "Space B") {
			t.Fatal(r.raw)
		}
		got := f.memB.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "access": "read", "spaces": []string{f.spaceB}, "tenant": f.tenB})
		if got.code < 400 {
			t.Fatal(got.raw)
		}
	})
}
