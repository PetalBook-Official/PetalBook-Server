package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

const appleRelay = "q8x1b@privaterelay.appleid.com"

// appleFx is a site with Sign in with Apple, whose app is of the same team.
type appleFx struct {
	a     *acc
	idp   *fakeIDP
	apple *testidp.Apple
	admin *client
}

func newAppleFx(t *testing.T, a *acc) *appleFx {
	t.Helper()
	a.setSetting(t, "registration.mode", "open")
	key, keyPEM := appleP8(t)
	f := &appleFx{a: a, idp: newIDPFor(t, "apple"), apple: &testidp.Apple{App: "org.example.notes", Key: &key.PublicKey, Now: a.clock.Now}}
	f.idp.idp.Apple = f.apple
	f.idp.addUser("ann", testidp.Claims{"sub": "s-ann", "email": "ann@icloud.test", "email_verified": "true", "name": nil})
	f.idp.addUser("bob", testidp.Claims{"sub": "s-bob", "email": appleRelay, "email_verified": true, "is_private_email": true, "name": nil})
	f.admin = a.setup("kazuha", pw)
	f.admin.do("POST", "/api/admin/providers", obj{"template": "apple", "clientId": idpClient,
		"apple": obj{"teamId": "ABCDE12345", "keyId": "KEY1234567", "privateKey": keyPEM}}).want(t, 201, "")
	pointAt(t, a, "apple", f.idp.srv.URL, f.idp.srv.URL)
	return f
}

// sheet is what the app sends of the system's sheet, for the attempt c is of.
func (f *appleFx) sheet(c *client, who string, edit func(map[string]any)) obj {
	sum := sha256.Sum256([]byte("petalbook-apple-nonce:" + c.headers[signinHeader]))
	tok, code := f.idp.idp.Sheet(who, hex.EncodeToString(sum[:]), edit)
	return obj{"provider": "apple", "identityToken": tok, "code": code}
}

func (f *appleFx) give(c *client, body obj) result {
	return c.do("POST", "/api/app/signin/apple", body)
}

// signIn signs who in to a new device by the sheet.
func (f *appleFx) signIn(t *testing.T, who string) *app {
	t.Helper()
	c := f.a.beginApp(t, phoneApp())
	f.give(c, f.sheet(c, who, nil)).want(t, 204, "")
	return appOf(t, f.a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
}

// onTheWeb signs who in in a browser.
func (f *appleFx) onTheWeb(t *testing.T, who string) *client {
	t.Helper()
	c := f.a.newClient("")
	if loc := f.idp.signIn2(t, c, "apple", who, obj{}); loc != "/" {
		t.Fatal(loc)
	}
	return c
}

// of begins an attempt of the device for a ticket of its page.
func (p *app) of(t *testing.T, link string) *client {
	t.Helper()
	b := p.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "link": link}).want(t, 200, "").body
	c := p.a.newClient("")
	c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
	return c
}

func wantFailed(t *testing.T, what string, r result, code string) {
	t.Helper()
	if r.code != 409 || r.body["error"] != "signin_failed" || r.body["code"] != code {
		t.Errorf("%s: want %s: %d %s", what, code, r.code, r.raw)
	}
}

func userOf(c *client, t *testing.T) string {
	t.Helper()
	u := c.do("GET", "/api/session", nil).want(t, 200, "").user()
	if u == nil {
		return ""
	}
	return u["id"].(string)
}

func TestTheNonceOfTheAppleSheet(t *testing.T) {
	t.Parallel()
	if got := auth.AppleNonce("pbs_test"); got != "4d26073c13d5dc118a3f60c6b11d0f41cf1bca69dd7379253ccc1f98595c6bd6" {
		t.Fatal(got)
	}
}

func TestTheAppleSheetSignsIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		// A new account, with the name the sheet gives beside the token.
		c := a.beginApp(t, phoneApp())
		body := f.sheet(c, "ann", nil)
		body["name"] = " Ann Lee\n"
		if r := f.give(c, body).want(t, 204, ""); len(r.resp.Cookies()) != 1 || r.resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%v", r.resp.Header)
		}
		u := c.do("GET", "/api/session", nil).want(t, 200, "").user()
		if u["name"] != "Ann Lee" || u["email"] != "ann@icloud.test" || u["emailVerified"] != true {
			t.Fatal(u)
		}
		p := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		f.give(c, f.sheet(c, "ann", nil)).want(t, 409, "signin_expired")
		// The same person in a browser is in the same account, and again in the app.
		if id := userOf(f.onTheWeb(t, "ann"), t); id != u["id"] {
			t.Fatal("the web made another account")
		}
		if id := userOf(f.signIn(t, "ann").pageOf(t), t); id != u["id"] {
			t.Fatal("the sheet made another account")
		}
		apple := 0
		for _, e := range f.admin.audit(t, "login") {
			if d, _ := e["detail"].(obj); d["provider"] == "apple" {
				apple++
			}
		}
		if apple != 3 {
			t.Errorf("%d sign-ins in the audit log", apple)
		}

		// Signing in again on a device is for its own person.
		again := p.asks(t, a, "")
		wantFailed(t, "another person", f.give(again, f.sheet(again, "bob", nil)), "different_account")
		f.give(again, f.sheet(again, "ann", nil)).want(t, 204, "")
		if q := appOf(t, a, again.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")); q.id != p.id {
			t.Error("signing in again made another device")
		}

		// The terms hold the sign-in as they do any other.
		f.admin.putSetting("legal.version", "v2").want(t, 200, "")
		c = a.beginApp(t, phoneApp())
		f.give(c, f.sheet(c, "ann", nil)).want(t, 204, "")
		if r := c.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "signin_unfinished"); r.body["needs"] != "terms" {
			t.Fatal(r.raw)
		}
		f.admin.do("POST", "/api/account/terms", obj{"layer": "site", "version": "v2"}).want(t, 200, "")
		c.do("POST", "/api/account/terms", obj{"layer": "site", "version": "v2"}).want(t, 200, "")

		// A site that takes no new people takes none here.
		f.admin.putSetting("registration.mode", "invite").want(t, 200, "")
		c = a.beginApp(t, phoneApp())
		wantFailed(t, "no invitation", f.give(c, f.sheet(c, "bob", nil)), "invite_required")
		inv := f.admin.do("POST", "/api/invites", obj{"role": "member", "days": 7}).want(t, 201, "")
		body = f.sheet(c, "bob", nil)
		body["invite"] = inv.body["token"]
		f.give(c, body).want(t, 204, "")
		if userOf(c, t) == u["id"] {
			t.Fatal("the invitation went to somebody else")
		}
	})
}

func TestWhatTheAppleSheetIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		c := a.beginApp(t, phoneApp())
		set := func(k string, v any) func(map[string]any) { return func(m map[string]any) { m[k] = v } }
		f.apple.Asked()
		for name, edit := range map[string]func(map[string]any){
			"another nonce":        set("nonce", strings.Repeat("0", 64)),
			"no nonce":             func(m map[string]any) { delete(m, "nonce") },
			"the web's client":     set("aud", idpClient),
			"another app":          set("aud", "org.example.other"),
			"two clients":          set("aud", []string{"org.example.notes", "org.example.other"}),
			"another issuer":       set("iss", "https://appleid.example"),
			"over":                 set("exp", a.clock.Now().Add(-time.Minute).Unix()),
			"no subject":           set("sub", ""),
			"the attempt's secret": set("nonce", c.headers[signinHeader]),
		} {
			wantFailed(t, name, f.give(c, f.sheet(c, "ann", edit)), "idp_error")
		}
		if asked := f.apple.Asked(); slices.Contains(asked, "/token") {
			t.Error("a code was exchanged for a token that is not good")
		}
		// A token somebody made up, one of another attempt, and the code of another person.
		body := f.sheet(c, "ann", nil)
		tok := body["identityToken"].(string)
		body["identityToken"] = tok[:strings.LastIndexByte(tok, '.')+1] + "AAAA"
		wantFailed(t, "a signature", f.give(c, body), "idp_error")
		wantFailed(t, "another attempt's", f.give(c, f.sheet(a.beginApp(t, phoneApp()), "ann", nil)), "idp_error")
		body = f.sheet(c, "ann", nil)
		body["code"] = f.sheet(c, "bob", nil)["code"]
		wantFailed(t, "another person's code", f.give(c, body), "idp_error")
		body = f.sheet(c, "ann", nil)
		body["code"] = "made-up"
		wantFailed(t, "a code", f.give(c, body), "idp_error")
		if n := len(f.admin.audit(t, "login_failed")); n != 13 {
			t.Errorf("%d refusals in the audit log", n)
		}
		if n := a.countRows(t, "SELECT COUNT(*) FROM users"); n != 1 {
			t.Fatalf("%d accounts", n)
		}

		for _, k := range []string{"provider", "identityToken", "code"} {
			body := f.sheet(c, "ann", nil)
			delete(body, k)
			f.give(c, body).want(t, 400, "invalid")
		}
		none := a.newClient("")
		f.give(none, f.sheet(c, "ann", nil)).want(t, 409, "signin_expired")
		body = f.sheet(c, "ann", nil)
		body["provider"] = "nobody"
		wantFailed(t, "no such provider", f.give(c, body), "provider_unavailable")
		android := a.beginApp(t, obj{"client": "android", "os": "android"})
		wantFailed(t, "another phone", f.give(android, f.sheet(android, "ann", nil)), "provider_unavailable")

		// An attempt for an organization's sign-in is never Apple's.
		org := f.admin
		org.putSetting("features.tenancy", true).want(t, 200, "")
		org.reverify(t)
		ten := org.do("POST", "/api/admin/tenants", obj{"slug": "acme", "name": "Acme"}).want(t, 201, "").body["id"].(string)
		ann := f.signIn(t, "ann")
		annID := userOf(ann.pageOf(t), t)
		if _, err := store.AddMembership(t.Context(), a.st.Q(), store.NewMembership{Tenant: ten, User: annID, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(annID)
		if r := ann.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "tenant": ten}); r.code == 200 {
			c := a.newClient("")
			c.headers[signinHeader] = r.body["secret"].(string)
			wantFailed(t, "an organization", f.give(c, f.sheet(c, "ann", nil)), "provider_unavailable")
		} else {
			t.Errorf("no attempt for the organization: %d %s", r.code, r.raw)
		}

		// Apple cannot be asked: the keys are known by now, and the code is not taken.
		f.apple.SetDown(true)
		wantFailed(t, "Apple is down", f.give(c, f.sheet(c, "ann", nil)), "provider_unavailable")
		if err := a.auth.ReloadProviders(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"name": "Apple ID"}).want(t, 200, "") // its keys are read anew
		wantFailed(t, "no keys", f.give(c, f.sheet(c, "ann", nil)), "provider_unavailable")
		f.apple.SetDown(false)
		f.give(c, f.sheet(c, "ann", nil)).want(t, 204, "")

		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"enabled": false}).want(t, 200, "")
		c = a.beginApp(t, phoneApp())
		wantFailed(t, "turned off", f.give(c, f.sheet(c, "ann", nil)), "provider_unavailable")
		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"enabled": true}).want(t, 200, "")

		f.admin.putSetting("signin.perMinute", 5).want(t, 200, "")
		limited := false
		for range 12 {
			if r := f.give(c, f.sheet(c, "ann", set("nonce", "x"))); r.code == 429 {
				if r.body["error"] != "rate_limited" || r.resp.Header.Get("Retry-After") == "" {
					t.Error(r.raw)
				}
				limited = true
				break
			}
		}
		if !limited {
			t.Error("no limit")
		}
	})
}

