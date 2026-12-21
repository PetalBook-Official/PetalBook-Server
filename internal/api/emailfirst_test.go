package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
)

// The sign-in page asks for the address first (signin.emailFirst, on by
// default): GET /api/auth/providers says identifierFirst, whether or not any
// domain routes to a single sign-on. A site or an organisation may turn it off
// for the form with the username and the password together; a domain routed to
// a single sign-on still asks for the address first.
func TestTheSignInPageAsksForTheAddressFirst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		anon := a.newClient("203.0.113.1")
		page := func(q string) map[string]any {
			return anon.do("GET", "/api/auth/providers"+q, nil).want(t, 200, "").body
		}
		if p := page(""); p["identifierFirst"] != true || p["ssoEntry"] != false || p["emailCode"] != true {
			t.Fatal(p)
		}
		if p := page("?tenant=acme"); p["identifierFirst"] != true {
			t.Fatal(p)
		}
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/"+settings.SigninEmailFirst, map[string]any{"value": false}).want(t, 200, "")
		if p := page("?tenant=acme"); p["identifierFirst"] != false {
			t.Fatal(p)
		}
		if p := page("?tenant=beta"); p["identifierFirst"] != true {
			t.Fatal(p)
		}
		f.root.putSetting(settings.SigninEmailFirst, false).want(t, 200, "")
		if p := page(""); p["identifierFirst"] != false {
			t.Fatal(p)
		}
	})
}

// After the address, what the page does next is decided from answers that are
// the same for an address an account holds verified, one it holds unverified,
// a disabled account's and one nobody has: where its domain signs in
// (POST /api/auth/discover) and the code step (POST /api/auth/email/begin).
func TestTheStepAfterTheAddressIsTheSameWhateverTheAccount(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		verifiedUser(t, a, "gone", "gone@example.test")
		f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "gone"), map[string]any{"disabled": true}).want(t, 200, "")
		a.addUser("unver", pw, "member").do("PATCH", "/api/account", map[string]any{"email": "unver@example.test"}).want(t, 200, "")
		addrs := []string{"tang@example.test", "gone@example.test", "unver@example.test", "nobody@example.test"}
		same := func(name string, call func(i int, addr string) result) {
			t.Helper()
			var first result
			for i, addr := range addrs {
				r := call(i, addr)
				if i == 0 {
					first = r
				} else if r.code != first.code || r.raw != first.raw {
					t.Fatalf("%s tells %s from %s: %d %s / %d %s", name, addrs[0], addr, first.code, first.raw, r.code, r.raw)
				}
			}
		}
		same("discover", func(i int, addr string) result {
			return discover(a.newClient("198.51.100."+string(rune('1'+i))), addr).want(t, 200, "")
		})
		same("begin", func(i int, addr string) result {
			return codeBegin(a.newClient("203.0.113."+string(rune('1'+i))), addr).want(t, 202, "")
		})
		// A domain routed to an organisation's single sign-on: the same for an
		// account of it and an address nobody has; required, the code step sends it there.
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		f.route(t, f.admB, f.tenB, "acme.example", id)
		verifiedUser(t, a, "alice", "alice@acme.example")
		addrs = []string{"alice@acme.example", "nobody@acme.example"}
		same("discover (routed)", func(i int, addr string) result {
			return discover(a.newClient("198.51.100.1"+string(rune('1'+i))), addr).want(t, 200, "")
		})
		a.clock.Advance(time.Minute)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		same("begin (required)", func(i int, addr string) result {
			return codeBegin(a.newClient("203.0.113.1"+string(rune('1'+i))), addr).want(t, 409, "sso_required")
		})
	})
}

// Where single sign-on is required (the site's signin.ssoOnly, or the
// organisation's on its own page), no code is offered: the page shows what it
// showed before, the SSO refusal or the SSO step, never a code step that sends
// nothing.
func TestCodesAreOffWhereSingleSignOnIsRequired(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		enableMail(t, f.root, fakeMail(t))
		anon := a.newClient("203.0.113.7")
		page := func(q string) map[string]any {
			return anon.do("GET", "/api/auth/providers"+q, nil).want(t, 200, "").body
		}
		if p := page(""); p["emailCode"] != true {
			t.Fatal(p)
		}
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		if p := page("?tenant=acme"); p["emailCode"] != false {
			t.Fatalf("the organisation's own page: %v", p)
		}
		if p := page(""); p["emailCode"] != true {
			t.Fatalf("the site's page: %v", p)
		}
		f.root.do("POST", "/api/admin/providers", idp.providerBody("site-sso", map[string]any{"enabled": true})).want(t, 201, "")
		f.root.putSetting("signin.ssoOnly", true).want(t, 200, "")
		if p := page(""); p["emailCode"] != false {
			t.Fatalf("the site's ssoOnly: %v", p)
		}
		codeBegin(a.newClient("203.0.113.8"), "someone@example.test").want(t, 403, "email_code_off")
	})
}

// One Continue spends one of the IP's sign-in requests: POST
// /api/auth/email/begin with "route": true answers where the address's domain
// signs in (200 {"sso"}, no code sent) or sends the code (202), so the page
// does not first ask POST /api/auth/discover. The answer is the domain's alone.
func TestOneContinueIsOneRequest(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		f.route(t, f.admB, f.tenB, "acme.example", id)
		verifiedUser(t, a, "alice", "alice@acme.example")
		f.root.putSetting("signin.perMinute", 2).want(t, 200, "")
		cont := func(c *client, email string) result {
			return c.do("POST", "/api/auth/email/begin", map[string]any{"email": email, "lang": "en", "route": true})
		}
		addrs := []string{"alice@acme.example", "nobody@acme.example"}
		var first result
		for i, addr := range addrs {
			r := cont(a.newClient("198.51.100.4"+string(rune('1'+i))), addr).want(t, 200, "")
			sso, _ := r.body["sso"].(map[string]any)
			if sso == nil || sso["slug"] != "acme-sso" || sso["enforced"] != false {
				t.Fatal(r.raw)
			}
			if i == 0 {
				first = r
			} else if r.raw != first.raw {
				t.Fatalf("tells the addresses apart: %s / %s", first.raw, r.raw)
			}
		}
		if n := srv.Quiet(300 * time.Millisecond); n != 0 {
			t.Fatalf("%d messages: the route sends no code", n)
		}
		// The second request of the minute is still there: the Continue was one.
		for i, addr := range addrs {
			c := a.newClient("198.51.100.4" + string(rune('1'+i)))
			codeBegin(c, addr).want(t, 202, "")
			codeBegin(c, addr).want(t, 429, "rate_limited")
		}
		// An address no domain routes: the code is sent, as without the route.
		cont(a.newClient("198.51.100.50"), "tang@example.test").want(t, 202, "")
		// Required: 409 sso_required, as before.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		cont(a.newClient("198.51.100.51"), "alice@acme.example").want(t, 409, "sso_required")
	})
}
