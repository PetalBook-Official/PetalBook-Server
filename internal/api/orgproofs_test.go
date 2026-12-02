package api_test

import (
	"context"
	"encoding/base64"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// An organisation's sign-in rules gate entering that organisation, through
// what the session proved (3.7 PR 6): they never decide how a person signs in
// to their own account, nor reach their personal home or another organisation.
//
// The fixture is newSSOFx's two organisations, B (acme) and C (beta), each with
// a single sign-on of its own at the shared identity provider, and "duo", a
// member of both with a password, a space in each and a personal space at home.
type proofFx struct {
	*ssoFx
	own, cOwn      string // the ids of B's and C's own providers
	duoID          string
	spaceB, spaceC string
	links          int
}

func proofIDP(t *testing.T) *fakeIDP {
	idp := ssoIDP(t)
	idp.addUser("dana", testidp.Claims{"sub": "sub-dana", "preferred_username": "dana", "email": "dana@acme.example", "email_verified": true, "name": "Dana"})
	idp.addUser("erin", testidp.Claims{"sub": "sub-erin", "preferred_username": "erin", "email": "erin@elsewhere.example", "email_verified": true, "name": "Erin"})
	for _, slug := range []string{"corp", "soc"} {
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/"+slug+"/callback")
	}
	return idp
}

func newProofFx(t *testing.T, a *acc, idp *fakeIDP) *proofFx {
	t.Helper()
	f := &proofFx{ssoFx: newSSOFx(t, a, idp)}
	f.own = f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
	f.cOwn = f.orgProvider(t, f.admC, f.tenC, "beta-sso", nil)
	f.member(t, f.admB, "duo")
	f.duoID = mustUserID(t, a, "duo")
	f.join(t, f.tenC, f.duoID, "member")
	mk := func(adm *client, name string) string {
		id := adm.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
		adm.do("POST", "/api/spaces/"+id+"/members", map[string]any{"username": "duo", "role": "editor"}).want(t, 201, "")
		return id
	}
	f.spaceB, f.spaceC = mk(f.admB, "Space B"), mk(f.admC, "Space C")
	return f
}

// join adds a membership as an administrator's act would, and drops the cached person.
func (f *proofFx) join(t *testing.T, tenant, user, role string) {
	t.Helper()
	if _, err := store.AddMembership(context.Background(), f.a.st.Q(), store.NewMembership{Tenant: tenant, User: user, Role: role, Via: store.ViaAdmin, Now: f.a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	f.a.auth.Forget(user)
}

// identity links the person to the subject at a provider, as a sign-in link.
func (f *proofFx) identity(t *testing.T, providerID, username, subject string) {
	t.Helper()
	f.links++
	now := f.a.clock.Now()
	if err := store.InsertLink(context.Background(), f.a.st.Q(), store.Link{ID: "LNK000000" + string(rune('A'+f.links)), ProviderID: providerID, UserID: mustUserID(t, f.a, username),
		Subject: subject, SignIn: true, Created: now, LastUsed: now}); err != nil {
		t.Fatal(err)
	}
}

func (f *proofFx) ssoOnly(t *testing.T, adm *client, tenant string, on bool) {
	t.Helper()
	adm.do("PUT", "/api/admin/tenants/"+tenant+"/settings/signin.ssoOnly", map[string]any{"value": on}).want(t, 200, "")
}

// signIn is a new password session of the person.
func (f *proofFx) signIn(t *testing.T, username string) *client {
	t.Helper()
	c := f.a.newClient("")
	r := c.do("POST", "/api/login", good(username)).want(t, 200, "")
	if r.body["hold"] != nil {
		t.Fatalf("the session of %s is held: %s", username, r.raw)
	}
	return c
}

// in asks for the spaces of an organisation as the current one.
func in(c *client, tenant string) result {
	return c.do("GET", "/api/spaces", nil, tenantHeader, tenant)
}

// verifyOf is what the session says of the person's membership of a tenant: the entry, and its "verify".
func verifyOf(t *testing.T, c *client, tenant string) (entry, verify map[string]any) {
	t.Helper()
	u := c.do("GET", "/api/session", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").user()
	if u == nil {
		t.Fatal("not signed in")
	}
	for _, e := range u["tenants"].([]any) {
		if m := e.(map[string]any); m["id"] == tenant {
			v, _ := m["verify"].(map[string]any)
			return m, v
		}
	}
	return nil, nil
}

// verifySSO runs the organisation's single sign-on in the session c and returns where it ended.
func (f *proofFx) verifySSO(t *testing.T, c *client, slug, who, tenant string) string {
	t.Helper()
	return f.idp.signIn2(t, c, slug, who, map[string]any{"intent": "verify", "tenant": tenant})
}

// present presents the key to the session, for the organisation ("" for none).
func (c *client) present(t *testing.T, v *vkey, tenant string) result {
	t.Helper()
	r := c.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": tenant}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
	opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, r))
	if err != nil {
		t.Fatal(err)
	}
	body := virtualwebauthn.CreateAssertionResponse(v.rp, v.auth, v.cred, *opts)
	return c.do("POST", "/api/session/verify/passkey/finish?ceremony="+url.QueryEscape(r.body["ceremony"].(string)), body, tenantHeader, store.DefaultTenantID)
}

// A member of an organisation that requires its single sign-on signs in with
// their password as anyone does: their personal home works, and every way of
// acting in that organisation answers tenant_sso_required until the same
// session has been through its single sign-on. Their other organisation is
// never touched.
func TestAnSSOOnlyOrganisationAsksItsProofAndNothingElseDoes(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		home := store.DefaultTenantID

		// The personal home, the account and the other organisation.
		elsewhere := func(when string) {
			t.Helper()
			if l := in(duo, home).want(t, 200, "").body["spaces"].([]any); len(l) != 1 {
				t.Fatalf("%s: the personal home lists %v", when, l)
			}
			duo.do("GET", "/api/account", nil, tenantHeader, home).want(t, 200, "")
			if got := spaceNames(in(duo, f.tenC).want(t, 200, "")); !sameNames(got, "Space C") {
				t.Fatalf("%s: C lists %v", when, got)
			}
			duo.do("GET", "/api/spaces/"+f.spaceC+"/tree", nil).want(t, 200, "")
		}
		elsewhere("before")

		// Every kind of route into B.
		r := in(duo, f.tenB).want(t, 403, "tenant_sso_required")
		if r.body["start"] != "/api/auth/oidc/acme-sso/start" || r.body["tenant"] != f.tenB || strings.Contains(r.raw, "Space B") {
			t.Fatalf("the refusal says where to begin, and nothing of B: %s", r.raw)
		}
		in(duo, "acme").want(t, 403, "tenant_sso_required") // by its slug
		for _, h := range []string{home, f.tenC, f.tenB} {  // a space of B, whatever the request says it is in
			duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil, tenantHeader, h).want(t, 403, "tenant_sso_required")
			duo.do("POST", "/api/spaces/"+f.spaceB+"/pages", map[string]any{"title": "x"}, tenantHeader, h).want(t, 403, "tenant_sso_required")
		}
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		for _, p := range []string{"/api/groups", "/api/people?q=a", "/api/settings", "/api/notifications", "/api/sync/heads", "/api/prefs"} {
			duo.do("GET", p, nil, tenantHeader, f.tenB).want(t, 403, "tenant_sso_required")
		}
		duo.do("POST", "/api/spaces", map[string]any{"name": "New"}, tenantHeader, f.tenB).want(t, 403, "tenant_sso_required")
		// A token bound to B is authorised by B's proof when it is made, from wherever it is asked.
		tok := map[string]any{"name": "t", "access": "read", "tenant": f.tenB, "spaces": []string{f.spaceB}}
		duo.do("POST", "/api/account/tokens", tok, tenantHeader, home).want(t, 403, "tenant_sso_required")
		duo.do("POST", "/api/account/tokens", tok, tenantHeader, f.tenC).want(t, 403, "tenant_sso_required")
		// What lists across places says nothing of B.
		if l := duo.do("GET", "/api/meta", nil, tenantHeader, f.tenB).want(t, 200, "").body["spaces"].([]any); len(l) != 0 {
			t.Fatalf("the meta lists B's spaces without its proof: %v", l)
		}
		// The session still says they are in B, with what B asks for.
		entry, v := verifyOf(t, duo, f.tenB)
		if entry == nil || entry["state"] != "active" || v == nil || v["code"] != "tenant_sso_required" || v["start"] != "/api/auth/oidc/acme-sso/start" ||
			v["provider"] == "" || len(v["methods"].([]any)) != 1 || v["methods"].([]any)[0] != "sso" {
			t.Fatalf("the session's entry of B: %v", entry)
		}
		if _, v := verifyOf(t, duo, f.tenC); v != nil {
			t.Fatalf("C needs nothing: %v", v)
		}
		// The session's own choice of organisation is still theirs to make.
		duo.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}, tenantHeader, f.tenB).want(t, 200, "")
		duo.do("GET", "/api/spaces", nil).want(t, 403, "tenant_sso_required") // the fallback is B now
		duo.do("PUT", "/api/session/tenant", map[string]any{"tenant": home}, tenantHeader, f.tenB).want(t, 200, "")
		elsewhere("while B is closed")

		// B's single sign-on, in the same session.
		before := duo.session(t)
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		if duo.session(t) != before || signedInAs(t, duo) != "duo" {
			t.Fatal("the verification changed the session")
		}
		if got := spaceNames(in(duo, f.tenB).want(t, 200, "")); !sameNames(got, "Space B") {
			t.Fatalf("B lists %v", got)
		}
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
		if _, v := verifyOf(t, duo, f.tenB); v != nil {
			t.Fatalf("B still asks: %v", v)
		}
		elsewhere("after")
		// The token is made now, and goes on working whatever becomes of the session that made it.
		secret := duo.do("POST", "/api/account/tokens", tok, tenantHeader, home).want(t, 201, "").body["secret"].(string)
		duo.do("POST", "/api/logout", nil).want(t, 204, "")
		bearer := a.newClient("")
		bearer.headers["Authorization"] = "Bearer " + secret
		bearer.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
		// Another session of theirs proved nothing to B.
		in(f.signIn(t, "duo"), f.tenB).want(t, 403, "tenant_sso_required")
	})
}

