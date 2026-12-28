package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	crewjamsaml "github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"

	"petalbook.app/server/internal/store"
)

// sheet is the sheet of a phone's system, in which an app shows a provider: a browser of
// its own, and what the app keeps to itself.
type sheet struct {
	*client
	p               url.Values
	verifier, state string
}

// newSheet asks for the provider in the attempt that c is of.
func newSheet(t *testing.T, a *acc, c *client, provider string, more ...string) *sheet {
	t.Helper()
	s := &sheet{client: a.newClient(""), verifier: strings.Repeat("v", 43), state: "state-of-the-app-1"}
	sum := sha256.Sum256([]byte(s.verifier))
	s.p = url.Values{"response_type": {"code"}, "client_id": {testPublic + "/oauth/clients/ios"}, "redirect_uri": {testPublic + "/app/callback/ios"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {testPublic + "/api/app"},
		"state": {s.state}, "attempt": {c.attempt}, "provider": {provider}}
	for i := 0; i+1 < len(more); i += 2 {
		s.p.Set(more[i], more[i+1])
	}
	return s
}

func (s *sheet) open() result { return s.do("GET", "/oauth/authorize?"+s.p.Encode(), nil) }

// through goes to the provider and back as who, and gives where the sheet ends.
func (s *sheet) through(t *testing.T, idp *fakeIDP, who string) url.Values {
	t.Helper()
	r := s.open()
	loc := r.resp.Header.Get("Location")
	if r.code != 302 || !strings.HasPrefix(loc, idp.srv.URL+"/authorize?") {
		t.Fatalf("%d %s %s", r.code, loc, r.raw)
	}
	return s.back(t, s.answer(t, idp, loc, who))
}

// answer is the address the provider sends the sheet to.
func (s *sheet) answer(t *testing.T, idp *fakeIDP, loc, who string) string {
	t.Helper()
	hc := idp.srv.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Get(loc + "&user=" + who)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return u.RequestURI()
}

func (s *sheet) back(t *testing.T, cb string) url.Values {
	t.Helper()
	loc, r := finish(t, s.client, cb)
	if strings.Contains(strings.Join(r.resp.Header.Values("Set-Cookie"), ";"), "petalbook_session") {
		t.Fatal("a session was made in the sheet")
	}
	return appBack(t, s.state, loc)
}

func appBack(t *testing.T, state, loc string) url.Values {
	t.Helper()
	rest, ok := strings.CutPrefix(loc, testPublic+"/app/callback/ios?")
	q, err := url.ParseQuery(rest)
	if !ok || err != nil || q.Get("iss") != testPublic || q.Get("state") != state {
		t.Fatalf("the sheet ended at %s", loc)
	}
	return q
}

func (s *sheet) give(c *client, q url.Values) result {
	return c.do("POST", "/api/app/signin/code", obj{"code": q.Get("code"), "verifier": s.verifier, "redirect_uri": s.p.Get("redirect_uri")})
}

// asks begins an attempt with the credential of the device.
func (p *app) asks(t *testing.T, a *acc, tenant string) *client {
	t.Helper()
	b := p.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "tenant": tenant}).want(t, 200, "").body
	c := a.newClient("")
	c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
	return c
}

