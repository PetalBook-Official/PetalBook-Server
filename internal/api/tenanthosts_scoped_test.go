package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Review round 1 of 5.14 part 1: a session on an organisation's host is scoped to
// it, a ticket is redeemed by the person's own POST, passkeys stay on the app's
// host, and a captcha solved on a host the server serves counts.

func proofsOf(t *testing.T, a *acc, c *client) map[string]store.Proof {
	t.Helper()
	var raw string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT proofs FROM sessions WHERE id = ?`, sessionID(a, c)).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Proof{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestASessionOnAnOrganisationsHostActsOnlyInThatOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA, inB, home := f.dualSpaces(t)
		own := verifyHost(t, a, f.admB, "docs.acme.example")
		for _, how := range []string{"slug host by handoff", "slug host by password", "own host by handoff", "own host by password"} {
			host := acmeHost
			if strings.HasPrefix(how, "own") {
				host = own
			}
			var c *client
			if strings.HasSuffix(how, "handoff") {
				app := a.signedInOn(t, "", "dual")
				c = a.on(host)
				redeem(c, handoff(t, app, host)).want(t, http.StatusSeeOther, "")
			} else {
				c = a.signedInOn(t, host, "dual")
			}
			// What is acme's is theirs; nothing else is.
			if got := spaceNames(c.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Dual B") {
				t.Errorf("%s: lists %v", how, got)
			}
			c.do("GET", "/api/spaces/"+inB+"/tree", nil).want(t, 200, "")
			for name, path := range map[string]string{"their personal space": "/api/spaces/" + home + "/tree", "another organisation's space": "/api/spaces/" + inA + "/tree"} {
				if r := c.do("GET", path, nil); r.code != 403 && r.code != 404 {
					t.Errorf("%s: %s: %d %s", how, name, r.code, r.raw)
				}
			}
			for _, h := range []string{store.DefaultTenantID, f.tenA, "globex"} {
				if r := c.do("GET", "/api/spaces", nil, tenantHeader, h); r.code == 200 {
					t.Errorf("%s: acting in %s by the header: %s", how, h, r.raw)
				}
				if r := c.do("GET", "/api/spaces/"+inA+"/tree", nil, tenantHeader, h); r.code == 200 {
					t.Errorf("%s: another organisation's space acting in %s: %s", how, h, r.raw)
				}
			}
			if r := c.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenA}); r.code == 200 {
				t.Errorf("%s: the session's choice was widened: %s", how, r.raw)
			}
			s := sessionOf(t, c)
			u := s["user"].(map[string]any)
			if u["scoped"] != f.tenB || len(u["tenants"].([]any)) != 1 || currentOf(s) != f.tenB {
				t.Errorf("%s: the session says %v", how, u)
			}
			c.do("GET", "/api/account", nil).want(t, 403, "")
		}
	})
}

func TestAHandoffToAnOrganisationsHostCarriesOnlyThatOrganisationsProof(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := providersOpts()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		f.tset(f.admC, f.tenC, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		duo.present(t, v, f.tenB).want(t, 204, "")
		duo.present(t, v, f.tenC).want(t, 204, "")
		app := proofsOf(t, a, duo)
		if app[f.tenB].At == 0 || app[f.tenC].At == 0 {
			t.Fatalf("the app's session proved B and C: %v", app)
		}
		onB := a.on(acmeHost)
		redeem(onB, handoff(t, duo, acmeHost)).want(t, http.StatusSeeOther, "")
		got := proofsOf(t, a, onB)
		if _, c := got[f.tenC]; c || got[f.tenB].At == 0 || got[store.DefaultTenantID].Only != f.tenB || len(got) != 2 {
			t.Fatalf("B's host holds B's proof and the sign-in, scoped to B, and nothing of C: %v", got)
		}
		if got[store.DefaultTenantID].Method != app[store.DefaultTenantID].Method {
			t.Errorf("the sign-in's method is the app session's")
		}
		onC := a.on("beta." + orgBase)
		redeem(onC, handoff(t, duo, "beta."+orgBase)).want(t, http.StatusSeeOther, "")
		if got := proofsOf(t, a, onC); got[f.tenB].At != 0 || got[f.tenC].At == 0 || got[store.DefaultTenantID].Only != f.tenC {
			t.Fatalf("C's host holds C's: %v", got)
		}
		// And it works there: B's host lists B's space with the proof it was given.
		if got := spaceNames(onB.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Space B") {
			t.Fatalf("%v", got)
		}
		// A session that proved nothing gets nothing more on the other side.
		pw := f.signIn(t, "duo")
		onB2 := a.on(acmeHost)
		redeem(onB2, handoff(t, pw, acmeHost)).want(t, http.StatusSeeOther, "")
		onB2.do("GET", "/api/spaces", nil).want(t, 403, "passkey_required")
	})
}

func TestOnlyAnActiveMemberIsCarriedToAnOrganisationsHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		own := verifyHost(t, a, f.admA, "docs.globex.example")
		for _, who := range []string{"adm-b", "mem-b"} { // members of acme only
			c := a.signedInOn(t, "", who)
			for _, h := range []string{globexHost, own} {
				c.do("POST", "/api/session/handoff", map[string]any{"host": h}).want(t, 403, "forbidden")
			}
			c.do("POST", "/api/session/handoff", map[string]any{"host": acmeHost}).want(t, 200, "")
			c.do("POST", "/api/session/handoff", map[string]any{"host": "notes.example.test"}).want(t, 200, "")
		}
		// A site administrator who is in no organisation is not carried into one either.
		f.root.do("POST", "/api/session/handoff", map[string]any{"host": acmeHost}).want(t, 403, "forbidden")
		// Nothing was made for the refusals.
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM session_handoffs WHERE host IN (?, ?)`, globexHost, own).Scan(&n); err != nil || n != 0 {
			t.Fatalf("tickets for a host the person is not in: %d %v", n, err)
		}
	})
}