// Under ssoOnly all of B's administrators are held to its single sign-on:
// their password signs them in to their own account, and the console answers
// tenant_sso_required like everything else of B (their way back in is an
// emergency account). A site administrator is never asked.
func TestTheAdministratorsOfAnSSOOnlyOrganisation(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "adm-b", "sub-dana")
		f.ssoOnly(t, f.admB, f.tenB, true)
		adm := f.signIn(t, "adm-b")
		members := "/api/admin/tenants/" + f.tenB + "/members"
		adm.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		adm.do("GET", "/api/users", nil).want(t, 403, "tenant_sso_required")
		adm.do("GET", "/api/admin/tenants/"+f.tenB+"/settings", nil).want(t, 403, "tenant_sso_required")
		adm.do("GET", "/api/admin/audit", nil, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 403, "tenant_sso_required")
		adm.do("GET", "/api/admin/exports", nil).want(t, 403, "tenant_sso_required")
		in(adm, f.tenB).want(t, 403, "tenant_sso_required")
		// They still sign in, and their own account is theirs.
		adm.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		if loc := f.verifySSO(t, adm, "acme-sso", "dana", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		adm.do("GET", members, nil).want(t, 200, "")
		adm.do("GET", "/api/users", nil).want(t, 200, "")
		// A site administrator enters B's scope without B's proof.
		f.root.do("GET", members, nil).want(t, 200, "")
		f.root.do("GET", "/api/admin/audit", nil, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 200, "")
	})
}

