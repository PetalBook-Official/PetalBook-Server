package api_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

// The current organisation (3.7, PR 5): the request's X-PetalBook-Tenant, the
// session's fallback, and the tenant a token or a grant is bound to.

const tenantHeader = "X-PetalBook-Tenant"

// spaceNames are the names in the answer of GET /api/spaces.
func spaceNames(r result) []string {
	var out []string
	for _, s := range r.body["spaces"].([]any) {
		out = append(out, s.(map[string]any)["name"].(string))
	}
	return out
}

func sameNames(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func spaceTenant(t *testing.T, a *acc, id string) string {
	t.Helper()
	var tenant string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM spaces WHERE id = ?`, id).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	return tenant
}

// dualSpaces makes the dual person's spaces: one in A, one in B, and returns their personal one, at home.
func (f *tenFx) dualSpaces(t *testing.T) (inA, inB, home string) {
	t.Helper()
	mk := func(name, tenant string) string {
		return f.dual.do("POST", "/api/spaces", map[string]any{"name": name}, tenantHeader, tenant).want(t, 201, "").body["id"].(string)
	}
	inA, inB = mk("Dual A", f.tenA), mk("Dual B", f.tenB)
	l := f.dual.do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any)
	if len(l) != 1 || l[0].(map[string]any)["personal"] != true {
		t.Fatalf("at home they have their personal space: %v", l)
	}
	return inA, inB, l[0].(map[string]any)["id"].(string)
}

func TestTheTenantHeaderDecidesWhatIsListedAndWhereASpaceIsMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, home := f.dualSpaces(t)
		if spaceTenant(t, a, inA) != f.tenA || spaceTenant(t, a, inB) != f.tenB || spaceTenant(t, a, home) != store.DefaultTenantID {
			t.Fatal("a new space is made in the current tenant")
		}
		// A person of organisations has their personal space at home, and no more: shared spaces are made in an organisation.
		f.dual.do("POST", "/api/spaces", map[string]any{"name": "Dual Home"}, tenantHeader, store.DefaultTenantID).want(t, 403, "forbidden")
		for _, c := range []struct {
			header string
			want   []string
		}{{f.tenA, []string{"Dual A"}}, {f.tenB, []string{"Dual B"}}, {store.DefaultTenantID, []string{"My notes"}},
			{"acme", []string{"Dual B"}}, // the slug names it too
			{"", []string{"Dual A"}},     // none: the organisation they administer, as before
		} {
			var r result
			if c.header == "" {
				r = f.dual.do("GET", "/api/spaces", nil)
			} else {
				r = f.dual.do("GET", "/api/spaces", nil, tenantHeader, c.header)
			}
			if got := spaceNames(r.want(t, 200, "")); !sameNames(got, c.want...) {
				t.Errorf("header %q: %v, want %v", c.header, got, c.want)
			}
		}
		// The meta (which lists spaces too) and the session follow it.
		if got := f.dual.do("GET", "/api/meta", nil, tenantHeader, f.tenB).want(t, 200, "").body["spaces"].([]any); len(got) != 1 {
			t.Errorf("meta: %v", got)
		}
		sB := f.dual.do("GET", "/api/session", nil, tenantHeader, f.tenB).want(t, 200, "").body["user"].(map[string]any)
		if sB["current"] != f.tenB || len(sB["tenants"].([]any)) != 2 {
			t.Errorf("session as B: %v", sB)
		}
		sH := f.dual.do("GET", "/api/session", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["user"].(map[string]any)
		if sH["current"] != store.DefaultTenantID {
			t.Errorf("session at home: %v", sH)
		}
		// A space route is judged by the space's own tenant, whatever the header says.
		f.dual.do("GET", "/api/spaces/"+inB+"/tree", nil, tenantHeader, f.tenA).want(t, 200, "")
	})
}

func TestATenantThePersonIsNotInAnswersAsOneThatDoesNotExist(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		made := f.admA.do("GET", "/api/spaces", nil, tenantHeader, fakeID)
		if made.code != 404 || made.body["error"] != "not_found" {
			t.Fatalf("a made-up tenant answered %d %s", made.code, made.raw)
		}
		for name, c := range map[string]*client{"administrator of A": f.admA, "member of A": f.memA} {
			if r := c.do("GET", "/api/spaces", nil, tenantHeader, f.tenB); r.code != 404 || r.raw != made.raw {
				t.Errorf("%s: B answered %d %s, a made-up tenant %s", name, r.code, r.raw, made.raw)
			}
			// By slug too: an organisation's slug is no more revealing than its id.
			if r := c.do("GET", "/api/spaces", nil, tenantHeader, "acme"); r.code != 404 || r.raw != made.raw {
				t.Errorf("%s: B by slug answered %d %s", name, r.code, r.raw)
			}
			// A write is refused before anything runs.
			before := f.countOf(`SELECT COUNT(*) FROM spaces`)
			c.do("POST", "/api/spaces", map[string]any{"name": "nope"}, tenantHeader, f.tenB).want(t, 404, "not_found")
			if f.countOf(`SELECT COUNT(*) FROM spaces`) != before {
				t.Errorf("%s made a space in B", name)
			}
		}
		// A suspended membership is not one.
		if err := a.auth.SetMemberState(context.Background(), f.tenB, f.userDual, "suspended"); err != nil {
			t.Fatal(err)
		}
		f.dual.do("GET", "/api/spaces", nil, tenantHeader, f.tenB).want(t, 404, "not_found")
		f.dual.do("GET", "/api/spaces", nil, tenantHeader, f.tenA).want(t, 200, "")
	})
}

func TestTheSessionRemembersTheCurrentTenantForRequestsThatNameNone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, _, _ := f.dualSpaces(t)
		cur := func() any {
			return f.dual.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["current"]
		}
		if cur() != f.tenA {
			t.Fatalf("by default the organisation they administer: %v", cur())
		}
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}).want(t, 200, "")
		if cur() != f.tenB {
			t.Fatalf("the session names B: %v", cur())
		}
		if got := spaceNames(f.dual.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Dual B") {
			t.Errorf("the fallback: %v", got)
		}
		// The header wins over the fallback.
		if got := spaceNames(f.dual.do("GET", "/api/spaces", nil, tenantHeader, f.tenA).want(t, 200, "")); !sameNames(got, "Dual A") {
			t.Errorf("the header: %v", got)
		}
		// The slug, and the personal home.
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": "globex"}).want(t, 200, "")
		if cur() != f.tenA {
			t.Fatal(cur())
		}
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": store.DefaultTenantID}).want(t, 200, "")
		if got := spaceNames(f.dual.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "My notes") {
			t.Errorf("at home: %v", got)
		}
		// One that is not theirs, or does not exist: 404, and the session is as it was.
		f.admA.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}).want(t, 404, "not_found")
		f.admA.do("PUT", "/api/session/tenant", map[string]any{"tenant": fakeID}).want(t, 404, "not_found")
		f.admA.do("PUT", "/api/session/tenant", map[string]any{}).want(t, 400, "invalid")
		if c := f.admA.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["current"]; c != f.tenA {
			t.Errorf("a refused switch changed the session: %v", c)
		}
		// A fallback that stopped being theirs is ignored, never an error.
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}).want(t, 200, "")
		if err := a.auth.SetMemberState(context.Background(), f.tenB, f.userDual, "suspended"); err != nil {
			t.Fatal(err)
		}
		if got := spaceNames(f.dual.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Dual A") {
			t.Errorf("a stale fallback: %v", got)
		}
		// A token cannot set it, and the route is for a session.
		_, secret := mkToken(t, f.dual, "read", nil, inA)
		a.bearer(secret, "").do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenA}).want(t, 403, "token_scope")
		a.newClient("").do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenA}).want(t, 401, "")
	})
}

func TestATokenIsBoundToOneTenant(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, home := f.dualSpaces(t)
		mk := func(body map[string]any, hdr ...string) result {
			body["name"] = "script"
			if body["access"] == nil {
				body["access"] = "write"
			}
			return f.dual.do("POST", "/api/account/tokens", body, hdr...)
		}
		// The default is the current tenant.
		tA := mk(map[string]any{"spaces": []string{inA}}, tenantHeader, f.tenA).want(t, 201, "")
		tB := mk(map[string]any{"spaces": []string{inB}}, tenantHeader, f.tenB).want(t, 201, "")
		tH := mk(map[string]any{"spaces": []string{home}, "tenant": store.DefaultTenantID}, tenantHeader, f.tenA).want(t, 201, "")
		bound := func(r result) string {
			var tenant string
			if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM api_tokens WHERE id = ?`, r.body["token"].(map[string]any)["id"].(string)).Scan(&tenant); err != nil {
				t.Fatal(err)
			}
			return tenant
		}
		if bound(tA) != f.tenA || bound(tB) != f.tenB || bound(tH) != store.DefaultTenantID {
			t.Fatalf("bound to %s %s %s", bound(tA), bound(tB), bound(tH))
		}
		// The tenant may be named (id or slug), and must be one the person is in.
		mk(map[string]any{"spaces": []string{inB}, "tenant": "acme"}, tenantHeader, f.tenA).want(t, 201, "")
		f.admA.do("POST", "/api/account/tokens", map[string]any{"name": "x", "access": "read", "spaces": []string{f.spaceA}, "tenant": f.tenB}).want(t, 404, "not_found")
		f.admA.do("POST", "/api/account/tokens", map[string]any{"name": "x", "access": "read", "spaces": []string{f.spaceA}, "tenant": fakeID}).want(t, 404, "not_found")
		// Its spaces are the tenant's: a space of another tenant is no space of this one, even for a member of both.
		mk(map[string]any{"spaces": []string{inB}, "tenant": f.tenA}).want(t, 404, "not_found")
		mk(map[string]any{"spaces": []string{inA, inB}}, tenantHeader, f.tenA).want(t, 404, "not_found")
		mk(map[string]any{"spaces": []string{home}, "tenant": f.tenA}).want(t, 404, "not_found")

		secA := tA.body["secret"].(string)
		cA := a.bearer(secA, "")
		if got := spaceNames(cA.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Dual A") {
			t.Errorf("the token of A lists %v", got)
		}
		// A header cannot change the tenant it acts in: its own, or 404.
		cA.do("GET", "/api/spaces", nil, tenantHeader, f.tenA).want(t, 200, "")
		cA.do("GET", "/api/spaces", nil, tenantHeader, "globex").want(t, 200, "")
		cA.do("GET", "/api/spaces", nil, tenantHeader, f.tenB).want(t, 404, "not_found")
		cA.do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID).want(t, 404, "not_found")
		cA.do("GET", spacePath(inA)+"/tree", nil, tenantHeader, f.tenB).want(t, 404, "not_found")
		// The session says what it acts in.
		if c := cA.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["current"]; c != f.tenA {
			t.Errorf("a token's current tenant is its own: %v", c)
		}
		// A space of another tenant is out of reach, though its owner is a member of both: the token names no
		// such space, and one that a row names anyway (a token written before the rule) answers 404.
		cA.do("GET", spacePath(inB)+"/tree", nil).want(t, 403, "token_scope")
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE api_tokens SET tenant_id = ? WHERE id = ?`, f.tenA, tB.body["token"].(map[string]any)["id"]); err != nil {
			t.Fatal(err)
		}
		cB := a.bearer(tB.body["secret"].(string), "")
		cB.do("GET", spacePath(inB)+"/tree", nil).want(t, 404, "not_found")
		cB.do("GET", spacePath(inB)+"/pages", nil).want(t, 404, "not_found")
		if got := spaceNames(cB.do("GET", "/api/spaces", nil).want(t, 200, "")); len(got) != 0 {
			t.Errorf("a token bound to A lists a space of B: %v", got)
		}
	})
}

func TestATokenOfATenantWithTokensOffAnswersFeatureOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, _ := f.dualSpaces(t)
		_, secA := mkToken(t, f.dual, "read", nil, inA)
		r := f.dual.do("POST", "/api/account/tokens", map[string]any{"name": "b", "access": "read", "spaces": []string{inB}, "tenant": f.tenB}).want(t, 201, "")
		secB := r.body["secret"].(string)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.tokens", map[string]any{"value": false}).want(t, 200, "")
		// B's token is refused for B's switch; A's is not, and the person's current tenant does not matter.
		off := a.bearer(secB, "").do("GET", spacePath(inB)+"/tree", nil)
		if off.code != 403 || off.body["error"] != "feature_off" || off.body["feature"] != "features.tokens" {
			t.Fatalf("%d %s", off.code, off.raw)
		}
		a.bearer(secA, "").do("GET", spacePath(inA)+"/tree", nil).want(t, 200, "")
		// Making one in B is refused the same way, from any current tenant.
		f.dual.do("POST", "/api/account/tokens", map[string]any{"name": "b2", "access": "read", "spaces": []string{inB}, "tenant": f.tenB}, tenantHeader, f.tenA).want(t, 403, "feature_off")
	})
}

func TestMCPFollowsTheTenantOfTheToken(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, _ := f.dualSpaces(t)
		names := func(c *client) []string {
			var out []string
			for _, s := range c.tool("spaces_list", nil).ok(t).out["spaces"].([]any) {
				out = append(out, s.(map[string]any)["name"].(string))
			}
			return out
		}
		_, secA := mkToken(t, f.dual, "write", nil, inA)
		rB := f.dual.do("POST", "/api/account/tokens", map[string]any{"name": "b", "access": "write", "spaces": []string{inB}, "tenant": f.tenB}).want(t, 201, "")
		if got := names(a.bearer(secA, "")); !sameNames(got, "Dual A") {
			t.Errorf("A's token: %v", got)
		}
		// A token of B whose row says A (written before the rule) sees nothing of B in MCP, and cannot read it.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE api_tokens SET tenant_id = ? WHERE id = ?`, f.tenA, rB.body["token"].(map[string]any)["id"]); err != nil {
			t.Fatal(err)
		}
		cB := a.bearer(rB.body["secret"].(string), "")
		if got := names(cB); len(got) != 0 {
			t.Errorf("a token of A lists a space of B over MCP: %v", got)
		}
		cB.tool("folders_list", map[string]any{"space": inB}).refused(t, "not_found")
		// A tenant with MCP off: its tokens are refused with feature_off.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/features.mcp", map[string]any{"value": false}).want(t, 200, "")
		off := a.bearer(secA, "").tool("spaces_list", nil)
		if off.r.code != 403 || off.r.body["error"] != "feature_off" || off.r.body["feature"] != "features.mcp" {
			t.Fatalf("%d %s", off.r.code, off.r.raw)
		}
	})
}

