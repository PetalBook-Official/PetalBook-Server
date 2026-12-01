package api_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Tokens and OAuth grants under an organisation's single sign-on rule (3.7): a
// credential bound to an organisation that has signin.ssoOnly on is refused
// unless the session that made it held the organisation's single sign-on
// through a provider that still proves it. The fixture is proofFx (B and C,
// each with its own single sign-on; "duo", a member of both), with the
// authorization server on.
func tokenSSOOpts() accOpts { return accOpts{httpc: anyTLSClient(), oauth: true} }

// tokenFx is proofFx with a second single sign-on of B (so that one can be disabled while B still has one
// that signs in) and the tokens and grants made as the tests need them.
type tokenFx struct {
	*proofFx
	own2      string
	homeSpace string
}

func newTokenFx(t *testing.T, a *acc, idp *fakeIDP) *tokenFx {
	t.Helper()
	f := &tokenFx{proofFx: newProofFx(t, a, idp)}
	f.own2 = f.orgProvider(t, f.admB, f.tenB, "acme-sso2", nil)
	f.identity(t, f.own, "duo", "sub-alice")
	f.identity(t, f.cOwn, "duo", "sub-carol")
	duo := f.signIn(t, "duo")
	for _, sp := range in(duo, store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any) {
		f.homeSpace = sp.(map[string]any)["id"].(string)
	}
	if f.homeSpace == "" {
		t.Fatal("the person has no personal space")
	}
	return f
}

// token makes a token of the session c bound to the tenant, naming the space.
func (f *tokenFx) token(t *testing.T, c *client, tenant, space string) (id, secret string) {
	t.Helper()
	r := c.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "tenant": tenant, "spaces": []string{space}},
		tenantHeader, store.DefaultTenantID).want(t, 201, "")
	return r.body["token"].(map[string]any)["id"].(string), r.body["secret"].(string)
}

// grant gives consent as the session c for the tenant and returns the tokens of the client.
func (f *tokenFx) grant(t *testing.T, c *client, tenant, space string) granted {
	t.Helper()
	cid := registerClient(t, f.a, "Notes helper")
	v, ch := pkcePair("a")
	req := startConsent(t, c, params(cid, ch))
	r := c.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": []string{space}, "access": "write", "tenant": tenant},
		tenantHeader, store.DefaultTenantID).want(t, 200, "")
	u, err := url.Parse(r.body["redirect"].(string))
	if err != nil || u.Query().Get("code") == "" {
		t.Fatalf("no code: %s", r.raw)
	}
	x := exchange(t, f.a, cid, u.Query().Get("code"), v).want(t, 200, "")
	return granted{cid: cid, access: x.body["access_token"].(string), refresh: x.body["refresh_token"].(string), verifier: v}
}

// reaches asks the way each kind of client does: the REST route of the space, the offline sync's heads and,
// for the tools of MCP, the list of spaces. It returns the codes of the three.
func (f *tokenFx) reaches(t *testing.T, secret, space string, mcp bool) (rest, sync, tool int, body string) {
	t.Helper()
	b := f.a.bearer(secret, "")
	var r1, r2 result
	if !mcp {
		r1 = b.do("GET", "/api/spaces/"+space+"/tree", nil)
		r2 = b.do("GET", "/api/sync/heads?space="+space, nil)
		rest, sync = r1.code, r2.code
	}
	r3 := b.tool("spaces_list", nil)
	return rest, sync, r3.r.code, r1.raw + r2.raw + r3.r.raw
}

// proofRow is what the row of a token or a grant records of its maker's proof.
func proofRow(t *testing.T, a *acc, table, id string) (method, provider string, at int64) {
	t.Helper()
	if err := a.st.Q().QueryRow(context.Background(), `SELECT proof_method, proof_provider, proof_at FROM `+table+` WHERE id = ?`, id).Scan(&method, &provider, &at); err != nil {
		t.Fatal(err)
	}
	return
}

