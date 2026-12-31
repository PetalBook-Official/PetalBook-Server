package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	crewjamsaml "github.com/crewjam/saml"
)

const (
	desktopBack = "http://127.0.0.1:49152/callback"
	askCookie   = "__Host-petalbook_app_ask"
)

func desktopApp() obj {
	return obj{"client": "desktop", "os": "linux", "deviceName": `Study <b>"PC"</b>`}
}

var tabStates atomic.Int64

// newTab is the sheet of a desktop: a tab of the person's own browser. As the app does, each
// has a state and a verifier of its own.
func newTab(t *testing.T, a *acc, c *client, provider string, more ...string) *sheet {
	t.Helper()
	state := fmt.Sprintf("state-of-the-desktop-%d", tabStates.Add(1))
	verifier := strings.Repeat("v", 43-len(state)) + state
	sum := sha256.Sum256([]byte(verifier))
	s := newSheet(t, a, c, provider, append([]string{"client_id", testPublic + "/oauth/clients/desktop", "redirect_uri", desktopBack, "state", state,
		"code_challenge", base64.RawURLEncoding.EncodeToString(sum[:])}, more...)...)
	s.state, s.verifier = s.p.Get("state"), verifier
	return s
}

var hiddenRe = regexp.MustCompile(`<input type="hidden" name="(\w+)" value="([^"]*)">`)

// question opens the address and gives the form of the page that asks the person.
func (s *sheet) question(t *testing.T) url.Values {
	t.Helper()
	r := s.open()
	h := r.resp.Header
	if r.code != 200 || h.Get("Location") != "" || !strings.Contains(r.raw, `<form method="post" action="/oauth/authorize">`) || strings.Contains(r.raw, "<script") {
		t.Fatalf("%d %s %s", r.code, h.Get("Location"), r.raw)
	}
	if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "form-action 'self'") || h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" {
		t.Fatal(h)
	}
	if ck := r.resp.Cookies(); len(ck) != 1 || ck[0].Name != askCookie || !ck[0].HttpOnly || !ck[0].Secure || ck[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookies before the answer: %v", ck)
	}
	form := url.Values{"answer": {"continue"}}
	for _, m := range hiddenRe.FindAllStringSubmatch(r.raw, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	return form
}

func (c *client) answers(form url.Values, extra ...string) result {
	return c.do("POST", "/oauth/authorize", form.Encode(), append([]string{"Content-Type", "application/x-www-form-urlencoded", "Origin", testPublic, "Sec-Fetch-Site", "same-origin"}, extra...)...)
}

var onwardRe = regexp.MustCompile(`<meta http-equiv="refresh" content="0;url=([^"]*)">`)

// onward is where the page after the question goes.
func onward(t *testing.T, r result) string {
	t.Helper()
	m := onwardRe.FindStringSubmatch(r.raw)
	if r.code != 200 || m == nil || r.resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	return html.UnescapeString(m[1])
}

// allowed says yes, and gives the address of the provider.
func (s *sheet) allowed(t *testing.T) string {
	t.Helper()
	return onward(t, s.answers(s.question(t)))
}

func deskBack(t *testing.T, state, loc string) url.Values {
	t.Helper()
	rest, ok := strings.CutPrefix(loc, desktopBack+"?")
	q, err := url.ParseQuery(rest)
	if !ok || err != nil || q.Get("iss") != testPublic || q.Get("state") != state {
		t.Fatalf("the tab ended at %q", loc)
	}
	return q
}

// isOver wants the page that says that the sign-in has ended, and that goes nowhere.
func isOver(t *testing.T, name string, r result) {
	t.Helper()
	if r.code != 400 || r.resp.Header.Get("Location") != "" || !strings.Contains(r.raw, "This sign-in has ended") || strings.Contains(r.raw, "127.0.0.1") || strings.Contains(r.raw, "http-equiv") {
		t.Errorf("%s: %d %s %s", name, r.code, r.resp.Header.Get("Location"), r.raw)
	}
}