func TestAProviderInAnApp(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")

		c := a.beginApp(t, phoneApp())
		s := newSheet(t, a, c, "acme-sso", "login_hint", "duo@example.test")
		// Somebody is signed in where the sheet is shown, and is in the middle of a sign-in.
		browser := f.signIn(t, "adm-b")
		theirs := idp.beginAt(t, browser, "/api/auth/oidc/acme-sso/start", "/api/auth/oidc/acme-sso/callback", "alice", nil)
		s.cookies = browser.cookies
		before := browser.session(t)
		q := s.through(t, idp, "alice")
		if browser.session(t) != before || signedInAs(t, browser) != "adm-b" {
			t.Fatal("the sheet changed the browser's session")
		}
		if n := a.countRows(t, "SELECT COUNT(*) FROM app_devices"); n != 0 {
			t.Fatal("signed in without the code")
		}
		s.give(c, q).want(t, 204, "")
		s.give(c, q).want(t, 409, "signin_expired") // once
		if r := c.do("GET", "/api/session", nil).want(t, 200, ""); r.body["client"] != "signin" || r.user()["username"] != "duo" {
			t.Fatal(r.raw)
		}
		p := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		p.keep(f.spaceB).want(t, 200, "")
		if signedInAs(t, p.pageOf(t)) != "duo" {
			t.Fatal("the page is somebody else's")
		}
		// The browser's own sign-in goes on.
		if loc, _ := finish(t, browser, theirs.cb); loc != "/" || signedInAs(t, browser) != "duo" {
			t.Fatal(loc)
		}
		// The provider asks nothing more of a finished attempt.
		if q := appBack(t, s.state, s.open().resp.Header.Get("Location")); q.Get("error") != "expired" {
			t.Fatal(q)
		}
	})
}

func TestWhatIsNoRequestOfAnApp(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		c := a.beginApp(t, phoneApp())
		for _, more := range [][]string{
			{"redirect_uri", "https://evil.example/app/callback/ios"}, {"redirect_uri", testPublic + "/app/callback/ios/"}, {"redirect_uri", testPublic + "/app/callback/android"},
			{"client_id", testPublic + "/oauth/clients/desktop"}, {"client_id", testPublic + "/oauth/clients/other"},
			{"client_id", testPublic + "/oauth/clients/android", "redirect_uri", testPublic + "/app/callback/android"},
			{"code_challenge_method", "plain"}, {"code_challenge", "short"}, {"resource", testPublic + "/mcp"}, {"state", ""}, {"response_type", "token"},
			{"attempt", ""}, {"attempt", c.headers[signinHeader]},
		} {
			if r := newSheet(t, a, c, "acme-sso", more...).open(); r.code != 400 || r.resp.Header.Get("Location") != "" || len(r.resp.Cookies()) > 0 {
				t.Errorf("%v: %d %s", more, r.code, r.resp.Header.Get("Location"))
			}
		}
		if q := appBack(t, "state-of-the-app-1", newSheet(t, a, c, "nobody").open().resp.Header.Get("Location")); q.Get("error") != "provider_unavailable" {
			t.Error(q)
		}

		// A code is for the attempt it was made in, with the verifier, for a minute, and once.
		for name, give := range map[string]func(s *sheet, q url.Values) result{
			"another verifier": func(s *sheet, q url.Values) result { s.verifier = strings.Repeat("w", 43); return s.give(c, q) },
			"another attempt":  func(s *sheet, q url.Values) result { return s.give(a.beginApp(t, phoneApp()), q) },
			"no attempt":       func(s *sheet, q url.Values) result { return s.give(a.newClient(""), q) },
			"another code":     func(s *sheet, q url.Values) result { return s.give(c, url.Values{"code": {"x"}}) },
			"too late":         func(s *sheet, q url.Values) result { a.clock.Advance(61 * time.Second); return s.give(c, q) },
			"asked again":      func(s *sheet, q url.Values) result { newSheet(t, a, c, "acme-sso").open(); return s.give(c, q) },
		} {
			s := newSheet(t, a, c, "acme-sso")
			q := s.through(t, idp, "alice")
			if r := give(s, q); r.code != 409 || r.body["error"] != "signin_expired" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
			if name == "another verifier" {
				s.verifier = strings.Repeat("v", 43)
				s.give(c, q).want(t, 409, "signin_expired") // it is used up
			}
		}
		// The first of two sheets answers after the second was opened.
		first := newSheet(t, a, c, "acme-sso")
		cb := first.answer(t, idp, first.open().resp.Header.Get("Location"), "alice")
		newSheet(t, a, c, "acme-sso").open()
		if q := first.back(t, cb); q.Get("error") != "expired" || q.Has("code") {
			t.Error(q)
		}
		// An answer after ten minutes says so to the app, and signs nobody in.
		late := newSheet(t, a, c, "acme-sso")
		cb = late.answer(t, idp, late.open().resp.Header.Get("Location"), "alice")
		a.clock.Advance(11 * time.Minute)
		loc, _ := finish(t, late.client, cb)
		if q := appBack(t, "", loc); q.Get("error") != "expired" {
			t.Error(q)
		}
		// A forged answer, without the sheet's cookie, reaches no attempt.
		c = a.beginApp(t, phoneApp())
		s := newSheet(t, a, c, "acme-sso")
		cb = s.answer(t, idp, s.open().resp.Header.Get("Location"), "alice")
		if loc, _ := finish(t, a.newClient(""), cb); !strings.HasPrefix(loc, "/login?sso_error=") {
			t.Error(loc)
		}
		// What the provider refuses comes back to the app with the sign-in page's code.
		u, _ := url.Parse(cb)
		if q := s.back(t, u.Path+"?error=access_denied&state="+url.QueryEscape(u.Query().Get("state"))); q.Get("error") != "idp_error" {
			t.Error(q)
		}
		// The account is looked at again with the code.
		s = newSheet(t, a, c, "acme-sso")
		q := s.through(t, idp, "alice")
		f.signIn(t, "root").do("PATCH", "/api/users/"+f.duoID, obj{"disabled": true}).want(t, 200, "")
		s.give(c, q).want(t, 204, "") // for their data alone, as with a password
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 403, "account_disabled")
	})
}

