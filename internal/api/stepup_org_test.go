package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The organisations' routes of the list (the confirmation step stays: a fresh session is asked first, and then
// the confirmation), and what counts as fresh there.
func TestAnOrganisationsProtectedRoutesAskForAFreshSession(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		emergency := "/api/admin/tenants/" + f.tenB + "/members/" + f.ids["adm-b2"] + "/emergency"
		stale(a)
		wantReverify(t, f.admB.do("PUT", emergency, map[string]any{"emergency": true}))
		wantReverify(t, f.admB.do("DELETE", providersPath(f.tenB)+"/"+f.own, nil))
		wantReverify(t, f.admB.do("DELETE", domainsPath(f.tenB)+"/acme.example", nil))
		// What is not on the list is not asked.
		f.admB.do("GET", providersPath(f.tenB), nil).want(t, 200, "")
		f.admB.do("GET", domainsPath(f.tenB), nil).want(t, 200, "")
		// A person who is not an administrator of it is refused as before, not asked.
		f.signIn(t, "duo").do("DELETE", domainsPath(f.tenB)+"/acme.example", nil).want(t, 403, "forbidden")

		// A fresh session goes on to the confirmation step.
		f.admB.reverify(t)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/members/"+f.ids["adm-b2"]+"/emergency", map[string]any{"emergency": true}).want(t, 409, "confirm_required")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		_ = idp
	})
}

// Making an administrator of the organisation, or an account in it, asks the organisation's administrator for a
// fresh session (or a fresh single sign-on of it); making a member does not.
func TestMakingAnAdministratorOrAnAccountInAnOrganisationAsks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		member := "/api/admin/tenants/" + f.tenB + "/members/" + f.duoID
		stale(a)
		wantReverify(t, f.admB.do("PATCH", member, map[string]any{"role": "admin"}))
		wantReverify(t, f.admB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "admin"}))
		wantReverify(t, f.admB.do("POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenB, "rows": []any{map[string]any{"user": "boss@acme.example", "role": "admin"}}}))
		wantReverify(t, f.admB.do("POST", "/api/admin/users", map[string]any{"tenant": f.tenB, "username": "newcomer", "email": "newcomer@acme.example"}))
		// What makes no administrator is not asked.
		f.admB.do("PATCH", member, map[string]any{"role": "member"}).want(t, 200, "")
		f.admB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "member"}).want(t, 201, "")
		// A fresh session goes on.
		f.admB.reverify(t)
		f.admB.do("PATCH", member, map[string]any{"role": "admin"}).want(t, 200, "")
		f.admB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "admin"}).want(t, 201, "")
	})
}

// A single sign-on of the organisation made within ten minutes counts for the organisation's own routes, and for
// nothing else.
func TestTheOrganisationsSingleSignOnCountsForItsOwnRoutesOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.identity(t, f.own, "adm-b", "sub-dana")
		stale(a)
		wantReverify(t, f.admB.do("DELETE", domainsPath(f.tenB)+"/acme.example", nil))
		if loc := f.verifySSO(t, f.admB, "acme-sso", "dana", f.tenB); strings.Contains(loc, "error") {
			t.Fatal(loc)
		}
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/members/"+f.ids["adm-b2"]+"/emergency", map[string]any{"emergency": true}).want(t, 409, "confirm_required")
		// It is the organisation's: the person's own account still asks.
		wantReverify(t, f.admB.do("POST", "/api/account/tokens", tokBody(f.admB, "t")))
		// And it is ten minutes, from the single sign-on.
		a.clock.Advance(11 * time.Minute)
		wantReverify(t, f.admB.do("DELETE", domainsPath(f.tenB)+"/acme.example", nil))
	})
}

// Changing the rule that holds everyone to single sign-on asks for a fresh session, either way: turning it off
// opens the organisation, and turning it on can shut its people out.
func TestTurningSSOOnlyOffAsksForAFreshSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.ssoOnly(t, f.root, f.tenB, true)
		path := "/api/admin/tenants/" + f.tenB + "/settings/signin.ssoOnly"
		stale(a)
		wantReverify(t, f.root.do("PUT", path, map[string]any{"value": false}))
		f.root.reverify(t)
		f.root.do("PUT", path, map[string]any{"value": false}).want(t, 200, "")
		stale(a)
		wantReverify(t, f.root.do("PUT", path, map[string]any{"value": true}))
		f.root.reverify(t)
		f.root.do("PUT", path, map[string]any{"value": true}).want(t, 200, "")
	})
}