func TestAProviderInTheAppForDesktops(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		a.newClient("").do("GET", "/oauth/clients/desktop", nil).want(t, 200, "")

		c := a.beginApp(t, desktopApp())
		s := newTab(t, a, c, "acme-sso")
		browser := f.signIn(t, "adm-b")
		s.cookies = browser.cookies

		// The provider has a session and asks nothing: the server's page does, and says who asks.
		r := s.open()
		for _, want := range []string{"Study &lt;b&gt;&#34;PC&#34;&lt;/b&gt;", "Linux", "PetalBook for desktop", ">Continue<", ">Cancel<"} {
			if !strings.Contains(r.raw, want) {
				t.Errorf("the page does not say %s: %s", want, r.raw)
			}
		}
		if strings.Contains(r.raw, idp.srv.URL) {
			t.Error("the page gives the provider's address before the answer")
		}
		if r := s.do("GET", "/oauth/authorize?"+s.p.Encode(), nil, "Accept-Language", "zh-CN"); !strings.Contains(r.raw, "在 PetalBook 桌面版中继续？") || !strings.Contains(r.raw, `lang="zh-CN"`) {
			t.Error(r.raw)
		}

		// Each time in the person's own browser, which is signed in to the server too.
		try := func() url.Values {
			s = newTab(t, a, c, "acme-sso")
			s.cookies = browser.cookies
			to := s.allowed(t)
			if !strings.HasPrefix(to, idp.srv.URL+"/authorize?") {
				t.Fatal(to)
			}
			loc, _ := finish(t, s.client, s.answer(t, idp, to, "alice"))
			return deskBack(t, s.state, loc)
		}
		give := func(q url.Values, more obj) result {
			in := obj{"code": q.Get("code"), "verifier": s.verifier}
			for k, v := range more {
				in[k] = v
			}
			return c.do("POST", "/api/app/signin/code", in)
		}
		// The code is for the address it was sent to, which the app has to name.
		for _, other := range []obj{{}, {"redirect_uri": ""}, {"redirect_uri": "http://127.0.0.1:49153/callback"}, {"redirect_uri": "http://[::1]:49152/callback"}} {
			q := try()
			give(q, other).want(t, 409, "signin_expired")
			give(q, obj{"redirect_uri": desktopBack}).want(t, 409, "signin_expired") // one try
		}
		give(try(), obj{"redirect_uri": desktopBack}).want(t, 204, "")
		if signedInAs(t, browser) != "adm-b" {
			t.Error("the browser's own session changed")
		}
		r = c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		if n := a.countRows(t, "SELECT COUNT(*) FROM app_devices WHERE platform = 'desktop'"); n != 1 {
			t.Fatalf("%d devices", n)
		}
		isOver(t, "a finished attempt", s.open())
	})
}

// own begins a sign-in of the browser's own at the provider and gives the name of its cookie.
func (s *sheet) own(t *testing.T, slug string) string {
	t.Helper()
	kind := map[string]string{"gh": "github", "disco": "oauth2", samlSlug: "saml", "acme-campus": "saml"}[slug]
	if kind == "" {
		kind = "oidc"
	}
	was := s.ip
	// An address of its own each time, and never the one that a client has when none is given:
	// time is set back here, and a limit counts that against an address it saw before.
	n := tabStates.Add(1)
	s.ip = fmt.Sprintf("198.18.%d.%d", n/250%256, n%250+1)
	s.do("POST", "/api/auth/"+kind+"/"+slug+"/start", obj{}).want(t, 200, "")
	s.ip = was
	if kind == "saml" {
		return "__Secure-petalbook_saml_" + slug
	}
	return "__Host-petalbook_oidc"
}

func oauthProviders() accOpts {
	o := providersOpts()
	o.oauth = true
	return o
}

