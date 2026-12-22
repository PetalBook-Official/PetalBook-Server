package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The review of 3.6 d4.

// A sign-in through a tenant's provider spends nothing of the tenant's
// outbound share (rate.outboundPerMinute): anyone could start sign-ins and
// send junk callbacks, which would drain it, stop its domain checks and, with
// ssoOnly on, lock its people out. The per-address sign-in limits bound them.
func TestSignInsDoNotSpendTheTenantsOutboundShare(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true})
		share := func(v any) {
			f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/rate.outboundPerMinute", map[string]any{"value": v}).want(t, 200, "")
		}
		// No share at all: the sign-in still works.
		share(0)
		if c := a.newClient(""); idp.signIn2(t, c, "acme-sso", "alice", nil) != "/" || signedInAs(t, c) == "" {
			t.Fatal("a sign-in was held to the outbound share")
		}
		// One a minute: sign-ins leave it to the domain's check.
		share(1)
		a.clock.Advance(61 * time.Second)
		for range 3 {
			if loc := idp.signIn2(t, a.newClient(""), "acme-sso", "alice", nil); loc != "/" {
				t.Fatal(loc)
			}
		}
		checkNow(f.admB, f.tenB, "acme.example").want(t, 200, "")
	})
}

// A domain of a tenant without features.domains routes nowhere, and does not
// make the sign-in page ask for the address first (with signin.emailFirst off,
// which asks for it whatever the routes).
func TestARouteOfATenantWithoutDomainsDoesNotAskFirst(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		f.root.putSetting(settings.SigninEmailFirst, false).want(t, 200, "")
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		// The route to a site SSO, which stays usable without the feature.
		f.root.do("POST", "/api/admin/providers", idp.providerBody("corp", map[string]any{"enabled": true})).want(t, 201, "")
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/corp/callback")
		f.route(t, f.admB, f.tenB, "acme.example", "corp")
		page := func() map[string]any {
			return a.newClient("").do("GET", "/api/auth/providers", nil).want(t, 200, "").body
		}
		if p := page(); p["identifierFirst"] != true {
			t.Fatal(p)
		}
		tok := f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "change_capabilities", "key": "features.domains", "tenant": f.tenB}).want(t, 200, "").body["confirm"]
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.domains", map[string]any{"value": false, "confirm": tok}).want(t, 200, "")
		if p := page(); p["identifierFirst"] != false || p["ssoEntry"] != false {
			t.Fatal(p)
		}
		if d := discovered(t, discover(a.newClient(""), "x@acme.example")); d != nil {
			t.Fatal(d)
		}
	})
}

// A plan's rule that turns signin.ssoOnly on is checked for each tenant on the
// plan, and for a tenant given the plan: each needs a single sign-on its
// people can use. The site's own checks (open registration, the site's
// administrators) are not what decides.
func TestAPlanThatRequiresSSOIsCheckedPerTenant(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		on := map[string]any{"signin.ssoOnly": map[string]any{"value": true}}
		f.member(t, f.admB, "bm")
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "strict", "name": "Strict"}).want(t, 201, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")
		// C has no single sign-on: the plan's rule is refused for it.
		f.root.do("PATCH", "/api/admin/plans/strict", map[string]any{"rules": on}).want(t, 400, "sso_provider_required")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/plan", map[string]any{"plan": nil}).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/plans/strict", map[string]any{"rules": on}).want(t, 200, "")
		// In effect for B: its member signs in, and B asks for its single sign-on.
		bm := a.newClient("203.0.113.80")
		bm.do("POST", "/api/login", map[string]any{"identifier": "bm", "password": pw}).want(t, 200, "")
		in(bm, f.tenB).want(t, 403, "tenant_sso_required")
		// Giving C the plan now is refused as well.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenC+"/plan", map[string]any{"plan": "strict"}).want(t, 400, "sso_provider_required")
	})
}

// The tenant's ssoOnly, for passkeys and resets: they are the account's own
// (a member signs in with a passkey and resets a password as the site allows),
// and neither enters the organisation, an administrator's passkey included.
func TestATenantsSSOOnlyRefusesMembersPasskeysAndResets(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newSSOFx(t, a, idp)
		enableMail(t, f.root, srv)
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		bm := f.member(t, f.admB, "bm")
		mk, ak := newVKey(mustUserID(t, a, "bm")), newVKey(mustUserID(t, a, "adm-b"))
		bm.register(t, mk, "k").want(t, 201, "")
		f.admB.register(t, ak, "k").want(t, 201, "")
		// A reset link of the member, made before.
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), mustUserID(t, a, "bm"), "bm@acme.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		forgot(a.newClient("203.0.113.70"), "bm").want(t, 202, "")
		tok := srv.Wait(1)[0].Token(t)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		mk.cred.Counter++
		member := a.newClient("")
		member.signInWithPasskey(t, mk, "", "").want(t, 200, "")
		in(member, store.DefaultTenantID).want(t, 200, "")
		in(member, f.tenB).want(t, 403, "tenant_sso_required")
		ak.cred.Counter++
		admin := a.newClient("")
		admin.signInWithPasskey(t, ak, "", "").want(t, 200, "")
		in(admin, f.tenB).want(t, 403, "tenant_sso_required")
		a.newClient("").do("POST", "/api/password/reset", map[string]any{"token": tok, "password": "a brand new password"}).want(t, 204, "")
		again := a.newClient("203.0.113.71")
		again.do("POST", "/api/login", map[string]any{"identifier": "bm", "password": "a brand new password"}).want(t, 200, "")
		in(again, f.tenB).want(t, 403, "tenant_sso_required")
	})
}