// The lockout of the interim rule is gone: a member of two organisations that
// each require their own single sign-on signs in (with a password, or through
// either one's provider) and enters each by its own.
func TestAMemberOfTwoSSOOnlyOrganisationsEntersEachByItsOwn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.identity(t, f.cOwn, "duo", "sub-carol")
		f.ssoOnly(t, f.admB, f.tenB, true)
		f.ssoOnly(t, f.admC, f.tenC, true)
		duo := f.signIn(t, "duo")
		in(duo, store.DefaultTenantID).want(t, 200, "")
		in(duo, f.tenB).want(t, 403, "tenant_sso_required")
		if r := in(duo, f.tenC).want(t, 403, "tenant_sso_required"); r.body["start"] != "/api/auth/oidc/beta-sso/start" {
			t.Fatal(r.raw)
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		in(duo, f.tenC).want(t, 403, "tenant_sso_required") // B's proof is B's
		// B's provider proves nothing to C, whoever asks it to.
		duo.do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "verify", "tenant": f.tenC}).want(t, 404, "not_found")
		if loc := f.verifySSO(t, duo, "beta-sso", "carol", f.tenC); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		in(duo, f.tenC).want(t, 200, "")
		// Signing in through one organisation's provider is a sign-in (the home works) that proves that one alone.
		viaB := a.newClient("")
		if loc := idp.signIn2(t, viaB, "acme-sso", "alice", nil); loc != "/" || signedInAs(t, viaB) != "duo" {
			t.Fatalf("a member of two organisations cannot use one's provider: %s", loc)
		}
		in(viaB, store.DefaultTenantID).want(t, 200, "")
		in(viaB, f.tenB).want(t, 200, "")
		in(viaB, f.tenC).want(t, 403, "tenant_sso_required")
	})
}

// A social sign-in never fills an SSO organisation's proof; a site SSO offered
// to the organisation does, and proves nothing to one it is not offered to.
func TestASocialSignInNeverProvesAnSSOOrganisationASiteSSOOfferedToItDoes(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social"})).want(t, 201, "")
		f.root.do("POST", "/api/admin/providers", idp.providerBody("corp", map[string]any{"enabled": true, "tenants": []string{f.tenB}})).want(t, 201, "")
		f.identity(t, "soc", "duo", "sub-alice")
		f.identity(t, "corp", "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		f.ssoOnly(t, f.admC, f.tenC, true)

		social := a.newClient("")
		if loc := idp.signIn2(t, social, "soc", "alice", nil); loc != "/" || signedInAs(t, social) != "duo" {
			t.Fatalf("the site's social sign-in follows the site: %s", loc)
		}
		in(social, store.DefaultTenantID).want(t, 200, "")
		in(social, f.tenB).want(t, 403, "tenant_sso_required")
		in(social, f.tenC).want(t, 403, "tenant_sso_required")
		// Nor does the social provider verify for an organisation afterwards.
		social.do("POST", "/api/auth/oidc/soc/start", map[string]any{"intent": "verify", "tenant": f.tenB}).want(t, 404, "not_found")

		corp := a.newClient("")
		if loc := idp.signIn2(t, corp, "corp", "alice", nil); loc != "/" || signedInAs(t, corp) != "duo" {
			t.Fatal(loc)
		}
		in(corp, f.tenB).want(t, 200, "")                    // offered to B
		in(corp, f.tenC).want(t, 403, "tenant_sso_required") // not to C
		corp.do("POST", "/api/auth/oidc/corp/start", map[string]any{"intent": "verify", "tenant": f.tenC}).want(t, 404, "not_found")
		// A password session verifies for B through the site SSO offered to it.
		pass := f.signIn(t, "duo")
		in(pass, f.tenB).want(t, 403, "tenant_sso_required")
		if loc := f.verifySSO(t, pass, "corp", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(pass, f.tenB).want(t, 200, "")
		in(pass, f.tenC).want(t, 403, "tenant_sso_required")
	})
}

// An organisation's signin.social decides whether a social sign-in is one it
// takes; the site's decides whether the person signs in at all. Another
// organisation's provider never speaks for this one.
func TestASignInAnOrganisationDoesNotTakeAsksForItsOwnVerification(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social"})).want(t, 201, "")
		f.identity(t, "soc", "duo", "sub-alice")
		f.identity(t, f.own, "duo", "sub-alice")
		f.admC.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/signin.social", map[string]any{"value": []string{"github"}}).want(t, 200, "")
		social := a.newClient("")
		if loc := idp.signIn2(t, social, "soc", "alice", nil); loc != "/" || signedInAs(t, social) != "duo" {
			t.Fatalf("C's list refused a sign-in to the person's own account: %s", loc)
		}
		in(social, store.DefaultTenantID).want(t, 200, "")
		in(social, f.tenB).want(t, 200, "") // B allows the site's social sign-in
		if r := in(social, f.tenC).want(t, 403, "tenant_sso_required"); r.body["start"] != "/api/auth/oidc/beta-sso/start" {
			t.Fatal(r.raw)
		}
		// Signed in through B's provider: B's administrators control it, so C does not take it.
		viaB := a.newClient("")
		if loc := idp.signIn2(t, viaB, "acme-sso", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		in(viaB, f.tenB).want(t, 200, "")
		in(viaB, f.tenC).want(t, 403, "tenant_sso_required")
		// Registering a passkey in such a session is not presenting one to C (whoever controls B's provider could
		// do that); a passkey presented for C is the person's own proof, and C takes it.
		v := newVKey(f.duoID)
		viaB.register(t, v, "key").want(t, 201, "")
		in(viaB, f.tenC).want(t, 403, "tenant_sso_required")
		viaB.present(t, v, f.tenC).want(t, 204, "")
		in(viaB, f.tenC).want(t, 200, "")
		in(viaB, f.tenB).want(t, 200, "")
	})
}

// An organisation's sessions.* cap the lifetime of its proof, never the
// session: when it passes, that organisation asks again and everything else
// goes on.
func TestAnOrganisationsLifetimesEndItsProofNotTheSession(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.tset(f.admB, f.tenB, "sessions.maxDays", 2).want(t, 200, "")
		duo := f.signIn(t, "duo")
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		// The cookie lasts as the site says, not as B does.
		if r := a.newClient("").do("POST", "/api/login", good("duo")).want(t, 200, ""); sessionMaxAge(r, a.auth.SessionCookieName()) != 90*24*3600 {
			t.Fatalf("the cookie follows an organisation: %d", sessionMaxAge(r, a.auth.SessionCookieName()))
		}
		for range 3 { // used within the idle times, past B's two days
			a.clock.Advance(17 * time.Hour)
			in(duo, store.DefaultTenantID).want(t, 200, "")
		}
		r := in(duo, f.tenB).want(t, 401, "session_expired_for_tenant")
		if r.body["tenant"] != f.tenB || r.body["start"] != "/api/auth/oidc/acme-sso/start" {
			t.Fatal(r.raw)
		}
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 401, "session_expired_for_tenant")
		in(duo, store.DefaultTenantID).want(t, 200, "")
		in(duo, f.tenC).want(t, 200, "")
		if signedInAs(t, duo) != "duo" {
			t.Fatal("the session ended with B's proof")
		}
		if _, vf := verifyOf(t, duo, f.tenB); vf == nil || vf["code"] != "session_expired_for_tenant" {
			t.Fatalf("the session's entry of B: %v", vf)
		}
		// Verifying again for B, in the session: B alone starts over.
		duo.present(t, v, f.tenB).want(t, 204, "")
		in(duo, f.tenB).want(t, 200, "")
		a.clock.Advance(47 * time.Hour)
		in(duo, f.tenB).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		in(duo, f.tenB).want(t, 401, "session_expired_for_tenant")
	})
}