// A token made by a password session before B asked for its single sign-on is
// refused once B does, on every way a token comes in; one made by a session
// holding B's single sign-on works, until the provider no longer proves B; B
// turning the rule off lets the first work again; nothing of another
// organisation, the personal home or an administrator the rule exempts changes.
func TestATokenMadeWithoutTheSSOIsRefusedOnceTheOrganisationAsksForIt(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		viaSSO := f.signIn(t, "duo")
		if loc := f.verifySSO(t, viaSSO, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		idPw, tPw := f.token(t, pw, f.tenB, f.spaceB)
		idSSO, tSSO := f.token(t, viaSSO, f.tenB, f.spaceB)
		_, tC := f.token(t, pw, f.tenC, f.spaceC)
		_, tHome := f.token(t, pw, store.DefaultTenantID, f.homeSpace)
		idAdm, tAdm := f.token(t, f.admB, f.tenB, f.spaceB)

		// What each records of its maker.
		if m, p, at := proofRow(t, a, "api_tokens", idSSO); m != "sso" || p != f.own || at == 0 {
			t.Fatalf("a token made with B's single sign-on records %q %q %d", m, p, at)
		}
		if m, p, _ := proofRow(t, a, "api_tokens", idAdm); m != "password" || p != "" {
			t.Fatalf("a token made by a password session records %q %q", m, p)
		}
		var home string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT proof_method FROM api_tokens WHERE tenant_id = ?`, store.DefaultTenantID).Scan(&home); err != nil || home != "" {
			t.Fatalf("a token of the personal home records %q (%v)", home, err)
		}

		all := func(want int, why string, c map[string]string) {
			t.Helper()
			for name, secret := range c {
				space := f.spaceB
				switch name {
				case "C":
					space = f.spaceC
				case "home":
					space = f.homeSpace
				}
				for _, mcp := range []bool{false, true} {
					rest, sync, tool, raw := f.reaches(t, secret, space, mcp)
					got := []int{tool}
					if !mcp {
						got = []int{rest, sync, tool}
					}
					for _, g := range got {
						if (want == 200) != (g == 200) {
							t.Fatalf("%s: the token %s answers %v (mcp %v), want %d: %s", why, name, got, mcp, want, raw)
						}
					}
				}
			}
		}
		everyone := map[string]string{"pw": tPw, "sso": tSSO, "C": tC, "home": tHome, "adm": tAdm}
		all(200, "no rule yet", everyone)

		f.ssoOnly(t, f.admB, f.tenB, true)
		all(200, "ssoOnly on: those the rule does not refuse", map[string]string{"sso": tSSO, "C": tC, "home": tHome, "adm": tAdm})
		// The answer.
		b := a.bearer(tPw, "")
		r := b.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		if r.body["tenant"] != f.tenB || !strings.Contains(r.body["message"].(string), "make the token again") || !strings.Contains(r.body["start"].(string), "/api/auth/oidc/") {
			t.Fatal(r.raw)
		}
		b.do("GET", "/api/sync/heads?space="+f.spaceB, nil).want(t, 403, "tenant_sso_required")
		b.do("GET", "/api/session", nil).want(t, 403, "tenant_sso_required")
		b.tool("spaces_list", nil).http(t, 403, "tenant_sso_required")
		// The list shows it.
		listed := func() map[string]bool {
			out := map[string]bool{}
			for _, x := range pw.do("GET", "/api/account/tokens", nil, tenantHeader, f.tenC).want(t, 200, "").body["tokens"].([]any) {
				m := x.(map[string]any)
				out[m["id"].(string)] = m["needsRemake"] == true
			}
			return out
		}
		if l := listed(); len(l) != 4 {
			t.Fatalf("the person's tokens: %v", l)
		}
		for id, remake := range listed() {
			if remake != (id == idPw) {
				t.Fatalf("needsRemake of %s is %v", id, remake)
			}
		}

		// The administrators are exempt while ssoOnlyAdmins is off, and not after.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnlyAdmins", map[string]any{"value": true}).want(t, 200, "")
		a.bearer(tAdm, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnlyAdmins", map[string]any{"value": false}).want(t, 200, "")
		a.bearer(tAdm, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")

		// The provider that proved it is switched off while B has another: the proof counts for nothing.
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+f.own, map[string]any{"enabled": false}).want(t, 200, "")
		a.bearer(tSSO, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+f.own, map[string]any{"enabled": true}).want(t, 200, "")
		a.bearer(tSSO, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")

		// The rule turned off again: the token made without it works again.
		f.ssoOnly(t, f.admB, f.tenB, false)
		all(200, "ssoOnly off again", everyone)

		// A disabled organisation closes what is bound to it.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		a.bearer(tSSO, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 401, "token_owner_disabled")
		a.bearer(tC, "").do("GET", "/api/spaces/"+f.spaceC+"/tree", nil).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": false}).want(t, 200, "")
	})
}

// With no single sign-on of B that can sign in, its rule refuses nobody: as for its sessions.
func TestATokenIsNotRefusedWhileTheOrganisationHasNoSingleSignOn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		_, tPw := f.token(t, pw, f.tenB, f.spaceB)
		f.ssoOnly(t, f.admB, f.tenB, true)
		a.bearer(tPw, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		for _, id := range []string{f.own, f.own2} {
			f.admB.do("PATCH", providersPath(f.tenB)+"/"+id, map[string]any{"enabled": false}).want(t, 200, "")
		}
		a.bearer(tPw, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
	})
}

// A grant of the authorization server bound to B, made at a consent given without B's single sign-on, is
// refused as an access token (401 invalid_token, which sends a client to refresh) and at the refresh
// (invalid_grant, which sends it to authorise again); the grant is kept, and works again if the rule is lifted.
// One made with it works, and a refresh keeps what was recorded.
func TestAGrantMadeWithoutTheSSOIsRefusedOnceTheOrganisationAsksForIt(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		viaSSO := f.signIn(t, "duo")
		if loc := f.verifySSO(t, viaSSO, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		gPw := f.grant(t, pw, f.tenB, f.spaceB)
		gSSO := f.grant(t, viaSSO, f.tenB, f.spaceB)
		gC := f.grant(t, pw, f.tenC, f.spaceC)
		gHome := f.grant(t, pw, store.DefaultTenantID, f.homeSpace)
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM oauth_grants WHERE proof_method = 'sso' AND proof_provider = ? AND proof_at > 0`, f.own).Scan(&n); err != nil || n != 1 {
			t.Fatalf("grants recording B's single sign-on: %d %v", n, err)
		}
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM oauth_grants WHERE proof_method = 'password' AND tenant_id = ?`, f.tenB).Scan(&n); err != nil || n != 1 {
			t.Fatalf("grants of B recording a password: %d %v", n, err)
		}
		works := func(g granted, space string) {
			t.Helper()
			a.bearer(g.access, "").tool("spaces_list", nil).ok(t)
		}
		f.ssoOnly(t, f.admB, f.tenB, true)
		works(gSSO, f.spaceB)
		works(gC, f.spaceC)
		works(gHome, f.homeSpace)
		r := a.bearer(gPw.access, "").tool("spaces_list", nil)
		r.http(t, 401, "tenant_sso_required")
		if !strings.Contains(r.r.resp.Header.Get("WWW-Authenticate"), "invalid_token") || !strings.Contains(r.r.raw, "authorize again") {
			t.Fatalf("%v %s", r.r.resp.Header, r.r.raw)
		}
		// The refresh: refused for the one, answered for the others, and a refreshed grant still carries its proof.
		refreshWith(t, a, gPw.cid, gPw.refresh).want(t, 400, "invalid_grant")
		rs := refreshWith(t, a, gSSO.cid, gSSO.refresh).want(t, 200, "")
		works(granted{access: rs.body["access_token"].(string)}, f.spaceB)
		refreshWith(t, a, gC.cid, gC.refresh).want(t, 200, "")
		// The provider that proved it is off while B has another.
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+f.own, map[string]any{"enabled": false}).want(t, 200, "")
		a.bearer(rs.body["access_token"].(string), "").tool("spaces_list", nil).http(t, 401, "tenant_sso_required")
		refreshWith(t, a, gSSO.cid, rs.body["refresh_token"].(string)).want(t, 400, "invalid_grant")
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+f.own, map[string]any{"enabled": true}).want(t, 200, "")
		// The rule lifted: the grant made without it works again, access token and refresh.
		f.ssoOnly(t, f.admB, f.tenB, false)
		works(gPw, f.spaceB)
		refreshWith(t, a, gPw.cid, gPw.refresh).want(t, 200, "")
		// The listing of the grants says which need to be made again.
		f.ssoOnly(t, f.admB, f.tenB, true)
		remake := 0
		for _, x := range pw.do("GET", "/api/account/grants", nil, tenantHeader, f.tenC).want(t, 200, "").body["grants"].([]any) {
			if x.(map[string]any)["needsRemake"] == true {
				remake++
			}
		}
		if remake != 1 {
			t.Fatalf("%d grants need to be made again, want 1", remake)
		}
	})
}

// A code approved before the rule turned on is not exchanged for a grant after it.
func TestACodeApprovedWithoutTheSSOIsNotExchangedOnceTheOrganisationAsksForIt(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		cid := registerClient(t, a, "Notes helper")
		v, ch := pkcePair("a")
		req := startConsent(t, pw, params(cid, ch))
		r := pw.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": []string{f.spaceB}, "access": "read", "tenant": f.tenB},
			tenantHeader, store.DefaultTenantID).want(t, 200, "")
		u, _ := url.Parse(r.body["redirect"].(string))
		f.ssoOnly(t, f.admB, f.tenB, true)
		exchange(t, a, cid, u.Query().Get("code"), v).want(t, 400, "invalid_grant")
	})
}

// A token or a grant for an organisation is made only by a session that passes the organisation's gate, and
// records that session's proof.
func TestACredentialIsMadeOnlyBySessionsThatPassTheGate(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		f.ssoOnly(t, f.admB, f.tenB, true)
		body := map[string]any{"name": "t", "access": "read", "tenant": f.tenB, "spaces": []string{f.spaceB}}
		pw.do("POST", "/api/account/tokens", body, tenantHeader, store.DefaultTenantID).want(t, 403, "tenant_sso_required")
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		req := startConsent(t, pw, params(cid, ch))
		pw.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": []string{f.spaceB}, "access": "read", "tenant": f.tenB},
			tenantHeader, store.DefaultTenantID).want(t, 403, "tenant_sso_required")
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM api_tokens WHERE tenant_id = ?`, f.tenB).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a token was made: %d %v", n, err)
		}
		if loc := f.verifySSO(t, pw, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		id, secret := f.token(t, pw, f.tenB, f.spaceB)
		if m, p, _ := proofRow(t, a, "api_tokens", id); m != "sso" || p != f.own {
			t.Fatalf("recorded %q %q", m, p)
		}
		a.bearer(secret, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
	})
}