func TestWhatIsNoRequestOfTheAppForDesktops(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		c, phone := a.beginApp(t, desktopApp()), a.beginApp(t, phoneApp())
		refused := func(name string, r result) {
			t.Helper()
			if r.code != 400 || r.resp.Header.Get("Location") != "" || len(r.resp.Cookies()) > 0 || strings.Contains(r.raw, "<form") {
				t.Errorf("%s: %d %s", name, r.code, r.resp.Header.Get("Location"))
			}
		}
		for _, more := range [][]string{
			{"redirect_uri", "http://localhost:49152/callback"}, {"redirect_uri", "http://127.0.0.1/callback"}, {"redirect_uri", "http://127.0.0.1:49152/other"},
			{"redirect_uri", "http://evil.example:49152/callback"}, {"redirect_uri", "http://me@127.0.0.1:49152/callback"}, {"redirect_uri", desktopBack + "?x=1"}, {"redirect_uri", desktopBack + "#x"},
			{"redirect_uri", testPublic + "/app/callback/ios"}, {"redirect_uri", testPublic + "/app/callback/desktop"}, {"redirect_uri", ""},
			{"code_challenge_method", "plain"}, {"code_challenge", ""}, {"state", ""}, {"state", "short"}, {"resource", testPublic + "/mcp"},
			{"attempt", ""}, {"attempt", "unknown"}, {"attempt", phone.attempt},
		} {
			refused(strings.Join(more, " "), newTab(t, a, c, "acme-sso", more...).open())
		}
		s := newTab(t, a, c, "acme-sso")
		s.p.Add("redirect_uri", "http://127.0.0.1:1/callback")
		refused("two addresses", s.open())
		for _, p := range []string{"ios", "android"} {
			refused("the loopback for "+p, newTab(t, a, phone, "acme-sso", "client_id", testPublic+"/oauth/clients/"+p).open())
		}
		refused("a phone's client with the attempt of a desktop", newSheet(t, a, c, "acme-sso").open())

		// The site keeps the app out: from the beginning, on the way, and while the page asks.
		root := f.signIn(t, "root")
		for key, v := range map[string][2]any{"apps.access": {"refuse", "allow"}, "apps.platforms": {[]string{"ios", "android"}, []string{"*"}}} {
			asked := newTab(t, a, c, "acme-sso")
			form := asked.question(t)
			root.putSetting(key, v[0]).want(t, 200, "")
			a.newClient("").do("POST", "/api/app/signin", desktopApp()).want(t, 403, "app_refused")
			if q := deskBack(t, asked.state, onward(t, asked.answers(form))); q.Get("error") != "app_refused" || q.Has("code") {
				t.Errorf("%s, asked: %v", key, q)
			}
			asked = newTab(t, a, c, "acme-sso")
			if q := deskBack(t, asked.state, asked.open().resp.Header.Get("Location")); q.Get("error") != "app_refused" {
				t.Errorf("%s: %v", key, q)
			}
			root.putSetting(key, v[1]).want(t, 200, "")
		}
	})
}

// Only the person, on the page, in the browser it was shown in, says yes, and once.
func TestTheQuestionBeforeAProviderCannotBeAnsweredForThePerson(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		c := a.beginApp(t, desktopApp())
		s := newTab(t, a, c, "acme-sso")
		form := s.question(t)
		with := func(k, v string) url.Values {
			out := url.Values{}
			for n, x := range form {
				out[n] = x
			}
			out.Set(k, v)
			return out
		}
		for name, h := range map[string][]string{
			"a post of another site":  {"Origin", "https://evil.example", "Sec-Fetch-Site", "cross-site"},
			"a post of a file":        {"Origin", "null", "Sec-Fetch-Site", "cross-site"},
			"a post of a local page":  {"Origin", "http://127.0.0.1:49152", "Sec-Fetch-Site", ""},
			"a post of a sibling":     {"Origin", "https://www.example.test", "Sec-Fetch-Site", "same-site"},
			"a post that is no form":  {"Content-Type", "application/json"},
			"a post that is no form2": {"Content-Type", "text/plain"},
		} {
			if r := s.answers(form, h...); r.code != 403 && r.code != 415 || len(r.resp.Cookies()) > 0 {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}
		// What a program reads of the page is of no use in the person's browser.
		isOver(t, "another browser", a.newClient("").answers(form))
		other := newTab(t, a, a.beginApp(t, desktopApp()), "acme-sso")
		other.question(t)
		isOver(t, "the cookie of another question", other.answers(form))
		isOver(t, "another token", s.answers(with("ask", "x")))
		isOver(t, "no token", s.answers(with("ask", "")))
		isOver(t, "another attempt", s.answers(with("attempt", other.p.Get("attempt"))))
		isOver(t, "no attempt", s.answers(with("attempt", "")))
		// Nor does the address skip the question.
		isOver(t, "the token in the address", s.do("POST", "/oauth/authorize?"+form.Encode(), "", "Content-Type", "application/x-www-form-urlencoded"))
		s.p.Set("answer", "continue")
		s.p.Set("ask", form.Get("ask"))
		form = s.question(t)

		r := s.answers(form)
		if to := onward(t, r); !strings.HasPrefix(to, idp.srv.URL) {
			t.Fatal(to)
		}
		isOver(t, "the same answer again", s.answers(form))

		// Asked anew, the question before is void; and it does not wait for ever.
		form = s.question(t)
		s.question(t)
		isOver(t, "an older question", s.answers(form))
		form = s.question(t)
		a.clock.Advance(11 * time.Minute)
		isOver(t, "too late", s.answers(form))

		// No: the app hears it, the provider is not asked, and the page is used up.
		form = s.question(t)
		form.Set("answer", "cancel")
		r = s.answers(form)
		if q := deskBack(t, s.state, onward(t, r)); q.Get("error") != "access_denied" || q.Has("code") {
			t.Error(q)
		}
		for _, ck := range r.resp.Cookies() {
			if ck.Value != "" {
				t.Errorf("a cookie after No: %s", ck.Name)
			}
		}
		form.Set("answer", "continue")
		isOver(t, "yes after no", s.answers(form))
		isOver(t, "the address after no", s.open())
		// Anything but a yes is a no.
		s = newTab(t, a, c, "acme-sso")
		form = s.question(t)
		form.Del("answer")
		if q := deskBack(t, s.state, onward(t, s.answers(form))); q.Get("error") != "access_denied" {
			t.Error(q)
		}
	})
}