// An organization's sign-in proved from an app is proved for the device and its page, by
// the person who is signed in there and by nobody else.
func TestAnAppProvesAnOrganizationsSignIn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.identity(t, f.own, "adm-b", "sub-dana")
		f.ssoOnly(t, f.admB, f.tenB, true)
		p := a.signInApp(t, "duo")
		page := p.pageOf(t)
		p.keep(f.spaceB).want(t, 403, "tenant_sso_required")

		p.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "tenant": "nowhere"}).want(t, 404, "not_found")
		p.ask("POST", "/api/app/signin", obj{"client": "android", "os": "android", "tenant": f.tenB}).want(t, 403, "token_scope")
		a.newClient("").do("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "tenant": f.tenB}).want(t, 401, "unauthenticated")

		c := p.asks(t, a, f.tenB)
		s := newSheet(t, a, c, "acme-sso")
		if r := s.give(c, s.through(t, idp, "dana")); r.code != 409 || r.body["code"] != "different_account" {
			t.Fatalf("another person: %d %s", r.code, r.raw)
		}
		p.keep(f.spaceB).want(t, 403, "tenant_sso_required")
		s = newSheet(t, a, c, "acme-sso")
		r := s.give(c, s.through(t, idp, "alice")).want(t, 204, "")
		if len(r.resp.Cookies()) > 0 {
			t.Fatal("a verification made a session")
		}
		p.keep(f.spaceB).want(t, 200, "")
		page.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
		p.renew(t)
		p.keep(f.spaceB).want(t, 200, "")
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 401, "unauthenticated")

		// Signing in again, without an organization, is for the same person too.
		c = p.asks(t, a, "")
		s = newSheet(t, a, c, "acme-sso")
		if r := s.give(c, s.through(t, idp, "dana")); r.code != 409 || r.body["code"] != "different_account" {
			t.Fatalf("another person: %d %s", r.code, r.raw)
		}
		s = newSheet(t, a, c, "acme-sso")
		s.give(c, s.through(t, idp, "alice")).want(t, 204, "")
		again := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		if again.id != p.id {
			t.Fatal("signing in again made another device")
		}
		c = again.asks(t, a, "")
		c.do("POST", "/api/login", good("adm-b")).want(t, 200, "")
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 403, "forbidden")

		// A device that was signed out on the way proves nothing.
		c = again.asks(t, a, f.tenB)
		s = newSheet(t, a, c, "acme-sso")
		q := s.through(t, idp, "alice")
		if _, err := store.EndAppDevices(context.Background(), a.st.Q(), f.duoID, nil, "self", store.AppSignedOut, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if r := s.give(c, q); r.code != 409 || r.body["code"] != "expired" {
			t.Fatalf("a device that is signed out: %d %s", r.code, r.raw)
		}
	})
}