// The gate of a token or a grant is asked of memory: once warm, a request costs no read of the settings from
// the database (and the row of the token or the grant is not read).
func TestTheBearerGateReadsNothingFromTheDatabase(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		pw := f.signIn(t, "duo")
		viaSSO := f.signIn(t, "duo")
		if loc := f.verifySSO(t, viaSSO, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		_, tPw := f.token(t, pw, f.tenB, f.spaceB)
		_, tSSO := f.token(t, viaSSO, f.tenB, f.spaceB)
		gPw := f.grant(t, pw, f.tenB, f.spaceB)
		gSSO := f.grant(t, viaSSO, f.tenB, f.spaceB)
		f.ssoOnly(t, f.admB, f.tenB, true)
		warm := func() {
			a.bearer(tPw, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
			a.bearer(tSSO, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
			a.bearer(gPw.access, "").tool("spaces_list", nil).http(t, 401, "tenant_sso_required")
			a.bearer(gSSO.access, "").tool("spaces_list", nil).ok(t)
		}
		warm()
		computes := auth.SettingsComputes(a.auth)
		// The rows are gone behind the server's back: the credentials are answered from memory.
		for _, q := range []string{`DELETE FROM api_tokens`, `DELETE FROM oauth_grants`} {
			if _, err := a.st.Q().Exec(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
		for range 30 {
			warm()
		}
		if n := computes.Load(); n != 0 {
			t.Fatalf("%d reads of the settings from the database in 120 requests", n)
		}
	})
}
