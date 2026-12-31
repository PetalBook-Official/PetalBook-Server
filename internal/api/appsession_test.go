package api_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// pageOf makes the session of the page in an app, as the app does with its credential.
func (p *app) pageOf(t *testing.T) *client {
	t.Helper()
	r := p.ask("POST", "/api/app/session", obj{}).want(t, 204, "")
	c := p.a.newClient("")
	for _, ck := range (&http.Response{Header: r.head}).Cookies() {
		if ck.MaxAge != 24*60*60 || !ck.HttpOnly {
			t.Fatalf("%+v", ck)
		}
		c.cookies[ck.Name] = ck
	}
	if len(c.cookies) != 1 {
		t.Fatalf("%v", r.head)
	}
	return c
}

func signedOut(t *testing.T, c *client, reason string) {
	t.Helper()
	if r := c.do("GET", "/api/session", nil).want(t, 200, ""); r.user() != nil || r.body["endedReason"] != reason {
		t.Fatalf("want ended (%s): %s", reason, r.raw)
	}
}

// The page in an app gets its session from the app's credential, and it is the device's.
func TestThePageOfAnApp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tm := newTeam(t, a)
		p := a.signInApp(t, "edith")
		page := p.pageOf(t)
		if r := page.do("GET", "/api/session", nil).want(t, 200, ""); r.user()["id"] != tm.editorID || r.body["client"] != "app" || r.body["token"] != nil {
			t.Fatalf("%s", r.raw)
		}
		if r := tm.editor.do("GET", "/api/session", nil).want(t, 200, ""); r.body["client"] != nil {
			t.Fatalf("a browser's: %s", r.raw)
		}
		page.do("GET", "/api/spaces/"+tm.sid+"/tree", nil).want(t, 200, "")
		page.do("GET", "/api/app/copies", nil).want(t, 401, "unauthenticated") // the session is no credential of a device

		// Only the app itself makes one.
		tm.editor.do("POST", "/api/app/session", obj{}).want(t, 401, "unauthenticated")
		p.send("POST", "/api/app/session", "application/json", strings.NewReader("{}"), "Origin", "https://elsewhere.example").want(t, 403, "")
		p.send("POST", "/api/app/session", "application/json", strings.NewReader("{}"), "Sec-Fetch-Site", "cross-site").want(t, 403, "")
		tok := tm.editor.do("POST", "/api/account/tokens", obj{"name": "x", "access": "write", "spaces": []string{tm.sid}}).want(t, 201, "").body["secret"].(string)
		a.newClient("").do("POST", "/api/app/session", nil, "Authorization", "Bearer "+tok).want(t, 403, "token_scope")

		// It is no sign-in of the lists, and pushes none out.
		for i := range 3 {
			a.clock.Advance(time.Duration(i) * time.Second)
			page = p.pageOf(t)
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM sessions WHERE client = 'app'`); n != 2 {
			t.Fatalf("%d sessions of the page", n)
		}
		if l := tm.editor.do("GET", "/api/account/sessions", nil).want(t, 200, "").body["sessions"].([]any); len(l) != 1 {
			t.Fatalf("%v", l)
		}

		// The organization it chose is there in the next one.
		page.do("PUT", "/api/session/tenant", obj{"tenant": store.DefaultTenantID}).want(t, 200, "")
		if n := a.countRows(t, `SELECT COUNT(*) FROM app_devices WHERE current_tenant = '`+store.DefaultTenantID+`'`); n != 1 {
			t.Error("the device does not know the organization its page chose")
		}

		// A day, and the app makes the next.
		a.clock.Advance(25 * time.Hour)
		signedOut(t, page, "expired")
		p.renew(t)
		page = p.pageOf(t)

		// A browser of the person that signs out everywhere else ends it, and the page of an
		// app that does so keeps its own device.
		other := a.signInApp(t, "edith")
		browser := a.newClient("")
		browser.do("POST", "/api/login", good("edith")).want(t, 200, "")
		page.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		page.do("GET", "/api/account", nil).want(t, 200, "")
		p.renew(t)
		wantRefused(t, other.refreshWith(other.refresh), "device_signed_out", "keep")
		signedOut(t, browser, "signed_out_elsewhere")
		browser.do("POST", "/api/login", good("edith")).want(t, 200, "")
		browser.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		signedOut(t, page, "signed_out_elsewhere")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
	})
}

// Whatever ends the sign-in of a device ends the session of its page at once, also one that
// was just used and is in memory.
func TestThePageEndsWithItsDevice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		for name, end := range map[string]func(p *app){
			"the app": func(p *app) {
				p.a.form("/oauth/revoke", map[string][]string{"token": {p.refresh}, "client_id": {p.clientID()}}).want(t, 200, "")
			},
			"an administrator": func(p *app) {
				root.reverify(t)
				root.do("DELETE", "/api/users/"+tm.editorID+"/sessions", nil).want(t, 200, "")
			},
			"a stolen token": func(p *app) {
				old := p.refresh
				p.renew(t)
				p.renew(t)
				a.clock.Advance(2 * time.Minute)
				wantRefused(t, p.refreshWith(old), "reuse_detected", "keep")
			},
			"a password set on the command line": func(p *app) {
				if _, err := a.auth.SetPassword(context.Background(), "edith", pw); err != nil {
					t.Fatal(err)
				}
				wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
			},
			"the next sign-in on it": func(p *app) {
				c := a.beginApp(t, obj{"client": "ios", "os": "ios", "device": p.id})
				c.do("POST", "/api/login", good("edith")).want(t, 200, "")
				if next := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")); next.id != p.id {
					t.Fatal("another device")
				}
			},
		} {
			p := a.signInApp(t, "edith")
			page := p.pageOf(t)
			page.do("GET", "/api/account", nil).want(t, 200, "")
			end(p)
			if page.do("GET", "/api/account", nil).code != 401 {
				t.Errorf("%s: the page is still signed in", name)
			}
			if r := p.ask("POST", "/api/app/session", obj{}); r.code != 401 {
				t.Errorf("%s: another session is made: %d %s", name, r.code, r.raw)
			}
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM sessions WHERE client = 'app'`); n != 0 {
			t.Errorf("%d sessions are left", n)
		}

		// One made while the device ends is never left over.
		for range 8 {
			a.clock.Advance(24 * time.Hour)
			p := a.signInApp(t, "victor")
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() { p.ask("POST", "/api/app/session", obj{}) })
			}
			wg.Go(func() {
				p.a.form("/oauth/revoke", map[string][]string{"token": {p.refresh}, "client_id": {p.clientID()}})
			})
			wg.Wait()
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM sessions s JOIN app_devices d ON d.id = s.device_id WHERE d.ended > 0`); n != 0 {
			t.Errorf("%d sessions of devices that ended", n)
		}

		// The site stops letting the app in: the page too.
		p := a.signInApp(t, "edith")
		page := p.pageOf(t)
		root = a.newClient("")
		root.do("POST", "/api/login", good("root")).want(t, 200, "")
		root.putSetting("apps.platforms", []string{"desktop"}).want(t, 200, "")
		page.do("GET", "/api/account", nil).want(t, 403, "app_refused")
	})
}

// No administration with the session of an app's page, whoever holds it: every route of
// the table that is one is refused, and a space they only administer is not there.
func TestNothingIsAdministeredInAnApp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tm := newTeam(t, a)
		p := a.signInApp(t, "root")
		page := p.pageOf(t)
		n := 0
		for _, rt := range api.Routes() {
			if !rt.Session || !rt.SiteAdmin && !rt.Admin && !strings.HasPrefix(rt.Pattern, "/api/admin/") {
				continue
			}
			ordinary := false
			for _, k := range rt.OrKeys {
				ordinary = ordinary || k == "tenant.spaces.create"
			}
			if ordinary {
				continue
			}
			n++
			path := strings.NewReplacer("{tenant}", store.DefaultTenantID, "{id}", tm.editorID, "{key}", "apps.access", "{name}", "x", "{space}", tm.sid).Replace(rt.Pattern)
			if r := page.do(rt.Method, path, nil); r.code != 403 || r.body["error"] != "app_session_scope" {
				t.Errorf("%s %s: %d %s", rt.Method, rt.Pattern, r.code, r.raw)
			}
		}
		if n < 50 {
			t.Fatalf("only %d routes", n)
		}
		page.do("GET", "/api/spaces", nil, "PetalBook-Scope", "tenant:"+store.DefaultTenantID).want(t, 403, "app_session_scope")
		page.do("POST", "/api/session/handoff", obj{"to": "x"}).want(t, 403, "app_session_scope")
		page.do("GET", "/api/spaces/"+tm.sid+"/tree", nil).want(t, 404, "not_found")
		if l := page.do("GET", "/api/session", nil).want(t, 200, "").user()["permissions"].([]any); len(l) > 1 {
			t.Fatalf("%v", l)
		}
		sid := page.do("POST", "/api/spaces", obj{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		page.do("GET", "/api/spaces/"+sid+"/tree", nil).want(t, 200, "")
	})
}

// The page of an app where somebody is signed in makes no session of a browser, which would
// outlive the device and have administration: the next person signs in through the app too.
func TestNobodySignsInBesideTheApp(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	o := providersOpts()
	o.oauth = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.do("POST", "/api/admin/providers", idp.providerBody("company", map[string]any{"enabled": true})).want(t, 201, "")
		tm := newTeam(t, a)
		p := a.signInApp(t, "edith")
		page := p.pageOf(t)
		invite := root.do("POST", "/api/invites", obj{"role": "member"}).want(t, 201, "").body["token"].(string)
		accept := obj{"token": invite, "username": "nia", "name": "Nia", "password": pw}

		for path, body := range map[string]obj{
			"/api/login":                    good("root"),
			"/api/setup":                    {},
			"/api/invites/accept":           accept,
			"/api/register/confirm":         {},
			"/api/auth/passkey/finish":      {},
			"/api/auth/email/finish":        {},
			"/api/auth/email/signup":        {},
			"/api/auth/oidc/company/start":  {"intent": "login"},
			"/api/auth/oidc/company/start ": {"intent": "invite", "token": invite},
		} {
			for _, secret := range []string{"", "pbs_unknown"} {
				page.do("POST", strings.TrimSpace(path), body, signinHeader, secret).want(t, 409, "signin_expired")
			}
		}
		if r := page.do("GET", "/api/auth/oidc/company/start", nil); r.resp.Header.Get("Location") != "/login?sso_error=expired" {
			t.Errorf("a provider asked in the page: %d %s", r.code, r.resp.Header.Get("Location"))
		}
		// An attempt that is over takes nothing from the person who is signed in.
		if u := page.do("GET", "/api/session", nil, signinHeader, "pbs_unknown").want(t, 200, "").user(); u == nil || u["id"] != tm.editorID {
			t.Fatalf("%v", u)
		}
		page.do("GET", "/api/account", nil, signinHeader, "pbs_unknown").want(t, 200, "")
		// Nor does it let anybody else past.
		tm.editor.do("GET", "/api/account", nil, signinHeader, "pbs_unknown").want(t, 409, "signin_expired")

		// Through the app the invitation is still good, and makes a device of its own.
		c := a.beginApp(t, phoneApp())
		c.cookies = page.cookies
		c.do("POST", "/api/invites/accept", accept).want(t, 201, "")
		if s := c.do("GET", "/api/session", nil).want(t, 200, ""); s.body["client"] != "signin" {
			t.Fatalf("%s", s.raw)
		}
		next := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		if next.id == p.id {
			t.Fatal("another person has the same device")
		}
		next.pageOf(t).do("GET", "/api/admin/settings", nil).want(t, 403, "app_session_scope")
	})
}