func TestAnOAuthGrantIsBoundToTheOrganisationChosenAtConsent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, home := f.dualSpaces(t)
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		req := startConsent(t, f.dual, params(cid, ch))
		// The page lists the places the grant may be bound to, and each space with its tenant.
		info := f.dual.do("GET", "/api/oauth/consent?req="+req, nil, tenantHeader, f.tenB).want(t, 200, "").body
		if info["tenant"] != f.tenB {
			t.Errorf("the default is the current tenant: %v", info["tenant"])
		}
		ts := map[string]bool{}
		for _, x := range info["tenants"].([]any) {
			ts[x.(map[string]any)["id"].(string)] = true
		}
		if len(ts) != 3 || !ts[f.tenA] || !ts[f.tenB] || !ts[store.DefaultTenantID] {
			t.Errorf("tenants: %v", info["tenants"])
		}
		for _, x := range info["spaces"].([]any) {
			m := x.(map[string]any)
			want := map[string]string{inA: f.tenA, inB: f.tenB, home: store.DefaultTenantID}[m["id"].(string)]
			if m["tenant"] != want {
				t.Errorf("space %v is in %v, said %v", m["id"], want, m["tenant"])
			}
		}
		// The choice is the person's; a space of another tenant, or a tenant that is not theirs, is refused.
		dec := func(c *client, tenant string, spaces ...string) result {
			return c.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": spaces, "access": "write", "tenant": tenant})
		}
		dec(f.dual, f.tenB, inA).want(t, 400, "invalid")
		dec(f.dual, fakeID, inB).want(t, 404, "not_found")
		dec(f.admA, f.tenB, f.spaceA).want(t, 404, "not_found")
		r := dec(f.dual, f.tenB, inB).want(t, 200, "")
		code := location2(t, r.body["redirect"].(string))
		v, _ := pkcePair("a")
		tok := exchange(t, a, cid, code, v).want(t, 200, "")
		var tenant string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM oauth_grants WHERE user_id = ? AND client_id = ?`, f.userDual, cid).Scan(&tenant); err != nil || tenant != f.tenB {
			t.Fatalf("the grant is bound to %q %v", tenant, err)
		}
		// MCP follows the grant: only B's spaces, and not under a header for another tenant.
		g := a.bearer(tok.body["access_token"].(string), "")
		out := g.tool("spaces_list", nil).ok(t).out["spaces"].([]any)
		if len(out) != 1 || out[0].(map[string]any)["name"] != "Dual B" {
			t.Errorf("the grant of B lists %v", out)
		}
	})
}

// location2 is the code of the redirect a consent answers.
func location2(t *testing.T, redirect string) string {
	t.Helper()
	u, err := url.Parse(redirect)
	if err != nil || u.Query().Get("code") == "" {
		t.Fatalf("no code: %s", redirect)
	}
	return u.Query().Get("code")
}

// A route that names a space acts on the space's tenant, whatever the header the caller sends (review of PR 5).
func TestASpaceRouteIsJudgedByTheSpacesTenantNotTheHeader(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, _ := f.dualSpaces(t)
		_ = inB
		// A switched offline copies off; the person asks as if they acted in B, which has them on.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/features.offline", map[string]any{"value": false}).want(t, 200, "")
		f.dual.do("GET", spacePath(inA)+"/sync/catalog", nil, tenantHeader, f.tenA).want(t, 403, "feature_off")
		f.dual.do("GET", spacePath(inA)+"/sync/catalog", nil, tenantHeader, f.tenB).want(t, 403, "feature_off")
		// A's file limit is small, B's is not: a page in A's space is judged by A's, whatever the header.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/files.maxBytes", map[string]any{"value": 1000}).want(t, 200, "")
		big := strings.Repeat("z", 1200)
		for _, h := range []string{f.tenA, f.tenB, store.DefaultTenantID} {
			f.dual.do("POST", spacePath(inA)+"/pages", map[string]any{"meta": map[string]any{"title": "Big"}, "body": big}, tenantHeader, h).want(t, 413, "file_too_large")
		}
	})
}

// A grant bound to the personal home works for a person of organisations: everyone acts in their own home.
func TestAHomeGrantOfAPersonOfOrganisationsExchangesAndRefreshes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		_, _, home := f.dualSpaces(t)
		cid := registerClient(t, a, "Notes helper")
		v, ch := pkcePair("a")
		req := startConsent(t, f.dual, params(cid, ch))
		r := f.dual.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": []string{home}, "access": "read", "tenant": store.DefaultTenantID}).want(t, 200, "")
		tok := exchange(t, a, cid, location2(t, r.body["redirect"].(string)), v).want(t, 200, "")
		refreshWith(t, a, cid, tok.body["refresh_token"].(string)).want(t, 200, "")
		out := a.bearer(tok.body["access_token"].(string), "").tool("spaces_list", nil).ok(t).out["spaces"].([]any)
		if len(out) != 1 {
			t.Errorf("the home grant lists %v", out)
		}
	})
}

// A site administrator who is a member of A and sends A's header on an administration route acts as without it:
// the console's scope is PetalBook-Scope's alone (it narrows and is audited), never a header.
func TestASiteAdministratorsHeaderDoesNotNarrowTheConsole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		rootID := mustUserID(t, a, "root")
		if _, err := store.AddMembership(context.Background(), a.st.Q(), store.NewMembership{Tenant: f.tenA, User: rootID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(rootID)
		plain := f.root.do("GET", "/api/users", nil).want(t, 200, "")
		named := f.root.do("GET", "/api/users", nil, tenantHeader, f.tenA).want(t, 200, "")
		if plain.raw != named.raw {
			t.Errorf("the header changed what the site's console shows:\n%s\n%s", plain.raw, named.raw)
		}
		// What the console creates is the site's, not A's.
		g := f.root.do("POST", "/api/admin/groups", map[string]any{"name": "Site group", "source": "local"}, tenantHeader, f.tenA).want(t, 201, "")
		var tenant string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT tenant_id FROM groups WHERE id = ?`, g.body["id"]).Scan(&tenant); err != nil || tenant != store.DefaultTenantID {
			t.Errorf("the group of the site's console is in %q %v", tenant, err)
		}
	})
}