// A provider that is known to ask is told to, and only then is the server's page left out.
func TestWhichProvidersAskThePerson(t *testing.T) {
	t.Parallel()
	_, keyPEM := appleP8(t)
	o := oauthProviders()
	o.httpc = noNetwork()
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", obj{"template": "apple", "clientId": idpClient, "apple": obj{"teamId": "TEAM123456", "keyId": "KEY1234567", "privateKey": keyPEM}}).want(t, 201, "")
		for _, id := range []string{"gitlab-com", "github", "microsoft", "google"} {
			admin.do("POST", "/api/admin/providers", obj{"template": id, "clientId": "c", "clientSecret": "s"}).want(t, 201, "")
		}
		admin.do("POST", "/api/admin/providers", obj{"kind": "github", "slug": "ours", "name": "Ours", "clientId": "c", "clientSecret": "s", "github": obj{"baseUrl": "https://git.example.test"}}).want(t, 201, "")
		admin.do("POST", "/api/admin/providers", obj{"template": "google", "slug": "moved", "clientId": "c", "clientSecret": "s"}).want(t, 201, "")
		pointAt(t, a, "moved", "https://accounts.google.com", "https://accounts.google.com.evil.example")

		c := a.beginApp(t, desktopApp())
		for slug, host := range map[string]string{"google": "accounts.google.com", "microsoft": "login.microsoftonline.com", "github": "github.com", "apple": "appleid.apple.com"} {
			r := newTab(t, a, c, slug, "login_hint", "ann@example.test").open()
			u, err := url.Parse(r.resp.Header.Get("Location"))
			if r.code != 302 || err != nil || u.Host != host {
				t.Errorf("%s: %d %v %s", slug, r.code, u, r.raw)
				continue
			}
			if q := u.Query(); slug != "apple" && (len(q["prompt"]) != 1 || q.Get("prompt") != "select_account" || q.Has("login_hint")) || slug == "apple" && q.Has("prompt") {
				t.Errorf("%s: %v", slug, q)
			}
		}
		for _, slug := range []string{"gitlab-com", "ours", "moved"} {
			newTab(t, a, c, slug).question(t)
		}
	})
	// A phone's sheet says itself which app it is for: there it is as it was.
	po := phoneOpts(t)
	po.httpc = noNetwork()
	eachAccounts(t, po, func(t *testing.T, a *acc) {
		a.setup("kazuha", pw).do("POST", "/api/admin/providers", obj{"template": "google", "clientId": "c", "clientSecret": "s"}).want(t, 201, "")
		r := newSheet(t, a, a.beginApp(t, phoneApp()), "google", "login_hint", "ann@example.test").open()
		if u, _ := url.Parse(r.resp.Header.Get("Location")); r.code != 302 || u.Query().Has("prompt") || u.Query().Get("login_hint") != "ann@example.test" {
			t.Errorf("a phone: %d %v", r.code, u)
		}
	})
}