// SAML's answer is posted from the identity provider's site; it goes back to the app all the
// same, and a logout there ends the device and its page.
func TestSAMLInAnApp(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	idp.setSLO(t, "redirect")
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		samlFixture(t, a, idp, nil)
		idp.setSession(func(s *crewjamsaml.Session) {
			s.NameID, s.Index = "ann", "idx-1"
			s.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", "ann@example.test"), samlAttr("displayName", "Ann"), samlAttr("uid", "ann")}
		})
		c := a.beginApp(t, phoneApp())
		s := newSheet(t, a, c, samlSlug)
		r := s.open()
		var ck *http.Cookie
		for _, x := range r.resp.Cookies() {
			if x.Name == "__Secure-petalbook_samlapp_"+samlSlug {
				ck = x
			}
		}
		if r.code != 302 || ck == nil {
			t.Fatalf("%d %v", r.code, r.resp.Cookies())
		}
		rec := httptest.NewRecorder()
		idp.idp.ServeSSO(rec, httptest.NewRequest("GET", r.resp.Header.Get("Location"), nil))
		response, relay := formFields(t, rec.Body.String())
		if loc := a.newClient("").postACS(samlSlug, response, relay, nil).resp.Header.Get("Location"); !strings.HasPrefix(loc, "/login") {
			t.Fatalf("an answer without the sheet's cookie: %s", loc)
		}
		q := appBack(t, s.state, s.postACS(samlSlug, response, relay, ck).resp.Header.Get("Location"))
		if sessionCount(t, a, "ann") != 0 {
			t.Fatal("a session was made in the sheet")
		}
		s.give(c, q).want(t, 204, "")
		p := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		page := p.pageOf(t)
		req := idp.logout("ann", "idx-1")
		if r := a.newClient("").postSLO("SAMLRequest", idp.sign(t, req.element(), dsig.RSASHA256SignatureMethod), ""); r.code >= 400 {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		signedOut(t, page, "signed_out_elsewhere")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
	})
}