// A token or a grant for an organisation is refused by the membership check itself: the answer is the same
// as for a tenant that does not exist, and nothing is written. (The membership check cannot be told apart from the
// space check here: no link to a space of B survives for someone who is not in B, which is the point.)
func TestATokenOrGrantForAnOrganisationTheyAreNotInIsRefusedByMembership(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		before := f.countOf(`SELECT COUNT(*) FROM api_tokens`)
		f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "x", "access": "read", "spaces": []string{f.spaceB}, "tenant": f.tenB}).want(t, 404, "not_found")
		if f.countOf(`SELECT COUNT(*) FROM api_tokens`) != before {
			t.Error("a token was made for an organisation the person is not in")
		}
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		req := startConsent(t, f.memA, params(cid, ch))
		f.memA.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": []string{f.spaceB}, "access": "read", "tenant": f.tenB}).want(t, 404, "not_found")
	})
}

// A plain link to a space of another organisation of the same person needs the space's organisation: one answer
// for members, and for anyone else the answer of a space that does not exist.
func TestASpaceSaysItsOrganisationToItsMembersOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, home := f.dualSpaces(t)
		for space, want := range map[string]string{inA: f.tenA, inB: f.tenB, home: store.DefaultTenantID} {
			// Whatever organisation the tab is in: the space decides.
			for _, h := range []string{f.tenA, f.tenB, store.DefaultTenantID} {
				r := f.dual.do("GET", spacePath(space)+"/tenant", nil, tenantHeader, h).want(t, 200, "")
				if r.body["tenant"] != want {
					t.Errorf("space %s with header %s: %v, want %s", space, h, r.body, want)
				}
			}
		}
		none := f.admA.do("GET", spacePath(fakeID)+"/tenant", nil)
		if none.code != 404 || none.body["error"] != "not_found" {
			t.Fatalf("a space that does not exist answered %d %s", none.code, none.raw)
		}
		// Not a member of the space (and, for the first four, not of its organisation): the same answer, byte for byte.
		// An administrator of the space's own organisation is told what every space route tells them (they manage it).
		for name, c := range map[string]struct {
			c     *client
			space string
		}{
			"administrator of A, space of B": {f.admA, inB}, "member of A, space of B": {f.memA, inB},
			"member of B, space of A": {f.memB, inA}, "administrator of B, space of A": {f.admB, inA},
			"member of A, space of A": {f.memA, inA}, "member of B, space of B": {f.memB, inB},
		} {
			if r := c.c.do("GET", spacePath(c.space)+"/tenant", nil); r.code != 404 || r.raw != none.raw {
				t.Errorf("%s: %d %s, want %s", name, r.code, r.raw, none.raw)
			}
		}
		// A member of the space who is no longer an active member of its organisation is told no more.
		if err := a.auth.SetMemberState(context.Background(), f.tenB, f.userDual, "suspended"); err != nil {
			t.Fatal(err)
		}
		if r := f.dual.do("GET", spacePath(inB)+"/tenant", nil); r.code != 404 || r.raw != none.raw {
			t.Errorf("a suspended member: %d %s", r.code, r.raw)
		}
		f.dual.do("GET", spacePath(inA)+"/tenant", nil).want(t, 200, "")
	})
}