// An answer whose attempt is over ends on a page of the server, whatever the way: the port
// it was for may be another program's by now.
func TestALostAnswerForADesktopGoesNowhere(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	campus, own := newFakeSAML(t, false), newFakeSAML(t, false)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		root := f.signIn(t, "root")
		o2, gh := newFakeOAuth2(t), newFakeGitHub(t)
		o2.users["neo"] = discordUser(1, "Neo", "neo@example.test", true)
		gh.users["neo"] = ghFake{ID: 1, Login: "neo", Email: "neo@example.test", Verified: true}
		root.do("POST", "/api/admin/providers", o2.body("disco", nil)).want(t, 201, "")
		root.do("POST", "/api/admin/providers", gh.body("gh", nil)).want(t, 201, "")
		root.do("POST", "/api/admin/providers", idp.providerBody("corp", obj{"enabled": true})).want(t, 201, "")
		root.do("POST", "/api/admin/providers", campus.body(samlSlug, nil)).want(t, 201, "")
		campus.learn(t, root, samlSlug)
		f.admB.do("POST", providersPath(f.tenB), own.body("acme-campus", obj{"enabled": true})).want(t, 201, "")
		own.learn(t, f.admB, "acme-campus")

		// Each gives what the provider's answer is, for the tab to bring.
		visit := func(who string) func(*sheet, string) func() result {
			return func(s *sheet, to string) func() result {
				hc := anyTLSClient()
				hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
				resp, err := hc.Get(to + "&user=" + who)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				u, err := url.Parse(resp.Header.Get("Location"))
				if err != nil || u.Query().Get("code") == "" {
					t.Fatalf("%v %v", u, err)
				}
				return func() result { return s.do("GET", u.RequestURI(), nil, "Sec-Fetch-Site", "cross-site") }
			}
		}
		post := func(campus *fakeSAML, slug string) func(*sheet, string) func() result {
			return func(s *sheet, to string) func() result {
				campus.reset()
				campus.setSession(func(x *crewjamsaml.Session) {
					x.NameID, x.Index = "ann", "idx-1"
					x.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", "ann@example.test"), samlAttr("displayName", "Ann"), samlAttr("uid", "ann")}
				})
				rec := httptest.NewRecorder()
				campus.idp.ServeSSO(rec, httptest.NewRequest("GET", to, nil))
				response, relay := formFields(t, rec.Body.String())
				return func() result { return s.postACS(slug, response, relay, s.cookies["__Secure-petalbook_samlapp_"+slug]) }
			}
		}
		tabs := 0
		for slug, at := range map[string]func(*sheet, string) func() result{
			"corp": visit("alice"), "acme-sso": visit("alice"), "disco": visit("neo"), "gh": visit("neo"), samlSlug: post(campus, samlSlug), "acme-campus": post(own, "acme-campus"),
		} {
			begin := func() (*client, *sheet, func() result) {
				a.clock.Advance(time.Since(a.clock.Now())) // SAML's requests are read with the real time
				tabs++
				ip := fmt.Sprintf("203.0.113.%d", tabs) // each address may start a few
				c := a.beginAppAt(t, ip, desktopApp())
				s := newTab(t, a, c, slug)
				s.ip = ip
				return c, s, at(s, s.allowed(t))
			}
			_, s, bring := begin()
			if q := deskBack(t, s.state, bring().resp.Header.Get("Location")); q.Get("code") == "" {
				t.Errorf("%s: %v", slug, q)
			}

			_, _, bring = begin()
			a.clock.Advance(11 * time.Minute)
			isOver(t, slug+", too late", bring())

			// So too when a sign-in of the browser's own waits there, which is not touched, and
			// when the cookies of the attempt are gone, as they last no longer than it.
			for _, with := range []bool{true, false} {
				_, s, bring := begin()
				web := s.own(t, slug)
				a.clock.Advance(11 * time.Minute)
				if with {
					web = s.own(t, slug) // begun later than the app's
				} else {
					clear(s.cookies)
				}
				isOver(t, fmt.Sprintf("%s, too late, beside the web's: %v", slug, with), bring())
				if with && (s.cookies[web] == nil || s.cookies[web].Value == "") {
					t.Errorf("%s: the browser's own sign-in is lost", slug)
				}
			}

			// The app asked again since, in the same browser: the older tab is foreign to it.
			c, s, bring := begin()
			again := newTab(t, a, c, slug)
			again.cookies = s.cookies
			again.allowed(t)
			isOver(t, slug+", the older of two", bring())

			// In another browser of the person, the attempt is known and the tab is not.
			c, _, bring = begin()
			newTab(t, a, c, slug).allowed(t)
			isOver(t, slug+", asked again elsewhere", bring())
		}
		// The cookie does not say where to go.
		c := a.newClient("")
		c.cookies["__Host-petalbook_oidc_app"] = &http.Cookie{Name: "__Host-petalbook_oidc_app", Value: "evil.x"}
		isOver(t, "a made-up cookie", c.do("GET", "/api/auth/oidc/corp/callback?code=x&state=y", nil))
	})
}