// The idle time of an organisation: a session that sat unused for longer
// loses that organisation's proof, for good (using the session again does not
// bring it back), and keeps the rest.
func TestAnOrganisationsIdleTimeEndsItsProofForGood(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.tset(f.admB, f.tenB, "sessions.idleDays", 1).want(t, 200, "")
		duo := a.newClient("")
		if loc := idp.signIn2(t, duo, "acme-sso", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		a.clock.Advance(23 * time.Hour)
		in(duo, f.tenB).want(t, 200, "")
		a.clock.Advance(25 * time.Hour)
		in(duo, store.DefaultTenantID).want(t, 200, "") // the session is used again, elsewhere
		for range 2 {
			in(duo, f.tenB).want(t, 401, "session_expired_for_tenant")
		}
		if signedInAs(t, duo) != "duo" {
			t.Fatal("the session ended with B's proof")
		}
		// It is recorded on the session: a process that reads it afresh says the same.
		a.auth.Forget(f.duoID)
		in(duo, f.tenB).want(t, 401, "session_expired_for_tenant")
		// With ssoOnly on, a passkey is not the verification B takes: the sign-in from before the idle time
		// does not come back with it.
		f.ssoOnly(t, f.signIn(t, "adm-b"), f.tenB, true) // a new session: the fixture's own sat idle too
		if _, vf := verifyOf(t, duo, f.tenB); vf == nil || len(vf["methods"].([]any)) != 1 || vf["methods"].([]any)[0] != "sso" {
			t.Fatalf("what B asks for: %v", vf)
		}
		duo.present(t, v, f.tenB).want(t, 204, "")
		in(duo, f.tenB).want(t, 401, "session_expired_for_tenant")
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
	})
}

// signin.passkeyRoles of an organisation is judged by the person's role there,
// when they act there: their sign-in is not held for it, and their other
// organisation and their home never ask.
func TestAnOrganisationsPasskeyRolesGateItByTheRoleThere(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		// In C they are an administrator; C asks a passkey of its members only. B asks one of its members.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenC+"/members/"+f.duoID, map[string]any{"role": "admin"}).want(t, 200, "")
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		f.tset(f.admC, f.tenC, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		duo := f.signIn(t, "duo") // not held: signIn checks
		in(duo, store.DefaultTenantID).want(t, 200, "")
		in(duo, f.tenC).want(t, 200, "") // an administrator there
		r := in(duo, f.tenB).want(t, 403, "passkey_required")
		if r.body["tenant"] != f.tenB {
			t.Fatal(r.raw)
		}
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "passkey_required")
		if _, vf := verifyOf(t, duo, f.tenB); vf == nil || vf["code"] != "passkey_required" {
			t.Fatalf("the session's entry of B: %v", vf)
		}
		in(f.signIn(t, "adm-b"), f.tenB).want(t, 200, "") // B's administrator is not of the role
		// With no passkey there is none to present.
		duo.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 409, "no_passkey")
		// Their first passkey, registered in this session, opens B at once (as it lifts a hold).
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		in(duo, f.tenB).want(t, 200, "")
		// A new password session of someone who has a passkey: B asks for it, and adding another passkey
		// is not presenting one.
		again := f.signIn(t, "duo")
		in(again, f.tenB).want(t, 403, "passkey_required")
		again.register(t, newVKey(f.duoID), "second").want(t, 201, "")
		in(again, f.tenB).want(t, 403, "passkey_required")
		// A ceremony is answered by the session that began it only.
		other := f.signIn(t, "duo")
		b := again.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, b))
		if err != nil {
			t.Fatal(err)
		}
		other.do("POST", "/api/session/verify/passkey/finish?ceremony="+url.QueryEscape(b.body["ceremony"].(string)),
			virtualwebauthn.CreateAssertionResponse(v.rp, v.auth, v.cred, *opts), tenantHeader, store.DefaultTenantID).want(t, 401, "passkey_failed")
		in(other, f.tenB).want(t, 403, "passkey_required")
		again.present(t, v, f.tenB).want(t, 204, "")
		in(again, f.tenB).want(t, 200, "")
		// Signing in with the passkey proves it from the start.
		pk := a.newClient("")
		pk.signInWithPasskey(t, v, "duo", "").want(t, 200, "")
		in(pk, f.tenB).want(t, 200, "")
		// Nobody is verified for an organisation they are not in.
		again.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": fakeID}, tenantHeader, store.DefaultTenantID).want(t, 404, "not_found")
	})
}