// The logout of an identity provider takes back what a device proved there after its
// sign-in, from the sheet or in its page: the person stays signed in.
func TestASAMLLogoutTakesTheProofOfADevice(t *testing.T) {
	t.Parallel()
	oidc := proofIDP(t)
	idp := newFakeSAML(t, false)
	idp.setSLO(t, "redirect")
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, oidc)
		const slug = "acme-campus"
		id := f.admB.do("POST", providersPath(f.tenB), idp.body(slug, map[string]any{"enabled": true})).want(t, 201, "").body["id"].(string)
		idp.learn(t, f.admB, slug)
		a.clock.Advance(time.Since(a.clock.Now())) // the assertions are stamped with the real time
		f.admB = f.signIn(t, "adm-b")
		f.identity(t, id, "duo", "duo-there")
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		idp.reset()
		idp.setSession(func(s *crewjamsaml.Session) {
			s.NameID, s.Index = "duo-there", "idx-1"
			s.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", "duo@acme.example"), samlAttr("displayName", "Duo"), samlAttr("uid", "duo")}
		})
		logout := func(index string) {
			t.Helper()
			req := idp.logout("duo-there", index)
			req.dest = testPublic + "/api/auth/saml/" + slug + "/slo"
			q := redirectBinding(t, "SAMLRequest", xmlBytes(t, req.element()), "", idp.key(), dsig.RSASHA256SignatureMethod, nil)
			if r := a.newClient("").do("GET", "/api/auth/saml/"+slug+"/slo?"+q, nil, "Sec-Fetch-Site", "cross-site"); r.code != 302 && r.code != 303 {
				t.Fatalf("%d %s", r.code, r.raw)
			}
		}
		inSheet := func(p *app, _ *client) {
			c := p.asks(t, a, f.tenB)
			s := newSheet(t, a, c, slug)
			r := s.open()
			var ck *http.Cookie
			for _, x := range r.resp.Cookies() {
				if x.Name == "__Secure-petalbook_samlapp_"+slug {
					ck = x
				}
			}
			rec := httptest.NewRecorder()
			idp.idp.ServeSSO(rec, httptest.NewRequest("GET", r.resp.Header.Get("Location"), nil))
			response, relay := formFields(t, rec.Body.String())
			s.give(c, appBack(t, s.state, s.postACS(slug, response, relay, ck).resp.Header.Get("Location"))).want(t, 204, "")
		}
		inPage := func(_ *app, page *client) {
			at := idp.begin(t, page, slug, obj{"intent": "verify", "tenant": f.tenB, "return": "/"})
			if loc := page.postACS(slug, at.response, at.relay, at.cookie).resp.Header.Get("Location"); loc != "/" {
				t.Fatal(loc)
			}
		}
		other := a.signInApp(t, "duo")
		for name, prove := range map[string]func(*app, *client){"in the sheet": inSheet, "in the page": inPage} {
			p := a.signInApp(t, "duo")
			page := p.pageOf(t)
			prove(p, page)
			p.keep(f.spaceB).want(t, 200, "")
			page.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 200, "")
			logout("idx-other")
			p.keep(f.spaceB).want(t, 200, "")

			logout("idx-1")
			if r := p.keep(f.spaceB); r.code != 403 || r.body["error"] != "tenant_sso_required" {
				t.Errorf("%s: the device has the proof still: %d %s", name, r.code, r.raw)
			}
			if r := page.do("GET", "/api/account", nil); r.code != 401 {
				t.Errorf("%s: the session with the proof goes on: %d %s", name, r.code, r.raw)
			}
			p.pageOf(t).do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
			p.keep(f.spaceC).want(t, 200, "")
			p.renew(t)

			// What was proved elsewhere since is not that provider's to take back.
			prove(p, p.pageOf(t))
			c := p.asks(t, a, f.tenB)
			s := newSheet(t, a, c, "acme-sso")
			s.give(c, s.through(t, oidc, "alice")).want(t, 204, "")
			logout("idx-1")
			p.keep(f.spaceB).want(t, 200, "")
		}
		other.renew(t)
	})
}

// A provider is linked to the account from the page of an app, which is not enough alone:
// the app begins the attempt, for the session that asked.
func TestAnAppLinksAProvider(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "adm-b", "sub-dana")
		p := a.signInApp(t, "duo")
		page := p.pageOf(t)
		start := func() string {
			r := page.do("POST", "/api/account/links/"+f.own+"/start", obj{"purpose": "signin"}).want(t, 200, "")
			if r.body["url"] != nil || r.body["provider"] != "acme-sso" || len(r.resp.Cookies()) > 0 {
				t.Fatal(r.raw)
			}
			return r.body["link"].(string)
		}
		begin := func(q *app, link string) result {
			r := q.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "link": link})
			return result{code: r.code, body: r.body, raw: string(r.raw)}
		}
		used := start()
		link := start()
		begin(p, used).want(t, 409, "signin_expired")
		begin(a.signInApp(t, "adm-b"), link).want(t, 409, "signin_expired")
		b := begin(p, link).want(t, 200, "").body
		begin(p, link).want(t, 409, "signin_expired")
		c := a.newClient("")
		c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
		if q := appBack(t, "state-of-the-app-1", newSheet(t, a, c, "beta-sso").open().resp.Header.Get("Location")); q.Get("error") != "provider_unavailable" {
			t.Fatal(q)
		}
		s := newSheet(t, a, c, "acme-sso")
		if r := s.give(c, s.through(t, idp, "dana")); r.code != 409 || r.body["code"] != "identity_in_use" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		s = newSheet(t, a, c, "acme-sso")
		s.give(c, s.through(t, idp, "alice")).want(t, 204, "")
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE user_id = '"+f.duoID+"'"); n != 1 {
			t.Fatalf("%d links", n)
		}
		// It asks for a session as fresh as anywhere.
		a.clock.Advance(time.Hour)
		page.do("POST", "/api/account/links/"+f.own+"/start", obj{"purpose": "signin"}).want(t, 403, "reverify_required")
	})
}