func pageOf(t *testing.T, c *client, path string) result {
	t.Helper()
	r := c.do("GET", path, nil)
	return r
}

func TestAGETOfAHandoffMakesNoSessionAndOnlyThePersonsOwnPOSTDoes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		newTenFx(t, a)
		app := a.signedInOn(t, "", "dual")
		path := handoff(t, app, acmeHost)
		sessions := func() int {
			var n int
			if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := sessions()
		visitor := a.on(acmeHost)
		r := pageOf(t, visitor, path)
		if r.code != 200 || len(r.resp.Cookies()) != 0 || sessions() != before || len(visitor.cookies) != 0 {
			t.Fatalf("a GET makes nothing: %d %v", r.code, r.resp.Cookies())
		}
		for _, want := range []string{"dual", "Acme", `action="/auth/handoff"`, `method="post"`} {
			if !strings.Contains(r.raw, want) {
				t.Errorf("the page does not say %q:\n%s", want, r.raw)
			}
		}
		// A browser posts the form of a no-referrer page with the origin "null", which is refused
		// below as another site's: no person could go on. Nor may the page say otherwise itself.
		if h := r.resp.Header; h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "same-origin" || strings.Contains(r.raw, "referrer") {
			t.Errorf("headers %v\n%s", h, r.raw)
		}
		if csp := r.resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "form-action 'self'") {
			t.Errorf("the page can be framed or posted elsewhere: %q", csp)
		}
		// Another site cannot make the POST: neither a form from there nor a script.
		ticket := strings.TrimPrefix(path, "/auth/handoff?t=")
		form := "t=" + url.QueryEscape(ticket)
		ct := []string{"Content-Type", "application/x-www-form-urlencoded"}
		for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}, {"Origin", "null"}, {"Origin", "https://" + globexHost}} {
			c := a.on(acmeHost)
			if r := c.do("POST", "/auth/handoff", form, append(ct, h...)...); r.code != 403 || len(c.cookies) != 0 {
				t.Errorf("POST with %v: %d %s", h, r.code, r.raw)
			}
		}
		if sessions() != before {
			t.Fatal("a refused POST made a session")
		}
		// JSON is not the form (the page's own form is what posts).
		a.on(acmeHost).do("POST", "/auth/handoff", map[string]any{"t": ticket}).want(t, 415, "")
		// The ticket was not used up by the refusals: the person's own POST works.
		c := a.on(acmeHost)
		if r := redeem(c, path); r.code != 303 || r.resp.Header.Get("Location") != "/" || len(c.cookies) == 0 || sessions() != before+1 {
			t.Fatalf("%d %v", r.code, r.resp.Header)
		}
	})
}