// The single sign-on of an organization with an address of its own is asked, and asks, there.
func TestTheQuestionOnTheAddressOfAnOrganization(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := oauthProviders()
	o.hostBase = orgBase
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		newProofFx(t, a, idp)
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, "https://"+acmeHost+"/api/auth/oidc/acme-sso/callback")
		c := a.beginApp(t, desktopApp())
		s := newTab(t, a, c, "acme-sso")
		if r := s.open(); r.code != 302 || r.resp.Header.Get("Location") != "https://"+acmeHost+"/oauth/authorize?"+s.p.Encode() || len(r.resp.Cookies()) > 0 {
			t.Fatalf("%d %s", r.code, r.resp.Header.Get("Location"))
		}
		s.host = acmeHost
		form := s.question(t)
		if r := s.answers(form, "Origin", "https://"+globexHost, "Sec-Fetch-Site", "same-site"); r.code != 403 {
			t.Fatalf("another organization's page answered: %d", r.code)
		}
		to := onward(t, s.answers(form, "Origin", "https://"+acmeHost))
		loc, _ := finish(t, s.client, s.answer(t, idp, to, "alice"))
		if q := deskBack(t, s.state, loc); q.Get("code") == "" {
			t.Fatal(q)
		}
	})
}

// What a device that is signed in asks a provider for is asked of the person too, and keeps
// what it required before.
func TestADesktopLinksAndProves(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		c := a.beginApp(t, desktopApp())
		c.do("POST", "/api/login", good("duo")).want(t, 200, "")
		p := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		asks := func(more obj) *client {
			in := desktopApp()
			for k, v := range more {
				in[k] = v
			}
			b := p.ask("POST", "/api/app/signin", in).want(t, 200, "").body
			c := a.newClient("")
			c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
			return c
		}
		run := func(c *client, slug, who string) result {
			s := newTab(t, a, c, slug)
			loc, _ := finish(t, s.client, s.answer(t, idp, s.allowed(t), who))
			return s.give(c, deskBack(t, s.state, loc))
		}
		for _, more := range []obj{{}, {"tenant": f.tenB}} {
			if r := run(asks(more), "acme-sso", "dana"); r.code != 409 || r.body["code"] != "different_account" {
				t.Errorf("%v, another person: %d %s", more, r.code, r.raw)
			}
			run(asks(more), "acme-sso", "alice").want(t, 204, "")
		}
		link := p.pageOf(t).do("POST", "/api/account/links/"+f.cOwn+"/start", obj{"purpose": "signin"}).want(t, 200, "").body["link"].(string)
		run(asks(obj{"link": link}), "beta-sso", "alice").want(t, 204, "")
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE user_id = '"+f.duoID+"'"); n != 2 {
			t.Fatalf("%d links", n)
		}
	})
}