// A link and a verification take the sheet as well, for the account of the device's page.
func TestTheAppleSheetLinksAndVerifies(t *testing.T) {
	t.Parallel()
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		f.signIn(t, "bob")
		a.addUser("tang", pw, "member")
		p := a.signInApp(t, "tang")
		page := p.pageOf(t)
		link := func() *client {
			return p.of(t, page.do("POST", "/api/account/links/apple/start", obj{"purpose": "signin"}).want(t, 200, "").body["link"].(string))
		}
		c := link()
		wantFailed(t, "somebody's Apple", f.give(c, f.sheet(c, "bob", nil)), "identity_in_use")
		if r := f.give(c, f.sheet(c, "ann", nil)).want(t, 204, ""); len(r.resp.Cookies()) != 0 {
			t.Error("a link made a session")
		}
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 401, "unauthenticated")
		if userOf(f.signIn(t, "ann").pageOf(t), t) != mustUserID(t, a, "tang") {
			t.Fatal("not linked")
		}

		// Somebody with Apple alone verifies by it: the page is told of the sheet.
		bob := f.signIn(t, "bob")
		page = bob.pageOf(t)
		a.clock.Advance(time.Hour)
		page = bob.renewed(t).pageOf(t)
		opts := page.do("GET", "/api/session/reverify?purpose=password", nil).want(t, 200, "").body["signin"].([]any)
		if len(opts) != 1 || opts[0].(obj)["native"] != "apple" {
			t.Fatalf("%v", opts)
		}
		c = bob.of(t, page.do("POST", "/api/session/reverify/signin/start", obj{"provider": "apple", "purpose": "password"}).want(t, 200, "").body["link"].(string))
		wantFailed(t, "another person", f.give(c, f.sheet(c, "ann", nil)), "different_account")
		f.give(c, f.sheet(c, "bob", nil)).want(t, 204, "")
	})
}

func (p *app) renewed(t *testing.T) *app {
	p.renew(t)
	return p
}

func TestWhereTheAppleSheetIsOffered(t *testing.T) {
	t.Parallel()
	native := func(t *testing.T, a *acc) string {
		t.Helper()
		out := []string{}
		for _, path := range []string{"/api/auth/providers", "/api/auth/providers?tenant=default"} {
			for _, v := range a.newClient("").do("GET", path, nil).want(t, 200, "").body["providers"].([]any) {
				out = append(out, fmt.Sprint(v.(obj)["slug"], ":", v.(obj)["native"]))
			}
		}
		return strings.Join(out, " ")
	}
	google := obj{"template": "google", "clientId": "g", "clientSecret": "s"}
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newAppleFx(t, a)
		f.admin.do("POST", "/api/admin/providers", google).want(t, 201, "")
		if got := native(t, a); got != "google:<nil> apple:apple google:<nil> apple:apple" {
			t.Error(got)
		}
		f.admin.do("PATCH", "/api/admin/providers/apple", obj{"apple": obj{"teamId": "TEAM123456"}}).want(t, 200, "")
		if got := native(t, a); got != "google:<nil> apple:<nil> google:<nil> apple:<nil>" {
			t.Error("another team's: " + got)
		}
		c := a.beginApp(t, phoneApp())
		wantFailed(t, "another team", f.give(c, f.sheet(c, "ann", nil)), "provider_unavailable")
	})
	o := providersOpts()
	o.oauth = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		newAppleFx(t, a)
		if got := native(t, a); got != "apple:<nil> apple:<nil>" {
			t.Error("without the app: " + got)
		}
	})
}