func TestASessionOfAnotherAccountIsReplacedOnlyByTheExplicitChoice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		newTenFx(t, a)
		app := a.signedInOn(t, "", "dual")
		// The browser already has acme's session of somebody else.
		c := a.signedInOn(t, acmeHost, "adm-b")
		old := c.session(t)
		path := handoff(t, app, acmeHost)
		page := pageOf(t, c, path)
		if page.code != 200 || !strings.Contains(page.raw, "adm-b") || !strings.Contains(page.raw, `name="replace"`) || !strings.Contains(strings.ToLower(page.raw), "already signed in") {
			t.Fatalf("the page says who is signed in, and asks:\n%s", page.raw)
		}
		if len(page.resp.Cookies()) != 0 {
			t.Fatal("the page changed the session")
		}
		// The POST without the choice changes nothing and keeps the ticket.
		if r := redeem(c, path); r.code != 409 || len(r.resp.Cookies()) != 0 || c.session(t) != old {
			t.Fatalf("without the choice: %d %v", r.code, r.resp.Header)
		}
		if u := sessionOf(t, c)["user"].(map[string]any); u["username"] != "adm-b" {
			t.Fatalf("%v", u)
		}
		// With it, the session is the other account's.
		u, _ := url.Parse(path)
		r := c.do("POST", "/auth/handoff", "t="+url.QueryEscape(u.Query().Get("t"))+"&replace=1", "Content-Type", "application/x-www-form-urlencoded", "Origin", "https://"+acmeHost)
		if r.code != 303 || c.session(t) == old {
			t.Fatalf("with the choice: %d %v", r.code, r.resp.Header)
		}
		if u := sessionOf(t, c)["user"].(map[string]any); u["username"] != "dual" {
			t.Fatalf("%v", u)
		}
		// The replaced session is over.
		gone := a.on(acmeHost)
		gone.cookies[a.auth.SessionCookieName()] = &http.Cookie{Name: a.auth.SessionCookieName(), Value: old}
		gone.do("GET", "/api/spaces", nil).want(t, 401, "")
		// The same account needs no page: it just goes on, and nothing is made.
		same := a.signedInOn(t, acmeHost, "dual")
		cookie := same.session(t)
		if r := pageOf(t, same, handoff(t, app, acmeHost)); r.code != 303 || r.resp.Header.Get("Location") != "/" || len(r.resp.Cookies()) != 0 || same.session(t) != cookie {
			t.Fatalf("the same account: %d %v", r.code, r.resp.Header)
		}
	})
}

func TestPasskeysStayOnTheAppsHostAndAnOrganisationsMemberComesBackByHandoff(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := providersOpts()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		v := newVKey(f.duoID)
		duo.register(t, v, "key").want(t, 201, "")
		// No ceremony begins on an organisation's host: the answer says where to go.
		onB := a.on(acmeHost)
		for _, p := range []string{"/api/auth/passkey/begin", "/api/auth/passkey/finish", "/api/session/verify/passkey/begin", "/api/session/verify/passkey/finish",
			"/api/session/reverify/passkey/begin", "/api/session/reverify/passkey/finish", "/api/account/passkeys/begin", "/api/account/passkeys/finish"} {
			r := onB.do("POST", p, map[string]any{}, "Origin", "https://"+acmeHost).want(t, 409, "passkey_app_host")
			if r.body["app"] != "https://notes.example.test" {
				t.Errorf("%s: %s", p, r.raw)
			}
		}
		// The sign-in page of the app's host stays the app's: not sent away, and still offers the passkey.
		pr := a.newClient("").do("GET", "/api/auth/providers?tenant=acme", nil).want(t, 200, "")
		if _, ok := pr.body["host"]; ok {
			t.Errorf("the app's page names the organisation's host: %v", pr.body["host"])
		}
		// Sign in with the passkey on the app's host, come to B's host: scoped, with the passkey proof.
		pk := a.newClient("")
		pk.signInWithPasskey(t, v, "duo", "").want(t, 200, "")
		in(pk, f.tenB).want(t, 200, "")
		onB = a.on(acmeHost)
		redeem(onB, handoff(t, pk, acmeHost)).want(t, http.StatusSeeOther, "")
		if got := spaceNames(onB.do("GET", "/api/spaces", nil).want(t, 200, "")); !sameNames(got, "Space B") {
			t.Fatalf("B's host with the passkey proof: %v", got)
		}
		if u := sessionOf(t, onB)["user"].(map[string]any); u["scoped"] != f.tenB {
			t.Fatalf("%v", u)
		}
	})
}