// Whoever else opens the address of an attempt, as another user of the computer who saw it
// could, ends it: neither goes on. The browser that has it may open it again.
func TestASecondBrowserEndsTheAttemptOfADesktop(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.identity(t, f.own, "adm-b", "sub-dana")
		other := func(s *sheet) *sheet {
			return &sheet{client: a.newClient(""), p: s.p, verifier: s.verifier, state: s.state}
		}

		c := a.beginApp(t, desktopApp())
		s := newTab(t, a, c, "acme-sso")
		form := s.question(t)
		isOver(t, "another browser at the question", other(s).open())
		isOver(t, "the person's answer", s.answers(form))
		isOver(t, "the person again", s.open())
		isOver(t, "the other again", other(s).open())

		s = newTab(t, a, c, "acme-sso")
		to := s.allowed(t)
		s.question(t) // back, and on once more
		to = onward(t, s.answers(s.question(t)))
		cb := s.answer(t, idp, to, "alice")
		isOver(t, "another browser at the provider", other(s).open())
		isOver(t, "the provider's answer", s.do("GET", cb, nil))

		// An answer that is there but not fetched is void too.
		s = newTab(t, a, c, "acme-sso")
		loc, _ := finish(t, s.client, s.answer(t, idp, s.allowed(t), "alice"))
		q := deskBack(t, s.state, loc)
		isOver(t, "another browser at the end", other(s).open())
		s.give(c, q).want(t, 409, "signin_expired")

		// A new address is a new try, and once its answer is taken the address is of no use.
		s = newTab(t, a, c, "acme-sso")
		loc, _ = finish(t, s.client, s.answer(t, idp, s.allowed(t), "alice"))
		s.give(c, deskBack(t, s.state, loc)).want(t, 204, "")
		isOver(t, "the address after the end", s.open())

		// The same for a link, which would have been the other's way into the account.
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		c = a.beginApp(t, desktopApp())
		c.do("POST", "/api/login", good("duo")).want(t, 200, "")
		p := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		in := desktopApp()
		in["link"] = p.pageOf(t).do("POST", "/api/account/links/"+f.cOwn+"/start", obj{"purpose": "signin"}).want(t, 200, "").body["link"]
		b := p.ask("POST", "/api/app/signin", in).want(t, 200, "").body
		c = a.newClient("")
		c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
		s = newTab(t, a, c, "beta-sso")
		s.question(t)
		isOver(t, "another browser at a link", other(s).open())
		if n := a.countRows(t, "SELECT COUNT(*) FROM linked_accounts WHERE user_id = '"+f.duoID+"'"); n != 1 {
			t.Fatalf("%d links", n)
		}
	})
}

// The app ends its attempt with a code that is none: what the browser does after that is void.
func TestAnAppEndsWhatItAskedForInTheBrowser(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		newProofFx(t, a, idp)
		c := a.beginApp(t, desktopApp())
		s := newTab(t, a, c, "acme-sso")
		cb := s.answer(t, idp, s.allowed(t), "alice")
		c.do("POST", "/api/app/signin/code", obj{}).want(t, 409, "signin_expired")
		isOver(t, "the provider's answer", s.do("GET", cb, nil))
		isOver(t, "the address again", s.open())
	})
}

const (
	onDesktop = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36"
	onAndroid = "Mozilla/5.0 (Linux; Android 16; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Mobile Safari/537.36"
)

// A program on a computer may call itself the app of a phone, and open the person's browser.
func TestAPhonesSignInInTheBrowserOfAComputer(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		// The sheet of an iPhone gives the address to the app and never asks the server for it.
		// So who does ask is no app's sheet, and the code that stands there is void.
		for _, ua := range []string{onDesktop, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/19.0 Safari/605.1.15"} {
			c := a.beginApp(t, phoneApp())
			s := newSheet(t, a, c, "acme-sso")
			s.headers["User-Agent"] = ua
			q := s.through(t, idp, "alice")
			isOver(t, "the page", s.do("GET", "/app/callback/ios?"+q.Encode(), nil))
			s.give(c, q).want(t, 409, "signin_expired")
		}
		c := a.beginApp(t, phoneApp())
		s := newSheet(t, a, c, "acme-sso")
		q := s.through(t, idp, "alice")
		for _, at := range []string{"", "?error=expired", "?code=x&state=y", "?code=" + url.QueryEscape(c.attempt+".x") + "&state=y", "?code=" + url.QueryEscape(q.Get("code")+"x")} {
			if r := a.newClient("").do("GET", "/app/callback/ios"+at, nil); r.code != 200 && r.code != 400 || strings.Contains(r.raw, "http-equiv") {
				t.Errorf("%s: %d %s", at, r.code, r.raw)
			}
		}
		s.give(c, q).want(t, 204, "") // not touched by those, and the app has it

		// Android's own page may hand the address on, so there the browser counts.
		android := func(ua string) (*client, *sheet) {
			c := a.beginApp(t, obj{"client": "android", "os": "android", "deviceName": "Tablet"})
			s := newSheet(t, a, c, "acme-sso", "client_id", testPublic+"/oauth/clients/android", "redirect_uri", testPublic+"/app/callback/android")
			s.headers["User-Agent"] = ua
			return c, s
		}
		c, s = android(onAndroid)
		if r := s.open(); r.code != 302 || !strings.HasPrefix(r.resp.Header.Get("Location"), idp.srv.URL) {
			t.Fatalf("a phone: %d %s", r.code, r.raw)
		}
		for _, ua := range []string{onDesktop, "", "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36"} {
			c, s = android(ua)
			if r := s.open(); !strings.Contains(r.raw, "PetalBook for Android on “Tablet” (Android)") {
				t.Fatalf("%q: %d %s", ua, r.code, r.raw)
			}
			loc, _ := finish(t, s.client, s.answer(t, idp, s.allowed(t), "alice"))
			u, _ := url.Parse(loc)
			if u.Path != "/app/callback/android" {
				t.Fatal(loc)
			}
			s.give(c, u.Query()).want(t, 204, "")
		}
	})
}