// Decision 4: a passkey added by a session in which none was presented, while
// the account had one already, is not a passkey presented: a stolen password
// could add its own. It presents nothing to that session or any other (it is
// not offered by the ceremony, and the answer of one is refused), until the
// session has presented a passkey the account had.
func TestAPasskeyAddedWithoutPresentingOneVerifiesNothing(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		first := newVKey(f.duoID)
		f.signIn(t, "duo").register(t, first, "first").want(t, 201, "")
		stolen := f.signIn(t, "duo")
		added := newVKey(f.duoID)
		stolen.register(t, added, "added").want(t, 201, "")
		in(stolen, f.tenB).want(t, 403, "passkey_required")
		// Not offered: the ceremony lists the passkey the account had only.
		begin := func(c *client, tenant string) result {
			t.Helper()
			return c.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": tenant}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		}
		b := begin(stolen, f.tenB)
		if raw := optionsJSON(t, b); strings.Contains(raw, base64.RawURLEncoding.EncodeToString(added.cred.ID)) ||
			!strings.Contains(raw, base64.RawURLEncoding.EncodeToString(first.cred.ID)) {
			t.Fatalf("the ceremony offers: %s", raw)
		}
		// And refused when answered all the same, for the organisation or for the session alone.
		answer := func(c *client, v *vkey, b result) result {
			t.Helper()
			opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, b))
			if err != nil {
				t.Fatal(err)
			}
			return c.do("POST", "/api/session/verify/passkey/finish?ceremony="+url.QueryEscape(b.body["ceremony"].(string)),
				virtualwebauthn.CreateAssertionResponse(v.rp, v.auth, v.cred, *opts), tenantHeader, store.DefaultTenantID)
		}
		answer(stolen, added, b).want(t, 409, "passkey_not_presentable")
		answer(stolen, added, begin(stolen, "")).want(t, 409, "passkey_not_presentable")
		in(stolen, f.tenB).want(t, 403, "passkey_required")
		// Nor in a password session signed in after it was added.
		later := f.signIn(t, "duo")
		answer(later, added, begin(later, f.tenB)).want(t, 409, "passkey_not_presentable")
		in(later, f.tenB).want(t, 403, "passkey_required")
		// The passkey the account had opens it; one added after that is presented as any other.
		stolen.present(t, first, f.tenB).want(t, 204, "")
		in(stolen, f.tenB).want(t, 200, "")
		third := newVKey(f.duoID)
		stolen.register(t, third, "third").want(t, 201, "")
		fresh := f.signIn(t, "duo")
		fresh.present(t, third, f.tenB).want(t, 204, "")
		in(fresh, f.tenB).want(t, 200, "")
		// A session in which a passkey was presented may present the added one too.
		fresh.present(t, added, f.tenB).want(t, 204, "")
	})
}

// Verifying for an organisation never switches the session to another
// account: an identity that is someone else's is refused, and an identity
// linked to nobody counts only by the owner's rule (its address is verified by
// the provider, on a verified domain of the organisation, and a verified
// address of this very account).
func TestVerifyingWithAnotherAccountsIdentityIsRefused(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.member(t, f.admB, "bm")
		f.identity(t, f.own, "bm", "sub-alice") // alice is bm's
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		closed := func(why string) {
			t.Helper()
			if signedInAs(t, duo) != "duo" {
				t.Fatalf("%s: the session is someone else's now", why)
			}
			in(duo, f.tenB).want(t, 403, "tenant_sso_required")
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/?verify_error=different_account" {
			t.Fatal(loc)
		}
		closed("another person's identity")
		// An identity nobody has, whose address is not this account's.
		if loc := f.verifySSO(t, duo, "acme-sso", "dana", f.tenB); loc != "/?verify_error=different_account" {
			t.Fatal(loc)
		}
		closed("an address the account does not hold")
		// The account holds the address, unverified: not enough.
		ctx := context.Background()
		if _, err := store.AddEmail(ctx, a.st.Q(), f.duoID, "dana@acme.example", false, "", false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "dana", f.tenB); loc != "/?verify_error=different_account" {
			t.Fatal(loc)
		}
		closed("an unverified address")
		// Verified by the person: the rule holds, B opens, and no link was made.
		if _, err := a.st.Q().Exec(ctx, `UPDATE user_emails SET verified = 1, verified_by = '' WHERE user_id = ? AND email_key = ?`, f.duoID, "dana@acme.example"); err != nil {
			t.Fatal(err)
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "dana", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		if _, err := store.FindUserLink(ctx, a.st.Q(), f.own, f.duoID); err == nil {
			t.Fatal("verifying by the address linked the identity to the account")
		}
		// An address off the organisation's domains proves nothing, whoever holds it.
		erin := f.signIn(t, "duo")
		if _, err := store.AddEmail(ctx, a.st.Q(), f.duoID, "erin@elsewhere.example", true, "", false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if loc := f.verifySSO(t, erin, "acme-sso", "erin", f.tenB); loc != "/?verify_error=different_account" {
			t.Fatal(loc)
		}
		in(erin, f.tenB).want(t, 403, "tenant_sso_required")
		// A site administrator is never verified through an organisation's provider (nor asked to be).
		f.root.do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "verify", "tenant": f.tenB}).want(t, 404, "not_found")
		// Nor anyone without a session, nor for a tenant they are not in.
		a.newClient("").do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "verify", "tenant": f.tenB}).want(t, 401, "unauthenticated")
		f.signIn(t, "adm-c").do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "verify", "tenant": f.tenB}).want(t, 404, "not_found")
	})
}

// A disabled organisation shuts its own context, never the account; a
// suspended membership reaches nothing of the organisation, changes nothing
// else and takes its proof with it, as a membership that ends does.
func TestDisabledSuspendedAndRemoved(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.member(t, f.admB, "bm")
		duo, bm := f.signIn(t, "duo"), f.signIn(t, "bm")
		home := store.DefaultTenantID
		tok := duo.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "tenant": f.tenB, "spaces": []string{f.spaceB}}, tenantHeader, home).want(t, 201, "")
		bearer := a.newClient("")
		bearer.headers["Authorization"] = "Bearer " + tok.body["secret"].(string)
		bearer.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")

		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		for _, c := range []*client{duo, bm} {
			if signedInAs(t, c) == "" {
				t.Fatal("disabling an organisation ended a member's session")
			}
			in(c, home).want(t, 200, "")
			c.do("GET", "/api/account", nil, tenantHeader, home).want(t, 200, "")
			if r := in(c, f.tenB).want(t, 403, "tenant_disabled"); r.body["start"] != nil {
				t.Fatal(r.raw)
			}
		}
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_disabled")
		in(duo, f.tenC).want(t, 200, "")
		if _, v := verifyOf(t, duo, f.tenB); v == nil || v["code"] != "tenant_disabled" {
			t.Fatalf("the session's entry of B: %v", v)
		}
		f.signIn(t, "bm") // and its people still sign in
		if bearer.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).code == 200 {
			t.Fatal("a token bound to a disabled organisation works")
		}
		duo.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": f.tenB}, tenantHeader, home).want(t, 404, "not_found")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": false}).want(t, 200, "")
		in(duo, f.tenB).want(t, 200, "")
		in(bm, f.tenB).want(t, 200, "")

		// Suspended in B, whose rule is on: they sign in as before and B is not theirs to name.
		f.ssoOnly(t, f.admB, f.tenB, true)
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.duoID, map[string]any{"state": "suspended"}).want(t, 200, "")
		in(duo, f.tenB).want(t, 404, "not_found")
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 404, "not_found")
		in(duo, home).want(t, 200, "")
		in(duo, f.tenC).want(t, 200, "")
		fresh := f.signIn(t, "duo")
		in(fresh, f.tenC).want(t, 200, "")
		fresh.do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "verify", "tenant": f.tenB}).want(t, 404, "not_found")
		if e, v := verifyOf(t, fresh, f.tenB); e == nil || e["state"] != "suspended" || v != nil {
			t.Fatalf("a suspended membership is listed, with nothing to verify: %v", e)
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.duoID, map[string]any{"state": "active"}).want(t, 200, "")
		// The suspension took the proof made before: reinstated, the session verifies again.
		in(duo, f.tenB).want(t, 403, "tenant_sso_required")
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")

		// Removed with a live proof, and made a member again: the proof went with the membership.
		f.root.do("DELETE", "/api/admin/tenants/"+f.tenB+"/members/"+f.duoID, nil).want(t, 204, "")
		in(duo, f.tenB).want(t, 404, "not_found")
		in(duo, f.tenC).want(t, 200, "")
		f.join(t, f.tenB, f.duoID, "member")
		in(duo, f.tenB).want(t, 403, "tenant_sso_required")
	})
}