func TestATokenLinkBuiltForAnOrganisationsHostOnlyWorksForItsOwnFlows(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		_ = fakeMail
		// An invitation of acme, on acme's host and not on globex's or the app's... the app's is the site's own door.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		tok := inv.body["token"]
		body := map[string]any{"token": tok, "username": "newcomer", "name": "N", "password": pw}
		a.on(globexHost).do("POST", "/api/invites/check", map[string]any{"token": tok}, "Origin", "https://"+globexHost).want(t, 404, "")
		a.on(globexHost).do("POST", "/api/invites/accept", body, "Origin", "https://"+globexHost).want(t, 404, "")
		a.on(acmeHost).do("POST", "/api/invites/check", map[string]any{"token": tok}, "Origin", "https://"+acmeHost).want(t, 200, "")
		got := a.on(acmeHost).do("POST", "/api/invites/accept", body, "Origin", "https://"+acmeHost).want(t, 201, "")
		if u := got.user(); u["scoped"] != f.tenB {
			t.Fatalf("the session it starts is scoped: %v", got.raw)
		}
		// A reset or a verification link is the app's: refused on an organisation's host.
		for _, p := range []string{"/api/password/reset/check", "/api/password/reset", "/api/email/confirm"} {
			a.on(acmeHost).do("POST", p, map[string]any{"token": "x", "password": pw}, "Origin", "https://"+acmeHost).want(t, 404, "")
		}
	})
}

func TestACaptchaSolvedOnAHostTheServerServesCounts(t *testing.T) {
	t.Parallel()
	sv := newSiteverify(t)
	sv.hosts["on-acme"], sv.hosts["on-own"], sv.hosts["on-globex"], sv.hosts["on-unknown"], sv.hosts["on-app"] = acmeHost, "docs.acme.example", globexHost, "unknown.example", "notes.example.test"
	o := hostsOpts()
	o.httpc = anyTLSClient()
	o.mod = func(c *auth.Config) { c.CaptchaEndpoint = sv.srv.URL }
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		verifyHost(t, a, f.admB, "docs.acme.example")
		f.root.putSetting("captcha.provider", "turnstile").want(t, 200, "")
		f.root.do("PUT", "/api/admin/security", map[string]any{"captcha": map[string]any{"siteKey": "1x00", "secret": "s3cret-value"}}).want(t, 200, "")
		f.root.putSetting("captcha.contexts", map[string]any{"login": map[string]any{"on": true, "when": "always"}}).want(t, 200, "")
		login := func(host, tok string) result {
			c := a.on(host)
			return c.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw, "captcha": map[string]any{"token": tok}}, "Origin", "https://"+host)
		}
		login("notes.example.test", "on-app").want(t, 200, "")
		login(acmeHost, "on-acme").want(t, 200, "")
		login("docs.acme.example", "on-own").want(t, 200, "")
		login(globexHost, "on-globex").want(t, 200, "")
		login(acmeHost, "on-unknown").want(t, 400, "captcha_failed")
		login(acmeHost, "rejected").want(t, 400, "captcha_failed")
		// A host that stopped serving is not one a token may be solved on.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenA, map[string]any{"disabled": true}).want(t, 200, "")
		login("notes.example.test", "on-globex").want(t, 400, "captcha_failed")
	})
}