// Who saw the address may change what the server is to compare: another state, or another
// one first. What counts is what the app's verifier is good for.
func TestAStrangerCannotChangeTheAddressOfADesktop(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, oauthProviders(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.identity(t, f.own, "adm-b", "sub-dana")
		stranger := func(s *sheet, state string) *sheet {
			p, _ := url.ParseQuery(s.p.Encode())
			p.Set("state", state)
			return &sheet{client: a.newClient(""), p: p, verifier: s.verifier, state: state}
		}
		for name, states := range map[string][]string{"another state, then the real one": {"another-state-of-mine", ""}, "another state alone": {"another-state-of-mine"}, "two others, then the real one": {"another-state-of-mine", "and-one-more-of-mine", ""}} {
			for _, first := range []bool{true, false} { // the person was first, or the stranger
				c := a.beginApp(t, desktopApp())
				s := newTab(t, a, c, "acme-sso")
				var form url.Values
				if first {
					form = s.question(t)
				}
				for i, state := range states {
					o := stranger(s, state)
					if state == "" {
						o = stranger(s, s.state)
					}
					if r := o.open(); first || i > 0 {
						isOver(t, name, r)
					}
				}
				if first {
					isOver(t, name+": the person's answer", s.answers(form))
				}
				isOver(t, name+": the person", s.open())
				isOver(t, name+": the stranger again", stranger(s, "and-another-one-of-mine").open())
				c.do("POST", "/api/app/signin/code", obj{"code": "x", "verifier": s.verifier, "redirect_uri": desktopBack}).want(t, 409, "signin_expired")

				// What the app asks next is not touched.
				n := newTab(t, a, c, "acme-sso")
				loc, _ := finish(t, n.client, n.answer(t, idp, n.allowed(t), "alice"))
				isOver(t, name+": the one before, once more", s.open())
				n.give(c, deskBack(t, n.state, loc)).want(t, 204, "")
			}
		}

		// The person's own older tab, loaded again, ends itself and not the newer one.
		c := a.beginApp(t, desktopApp())
		browser := a.newClient("")
		older, newer := newTab(t, a, c, "acme-sso"), newTab(t, a, c, "acme-sso")
		older.cookies, newer.cookies = browser.cookies, browser.cookies
		older.question(t)
		form := newer.question(t)
		isOver(t, "the older tab", older.open())
		onward(t, newer.answers(form))

		// An attempt remembers so many and no more.
		c = a.beginApp(t, desktopApp())
		var s *sheet
		for i := range 16 {
			s = newTab(t, a, c, "acme-sso")
			s.ip = fmt.Sprintf("203.0.113.%d", i+1) // each address may start a few
			form = s.question(t)
		}
		isOver(t, "one too many", newTab(t, a, c, "acme-sso").open())
		isOver(t, "the last of the good ones", s.answers(form))
		isOver(t, "any more", newTab(t, a, c, "acme-sso").open())
	})
}