// The gate reads the session cache, the settings' cache and the providers in
// memory: once warm, neither an open gate nor a closed one costs a read of the
// settings from the database.
func TestTheGateReadsNothingFromTheDatabase(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.cOwn, "duo", "sub-carol")
		f.ssoOnly(t, f.admB, f.tenB, true)
		f.ssoOnly(t, f.admC, f.tenC, true)
		f.tset(f.root, f.tenC, "sessions.maxDays", 30).want(t, 200, "")
		f.tset(f.root, f.tenC, "signin.passkeyRoles", []string{"admin"}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		if loc := f.verifySSO(t, duo, "beta-sso", "carol", f.tenC); loc != "/" {
			t.Fatal(loc)
		}
		warm := func() {
			in(duo, f.tenC).want(t, 200, "")
			in(duo, f.tenB).want(t, 403, "tenant_sso_required")
			duo.do("GET", "/api/spaces/"+f.spaceC+"/tree", nil).want(t, 200, "")
			duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
			duo.do("GET", "/api/session", nil).want(t, 200, "")
		}
		warm()
		computes := auth.SettingsComputes(a.auth)
		// The session's row is gone from the database: what it proved is answered from the cache alone.
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM sessions WHERE user_id = ?`, f.duoID); err != nil {
			t.Fatal(err)
		}
		for range 30 {
			warm()
		}
		if n := computes.Load(); n != 0 {
			t.Fatalf("%d reads of the settings from the database in 150 requests", n)
		}
	})
}

// Nothing changes for a person of one organisation with no rules of its own,
// nor for one of none: the same sign-in, the same lists, nothing to verify.
func TestAPersonOfOneOrganisationWithNoRulesSeesNoChange(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.member(t, f.admB, "bm")
		f.admB.do("POST", "/api/spaces/"+f.spaceB+"/members", map[string]any{"username": "bm", "role": "editor"}).want(t, 201, "")
		solo := a.addUser("solo", pw, "member")
		bm := f.signIn(t, "bm")
		if got := spaceNames(bm.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Space B") {
			t.Fatalf("their organisation's spaces, with no header: %v", got)
		}
		bm.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
		bm.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "spaces": []string{f.spaceB}}).want(t, 201, "")
		u := bm.do("GET", "/api/session", nil).want(t, 200, "").user()
		if e := u["tenants"].([]any)[0].(map[string]any); u["current"] != f.tenB || e["verify"] != nil {
			t.Fatalf("the session: %v", u)
		}
		if l := solo.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any); len(l) != 1 {
			t.Fatalf("a person of no organisation: %v", l)
		}
		if u := solo.do("GET", "/api/session", nil).want(t, 200, "").user(); len(u["tenants"].([]any)) != 0 {
			t.Fatalf("%v", u)
		}
		// Through their organisation's provider, as before.
		f.identity(t, f.own, "bm", "sub-alice")
		via := a.newClient("")
		if loc := idp.signIn2(t, via, "acme-sso", "alice", nil); loc != "/" || signedInAs(t, via) != "bm" {
			t.Fatal(loc)
		}
		via.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
	})
}

// The isolation table's caller of 3.7 PR 6: a member of B whose session lacks
// what B asks for (B requires a passkey of its members; they signed in with a
// password). Every route that needs a session answers the gate's refusal when
// the request acts in B, before its key, its feature or its body is looked at,
// and names nothing of B; from their personal home, every route that names B
// by a space or by its id answers the same. The routes that stay open are the
// ones listed here, and no other.
func TestAMemberWithoutTheOrganisationsProofIsRefusedOnEveryRoute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.passkeyRoles", map[string]any{"value": []string{"member"}}).want(t, 200, "")
		signIn := func(header string) *client {
			c := a.newClient("")
			c.do("POST", "/api/login", good("mem-b")).want(t, 200, "")
			c.headers[tenantHeader] = header
			return c
		}
		inB, atHome, plain := signIn(f.tenB), signIn(store.DefaultTenantID), signIn("")
		delete(plain.headers, tenantHeader) // no header: their only organisation is where they act
		free := map[string]bool{
			"PUT /api/session/tenant": true, "GET /api/account": true,
			"GET /api/account/tenants/{tenant}/leave": true, "DELETE /api/account/tenants/{tenant}": true,
			"POST /api/account/invites/accept": true, "GET /api/account/joinable": true, "POST /api/join-requests": true, "POST /api/tenants": true, "DELETE /api/account/join-requests/{id}": true,
			"GET /api/account/passkeys": true, "POST /api/account/passkeys/begin": true, "POST /api/account/passkeys/finish": true,
			"PATCH /api/account/passkeys/{id}": true, "DELETE /api/account/passkeys/{id}": true,
			"POST /api/session/verify/passkey/begin": true, "POST /api/session/verify/passkey/finish": true,
			"POST /api/session/emergency/begin": true, "POST /api/session/emergency/finish": true,
			"GET /api/session/reverify":                 true,
			"POST /api/session/reverify/password":       true,
			"POST /api/session/reverify/passkey/begin":  true,
			"POST /api/session/reverify/passkey/finish": true,
			"POST /api/session/reverify/email/begin":    true,
			"POST /api/session/reverify/email/finish":   true,
		}
		b := f.bIDs()
		checked := 0
		for _, rt := range api.Routes() {
			key := rt.Method + " " + rt.Pattern
			if rt.ProofFree != free[key] {
				t.Errorf("%s: open without the proof is %v here and %v in the server", key, free[key], rt.ProofFree)
			}
			if rt.Public {
				continue
			}
			if key == "DELETE /api/account/tenants/{tenant}" {
				continue // it is open without the proof and does what it says: the person leaves B (leave_test.go)
			}
			entry := isolationRoutes[key]
			entry.ids = nil // B's own ids, not the ones an entry makes for its own check
			path, body := f.build(rt, entry, true)
			if e := isolationRoutes[key]; e.kind == isoEcho {
				path = rt.Pattern + e.queryOf(f, f.spaceB)
			}
			var extra []string
			if rt.Upload {
				extra = []string{"Content-Type", "application/octet-stream"}
			}
			for name, c := range map[string]*client{"in B": inB, "with no header": plain, "at home": atHome} {
				if name == "at home" && !rt.Space && !strings.Contains(rt.Pattern, "{tenant}") {
					continue // it acts in the home: B is not entered
				}
				r := c.do(rt.Method, path, body, extra...)
				if free[key] {
					if r.body["error"] == "passkey_required" {
						t.Errorf("%s %s: refused for B's proof: %s", key, name, r.raw)
					}
					continue
				}
				if shape(r) != "403 passkey_required" || r.body["tenant"] != f.tenB {
					t.Errorf("%s %s (%s): want 403 passkey_required of B, got %d %s", key, name, path, r.code, r.raw)
					continue
				}
				for _, id := range b {
					if id != f.tenB && strings.Contains(r.raw, id) {
						t.Errorf("%s %s: the refusal names %q of B: %s", key, name, id, r.raw)
					}
				}
				checked++
			}
		}
		if checked < 400 {
			t.Fatalf("only %d refusals were checked", checked)
		}
		// What needs no session says nothing of B either.
		if l := inB.do("GET", "/api/meta", nil).want(t, 200, "").body["spaces"].([]any); len(l) != 0 {
			t.Fatalf("the meta: %v", l)
		}
		// Across places, from the home: B's space is as one that is not there, and its problems are not listed.
		if r := atHome.do("GET", "/api/sync/heads?space="+f.spaceB, nil).want(t, 200, ""); len(r.body["heads"].(map[string]any)) != 0 {
			t.Fatalf("a head of B's space without B's proof: %s", r.raw)
		}
		for _, p := range []string{"/api/spaces", "/api/notifications", "/api/notifications/unread", "/api/account/tokens", "/api/account/grants"} {
			r := atHome.do("GET", p, nil).want(t, 200, "")
			for _, id := range b {
				if strings.Contains(r.raw, id) {
					t.Errorf("%s at home names %q of B: %s", p, id, r.raw)
				}
			}
		}
	})
}

// An organisation a request names in its body is entered by its proof like
// the one the request acts in: an administrator of two organisations does not
// reach the one that asks for more from the context of the other.
func TestATenantNamedInTheBodyIsEnteredByItsProof(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		for _, tenant := range []string{f.tenB, f.tenC} {
			f.root.do("PATCH", "/api/admin/tenants/"+tenant+"/members/"+f.duoID, map[string]any{"role": "admin"}).want(t, 200, "")
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.passkeyRoles", map[string]any{"value": []string{"admin"}}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		duo.headers[tenantHeader] = f.tenC
		duo.do("GET", "/api/admin/tenants/"+f.tenC+"/members", nil).want(t, 200, "")
		for _, c := range []struct {
			path string
			body map[string]any
		}{
			{"/api/invites", map[string]any{"role": "member", "tenant": f.tenB}},
			{"/api/admin/users", map[string]any{"username": "newbie", "tenant": f.tenB}},
			{"/api/admin/members/batch", map[string]any{"tenant": f.tenB, "dryRun": true, "rows": []any{map[string]any{"user": "x@acme.example"}}}},
			{"/api/admin/confirm", map[string]any{"action": "domain_join_off", "tenant": f.tenB, "domain": "acme.example"}},
			{"/api/account/tokens", map[string]any{"name": "t", "access": "read", "tenant": f.tenB, "spaces": []string{f.spaceB}}},
		} {
			if r := duo.do("POST", c.path, c.body); r.code != 403 || r.body["error"] != "passkey_required" || r.body["tenant"] != f.tenB {
				t.Errorf("%s naming B from C: %d %s", c.path, r.code, r.raw)
			}
		}
		// The same in C, which asks nothing, is not refused for a proof.
		if r := duo.do("POST", "/api/invites", map[string]any{"role": "member", "tenant": f.tenC}); r.code != 201 {
			t.Fatalf("an invite into C: %d %s", r.code, r.raw)
		}
	})
}

// An OAuth grant bound to an organisation is authorised by that organisation's
// proof in the session that approves it, and the consent page lists nothing of
// an organisation the session has not proved itself to.
func TestAGrantIsAuthorisedByTheOrganisationsProofAtConsent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		_, inB, home := f.dualSpaces(t)
		// B asks a passkey of its members; the dual person signed in with a password.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.passkeyRoles", map[string]any{"value": []string{"member"}}).want(t, 200, "")
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		req := startConsent(t, f.dual, params(cid, ch))
		info := f.dual.do("GET", "/api/oauth/consent?req="+req, nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		if strings.Contains(info.raw, inB) || strings.Contains(info.raw, "Dual B") || !strings.Contains(info.raw, home) {
			t.Fatalf("the consent page lists a space of B without B's proof: %s", info.raw)
		}
		dec := func(tenant string, spaces ...string) result {
			return f.dual.do("POST", "/api/oauth/consent", map[string]any{"req": req, "approve": true, "spaces": spaces, "access": "read", "tenant": tenant},
				tenantHeader, store.DefaultTenantID)
		}
		if r := dec(f.tenB, inB).want(t, 403, "passkey_required"); r.body["tenant"] != f.tenB {
			t.Fatal(r.raw)
		}
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM oauth_grants WHERE user_id = ? AND client_id = ?`, f.userDual, cid).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a grant was made: %d %v", n, err)
		}
		// The personal home asks nothing.
		dec(store.DefaultTenantID, home).want(t, 200, "")
	})
}