// A session for one organisation only reaches none of the ways to verify again, and no account route.
func TestAScopedSessionReachesNoReverifyRoute(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		f.personal(t, "vera", "vera@acme.example", true, false)
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" || signedInAs(t, c) != "vera" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		for _, r := range [][2]string{
			{"GET", "/api/session/reverify"}, {"POST", "/api/session/reverify/password"}, {"POST", "/api/session/reverify/passkey/begin"},
			{"POST", "/api/session/reverify/email/begin"}, {"POST", "/api/account/tokens"}, {"POST", "/api/account/passkeys/begin"},
			{"POST", "/api/account/emails"}, {"DELETE", "/api/account/passkeys/x"}, {"POST", "/api/account/password"},
		} {
			c.do(r[0], r[1], map[string]any{"password": pw}).want(t, 403, "session_scoped")
		}
	})
}

func TestAnOrganisationAdministratorIsNotAskedAboutAnAccountTheyCannotAct(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		stale(a)
		// The administrator of an organisation does not act on a person's account: refused, not asked to verify.
		f.admB.do("POST", "/api/users/"+f.duoID+"/password", map[string]any{"password": "a temporary one"}).want(t, 403, "account_not_held")
		f.admB.do("DELETE", "/api/users/"+f.duoID, map[string]any{}).want(t, 403, "account_not_held")
		f.admB.do("DELETE", "/api/users/"+f.duoID+"/passkeys/x", nil).want(t, 403, "account_not_held")
		// A site administrator is asked; the person whose account it is, and the organisations, never block their own.
		wantReverify(t, f.root.do("POST", "/api/users/"+f.duoID+"/password", map[string]any{"password": "a temporary one"}))
		_ = store.DefaultTenantID
	})
}

// What makes a way in for someone else: the site's sender of mail (the codes and the reset links go through it), a
// sign-in provider of the site or of an organisation (whoever answers for it signs in as its people), and the rules
// of signing in. A stale administrator's session changes none of them.
func TestAStaleAdministratorCannotMakeAWayIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		prov := "/api/admin/tenants/" + f.tenB + "/providers"
		stale(a)
		// The site's.
		for _, r := range [][2]string{
			{"PUT", "/api/admin/mail"},
			{"POST", "/api/admin/providers"},
			{"PUT", "/api/admin/providers/nope"},
			{"PATCH", "/api/admin/providers/nope"},
			{"DELETE", "/api/admin/providers/nope"},
			{"POST", "/api/admin/providers/nope/manifest"},
			{"PUT", "/api/admin/security"},
			{"PUT", "/api/admin/settings/signin.ssoOnly"},
			{"PUT", "/api/admin/settings/registration.mode"},
		} {
			wantReverify(t, f.root.do(r[0], r[1], map[string]any{"value": true}))
		}
		// An organisation's.
		wantReverify(t, f.admB.do("POST", prov, map[string]any{"kind": "oidc", "slug": "evil"}))
		wantReverify(t, f.admB.do("PATCH", prov+"/"+f.own, map[string]any{"issuer": "https://evil.example"}))
		wantReverify(t, f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.social", map[string]any{"value": true}))
		wantReverify(t, f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/registration.mode", map[string]any{"value": "open"}))
		// A site administrator is the site's to make: an organisation's fresh single sign-on does not do.
		f.identity(t, f.own, "adm-b", "sub-dana")
		if loc := f.verifySSO(t, f.admB, "acme-sso", "dana", f.tenB); strings.Contains(loc, "error") {
			t.Fatal(loc)
		}
		wantReverify(t, f.root.do("POST", "/api/invites", map[string]any{"role": "member", "siteAdmin": true}))
		wantReverify(t, f.root.do("POST", "/api/admin/users", map[string]any{"username": "newroot", "email": "newroot@example.test", "siteAdmin": true}))
		// What is not a way in is not asked.
		f.root.do("PUT", "/api/admin/settings/features.adminView", map[string]any{"value": true})
		f.root.do("GET", "/api/admin/mail", nil).want(t, 200, "")
		// A fresh session goes on (the body is the handler's to judge).
		f.root.reverify(t)
		if r := f.root.do("PATCH", "/api/admin/providers/nope", map[string]any{}); r.code == 403 && r.body["error"] == "reverify_required" {
			t.Fatalf("a fresh session is asked again: %s", r.raw)
		}
	})
}