// replayOnTheApp takes the session cookie a sign-in made on an organisation's host and uses it on the app's
// host, as anyone holding the cookie could: it is the organisation's and nothing more, in the stored row and
// in what it may do.
func replayOnTheApp(t *testing.T, a *acc, c *client, tenant string, others ...string) {
	t.Helper()
	name := a.auth.SessionCookieName()
	ck := c.cookies[name]
	if ck == nil {
		t.Fatal("the sign-in made no session")
	}
	// The stored row.
	var cur, raw string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT current_tenant, proofs FROM sessions WHERE id = ?`, sessionID(a, c)).Scan(&cur, &raw); err != nil {
		t.Fatal(err)
	}
	var proofs map[string]store.Proof
	if err := json.Unmarshal([]byte(raw), &proofs); err != nil || proofs[store.DefaultTenantID].Only != tenant || cur != tenant {
		t.Fatalf("the stored session is not for %s only: current %q, proofs %s (%v)", tenant, cur, raw, err)
	}
	app := a.newClient("")
	app.cookies[name] = ck
	u := app.do("GET", "/api/session", nil).want(t, 200, "").user()
	if u == nil || u["scoped"] != tenant || len(u["tenants"].([]any)) > 1 {
		t.Fatalf("on the app's host the session says %v", u)
	}
	refused := func(what string, r result) {
		t.Helper()
		if r.code != 403 && r.code != 404 {
			t.Errorf("%s on the app's host: %d %s", what, r.code, r.raw)
		}
	}
	refused("the account", app.do("GET", "/api/account", nil))
	refused("a token", app.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read"}))
	refused("the passkeys", app.do("GET", "/api/account/passkeys", nil))
	refused("leaving the organisation", app.do("DELETE", "/api/account/tenants/"+tenant, nil))
	for _, o := range others {
		refused("another organisation", app.do("GET", "/api/spaces", nil, tenantHeader, o))
		refused("leaving another organisation", app.do("DELETE", "/api/account/tenants/"+o, nil))
	}
	refused("the personal home", app.do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID))
	refused("the choice of another place", app.do("PUT", "/api/session/tenant", map[string]any{"tenant": store.DefaultTenantID}))
}

func TestEverySignInMadeOnAnOrganisationsHostIsStoredAsThatOrganisationsOnly(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	o := providersOpts()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		// A person of two organisations with a space at home signs in by password on acme's host.
		f.member(t, f.admB, "duo")
		if _, err := store.AddMembership(context.Background(), a.st.Q(), store.NewMembership{Tenant: f.tenC, User: mustUserID(t, a, "duo"), Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(mustUserID(t, a, "duo"))
		home := a.signedInOn(t, "", "duo").do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any)[0].(map[string]any)["id"].(string)

		// 1. the password.
		pw1 := a.signedInOn(t, "beta."+orgBase, "duo")
		replayOnTheApp(t, a, pw1, f.tenC, f.tenB, store.DefaultTenantID)
		app := a.newClient("")
		app.cookies[a.auth.SessionCookieName()] = pw1.cookies[a.auth.SessionCookieName()]
		if r := app.do("GET", "/api/spaces/"+home+"/tree", nil); r.code != 403 && r.code != 404 {
			t.Errorf("the personal space on the app's host: %d %s", r.code, r.raw)
		}

		// 2. an invitation.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		byInvite := a.on(acmeHost)
		byInvite.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "inv-user", "name": "I", "password": pw}, "Origin", "https://"+acmeHost).want(t, 201, "")
		replayOnTheApp(t, a, byInvite, f.tenB, f.tenC)

		// 3. a confirmed registration.
		srv := fakeMail(t)
		openRegistration(t, f.root, srv)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/registration.mode", map[string]any{"value": "open"}).want(t, 200, "")
		onB := a.on(acmeHost)
		reg(onB, map[string]any{"tenant": "acme", "username": "bee", "email": "bee@example.test", "acceptTerms": true}).want(t, 202, "")
		srv.Wait(1)
		tok := lastTo(t, srv, "bee@example.test").Token(t)
		byReg := a.on(acmeHost)
		byReg.do("POST", "/api/register/confirm", map[string]any{"token": tok}, "Origin", "https://"+acmeHost).want(t, 201, "")
		replayOnTheApp(t, a, byReg, f.tenB, f.tenC)

		// 4. the organisation's own single sign-on.
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true})
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, "https://"+acmeHost+"/api/auth/oidc/acme-sso/callback")
		bySSO := a.on(acmeHost)
		if loc := idp.signIn2(t, bySSO, "acme-sso", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		replayOnTheApp(t, a, bySSO, f.tenB, f.tenC)

		// 5. an own host is an organisation's host too.
		key := verifyHost(t, a, f.admB, "docs.acme.example")
		byOwn := a.signedInOn(t, key, "inv-user")
		replayOnTheApp(t, a, byOwn, f.tenB, f.tenC)
	})
}