// The heads of spaces ask each space's organisation for its proof; a space
// whose organisation cannot be read is answered as one that is not there,
// never with its head.
func TestTheHeadsOfASpaceWhoseOrganisationIsUnknownAreMissing(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		// Renamed before the rule turns on: B's administrator is asked for its single sign-on after.
		f.admB.do("PATCH", "/api/spaces/"+f.spaceB, map[string]any{"name": "Renamed"}).want(t, 200, "")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		home := store.DefaultTenantID
		heads := func() map[string]any {
			t.Helper()
			r := duo.do("GET", "/api/sync/heads?space="+f.spaceB, nil, tenantHeader, home).want(t, 200, "")
			return r.body["heads"].(map[string]any)
		}
		if h := heads(); len(h) != 0 {
			t.Fatalf("B's head without its proof: %v", h)
		}
		// Its row cannot be found: its tenant is unknown.
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM spaces WHERE id = ?`, f.spaceB); err != nil {
			t.Fatal(err)
		}
		if h := heads(); len(h) != 0 {
			t.Fatalf("the head of a space whose organisation is unknown: %v", h)
		}
	})
}

// An administrator reaching a space of their organisation they are not a
// member of is asked the organisation's proof before the space is opened: a
// refused request never opens (or restores) it.
func TestAnAdministratorsWayIntoASpaceAsksTheProofBeforeOpeningIt(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.duoID, map[string]any{"role": "admin"}).want(t, 200, "")
		other := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Not duo's"}).want(t, 201, "").body["id"].(string)
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"admin"}).want(t, 200, "")
		// Closed: switched off and on again.
		f.root.do("POST", "/api/admin/spaces/"+other+"/disable", "{}").want(t, 204, "")
		f.root.do("POST", "/api/admin/spaces/"+other+"/enable", "{}").want(t, 204, "")
		a.mgr.Trim()
		open := a.mgr.OpenCount()
		duo := f.signIn(t, "duo")
		duo.do("GET", "/api/spaces/"+other+"/members", nil, tenantHeader, store.DefaultTenantID).want(t, 403, "passkey_required")
		if n := a.mgr.OpenCount(); n != open {
			t.Fatalf("the refused request opened the space (%d open, %d before)", n, open)
		}
	})
}

// A proof made through a provider that is disabled afterwards counts for
// nothing: the provider no longer speaks for the organisation.
func TestAProofThroughADisabledProviderCountsForNothing(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		// Signed in through B's own single sign-on: B does not ask for a passkey.
		viaB := a.newClient("")
		if loc := idp.signIn2(t, viaB, "acme-sso", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		in(viaB, f.tenB).want(t, 200, "")
		// Verified for B through it in a password session.
		duo := f.signIn(t, "duo")
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+f.own, map[string]any{"enabled": false}).want(t, 200, "")
		for _, c := range []*client{viaB, duo} {
			if signedInAs(t, c) != "duo" {
				t.Fatal("disabling the provider ended the session")
			}
			in(c, f.tenB).want(t, 403, "passkey_required")
		}
	})
}

// Presenting a passkey for an organisation never takes away the single
// sign-on the session proved to it: the stronger proof stays.
func TestAPasskeyDoesNotReplaceTheOrganisationsSingleSignOn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		in(duo, f.tenB).want(t, 200, "")
		duo.present(t, v, f.tenB).want(t, 204, "")
		in(duo, f.tenB).want(t, 200, "")
	})
}

// The account's own page names the groups of an organisation only to a
// session that may act in it.
func TestTheAccountListsTheGroupsOfAnOrganisationOnlyWithItsProof(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.admB.groupAdd(t, f.admB.mkGroup(t, "Secret crew of B", "local"), f.duoID).want(t, 200, "")
		f.admC.groupAdd(t, f.admC.mkGroup(t, "Crew of C", "local"), f.duoID).want(t, 200, "")
		f.ssoOnly(t, f.admB, f.tenB, true)
		duo := f.signIn(t, "duo")
		names := func() string {
			t.Helper()
			r := duo.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
			var out []string
			for _, g := range r.body["groups"].([]any) {
				out = append(out, g.(map[string]any)["name"].(string))
			}
			return strings.Join(out, ",")
		}
		if got := names(); got != "Crew of C" {
			t.Fatalf("the groups without B's proof: %s", got)
		}
		if loc := f.verifySSO(t, duo, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		if got := names(); got != "Crew of C,Secret crew of B" {
			t.Fatalf("the groups with B's proof: %s", got)
		}
	})
}

// A verification checks the membership and then writes the proof: a suspension
// that commits in between (here, while the verification reads the
// organisation's domains, after its check of the membership) leaves no proof
// behind, so the person reinstated later verifies again.
func TestAVerificationOvertakenByASuspensionLeavesNoProof(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	var armed atomic.Pointer[func()]
	opts := providersOpts()
	opts.mod = func(cfg *auth.Config) {
		domainsOf := cfg.OrgDomains
		cfg.OrgDomains = func(ctx context.Context, tenant string) []string {
			if armed.Load() != nil && calledFrom(".ssoVerify") {
				if fn := armed.Swap(nil); fn != nil {
					(*fn)()
				}
			}
			return domainsOf(ctx, tenant)
		}
	}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		u, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "dana", Name: "Dana", Email: "dana@acme.example", EmailVerified: true, Role: "member", Password: pw})
		if err != nil {
			t.Fatal(err)
		}
		f.join(t, f.tenB, u.ID, "member")
		f.ssoOnly(t, f.admB, f.tenB, true)
		dana := f.signIn(t, "dana")
		in(dana, f.tenB).want(t, 403, "tenant_sso_required")
		suspend := func() {
			if err := store.SetMembershipState(context.Background(), a.st.Q(), f.tenB, u.ID, store.MemberSuspended); err != nil {
				t.Error(err)
			}
		}
		armed.Store(&suspend)
		f.verifySSO(t, dana, "acme-sso", "dana", f.tenB)
		if armed.Load() != nil {
			t.Fatal("the verification did not read the domains")
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+u.ID, map[string]any{"state": "active"}).want(t, 200, "")
		in(dana, f.tenB).want(t, 403, "tenant_sso_required")
	})
}
