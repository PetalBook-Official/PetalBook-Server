package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
)

// The account's language is a registry tag: PATCH /api/account reads what it
// is given as a language, refuses what is none, and every answer that shows
// the user shows it (docs/api.md, "Languages").
func TestTheAccountLanguageIsAReadRegistryTag(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		c := a.addUser("tang", pw, "member")
		if got := c.do("GET", "/api/account", nil).want(t, 200, "").user()["lang"]; got != "" {
			t.Fatalf("an account made with no language has %v", got)
		}
		for _, c2 := range [][2]string{{"zh_CN.UTF-8", "zh-CN"}, {"en", "en-US"}, {"EN-gb", "en-GB"}, {"zh-Hant", "zh-TW"}, {" zh-Hans-SG ", "zh-SG"}} {
			in, want := c2[0], c2[1]
			r := c.do("PATCH", "/api/account", map[string]any{"lang": in}).want(t, 200, "")
			if r.user()["lang"] != want {
				t.Fatalf("%q was stored as %v, want %s", in, r.user()["lang"], want)
			}
			if got := c.do("GET", "/api/account", nil).user()["lang"]; got != want {
				t.Fatalf("GET /api/account says %v, want %s", got, want)
			}
			if got := c.do("GET", "/api/session", nil).user()["lang"]; got != want {
				t.Fatalf("GET /api/session says %v, want %s", got, want)
			}
		}
		// What reads as no language is 400 invalid and changes nothing, nor anything else in the request.
		for _, bad := range []string{"fr", "", "ja-JP", "english", "und", "zh--CN"} {
			c.do("PATCH", "/api/account", map[string]any{"lang": bad, "name": "Changed"}).want(t, 400, "invalid")
		}
		u := c.do("GET", "/api/account", nil).user()
		if u["lang"] != "zh-SG" || u["name"] == "Changed" {
			t.Fatalf("a refused request changed the account: %v", u)
		}
		// It is not audited.
		if n := len(auditKinds(t, root, "user_changed")); n != 0 {
			t.Fatalf("the language was audited: %d rows", n)
		}
		// The administrators' lists show it too.
		if got := root.do("GET", "/api/users", nil).want(t, 200, ""); !strings.Contains(got.raw, `"lang":"zh-SG"`) {
			t.Fatalf("the list of people does not show the language: %s", got.raw)
		}
	})
}

// The first session fills an empty language from the request's Accept-Language
// and never changes one that is set; an administrator's creation keeps the
// language it was given.
func TestTheFirstSignInFillsAnEmptyAccountLanguage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		r := root.do("POST", adminUsers, map[string]any{"username": "given", "lang": "zh-Hans"}).want(t, 201, "")
		if r.user()["lang"] != "zh-CN" {
			t.Fatalf("the language an administrator gave: %s", r.raw)
		}
		r = root.do("POST", adminUsers, map[string]any{"username": "none"}).want(t, 201, "")
		if r.user()["lang"] != "" {
			t.Fatalf("no language was given: %s", r.raw)
		}
		for name, lang := range map[string]string{"kept": "zh-Hans", "empty": ""} {
			if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: name, Role: "member", Password: "first-pass-123", Lang: lang}); err != nil {
				t.Fatal(err)
			}
		}
		// A request that says none leaves it empty.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "empty", "password": "first-pass-123"}).want(t, 200, "")
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "empty", "password": "first-pass-123"}, "Accept-Language", "fr").want(t, 200, "")
		// The first request that says one fills it, the answer already has it.
		li := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "empty", "password": "first-pass-123"}, "Accept-Language", "fr, zh-TW;q=0.8, en;q=0.5").want(t, 200, "")
		if li.user()["lang"] != "zh-TW" {
			t.Fatalf("the sign-in answer: %s", li.raw)
		}
		li = a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "empty", "password": "first-pass-123"}, "Accept-Language", "en").want(t, 200, "")
		if li.user()["lang"] != "zh-TW" {
			t.Fatalf("a language that is set was changed: %s", li.raw)
		}
		// One that was given stays.
		li = a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "kept", "password": "first-pass-123"}, "Accept-Language", "en").want(t, 200, "")
		if li.user()["lang"] != "zh-CN" {
			t.Fatalf("the language of an administrator's creation: %s", li.raw)
		}
	})
}

// A person is mailed in their own language, else the request's, else the
// default language in effect.
func TestMailIsInThePersonsLanguageThenTheRequestsThenTheDefault(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		chinese := func(subject string) bool { return strings.Contains(subject, "确认") }
		c := a.addUser("tang", pw, "member")
		c.do("PATCH", "/api/account", map[string]any{"email": "tang@example.test"}).want(t, 200, "")
		send := func(hdr ...string) string {
			t.Helper()
			a.clock.Advance(2 * time.Hour) // the address's hourly allowance
			n := len(srv.Messages())
			c.do("POST", "/api/account/email/verify", map[string]any{}, hdr...).want(t, 202, "")
			return srv.Wait(n + 1)[n].Subject
		}
		// No language of their own, none in the request: the site's default.
		if chinese(send()) {
			t.Fatal("the default language is en-US")
		}
		root.putSetting("language.default", "zh-CN").want(t, 200, "")
		if !chinese(send()) {
			t.Fatal("the site's default language was not used")
		}
		// The request's language comes before the default.
		if chinese(send("Accept-Language", "en-GB")) {
			t.Fatal("the request's language was not used")
		}
		// The person's own comes before both.
		c.do("PATCH", "/api/account", map[string]any{"lang": "zh-TW"}).want(t, 200, "")
		if !chinese(send("Accept-Language", "en")) {
			t.Fatal("zh-TW reads the texts of zh-CN")
		}
		c.do("PATCH", "/api/account", map[string]any{"lang": "en-GB"}).want(t, 200, "")
		if chinese(send("Accept-Language", "zh-CN")) {
			t.Fatal("en-GB reads the texts of en-US")
		}
	})
}

// language.default is one registry tag, a layered setting that is allowed or
// locked (a language has no order), and the session reports the one in effect.
func TestTheDefaultLanguageSettingAndTheSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDomFx(t, a)
		anon := a.newClient("")
		want := func(c *client, tag string) {
			t.Helper()
			if got := c.do("GET", "/api/session", nil).want(t, 200, "").body["defaultLanguage"]; got != tag {
				t.Fatalf("defaultLanguage is %v, want %s", got, tag)
			}
		}
		want(anon, "en-US")
		want(f.root, "en-US")
		for _, bad := range []any{"fr", "zh", "", 7, nil} {
			f.root.putSetting("language.default", bad).want(t, 400, "invalid")
		}
		f.root.putSetting("language.default", "en-GB").want(t, 200, "")
		want(anon, "en-GB")
		want(f.admB, "en-GB")
		// An organisation sets its own for its people.
		path := "/api/admin/tenants/" + f.tenB + "/settings/language.default"
		f.admB.do("PUT", path, map[string]any{"value": "zh-CN"}).want(t, 200, "")
		want(f.admB, "zh-CN")
		want(f.admC, "en-GB")
		want(f.root, "en-GB")
		// A language has no order: only allow and lock.
		for _, mode := range []string{"restrict", "tighten"} {
			f.root.do("PUT", "/api/admin/settings/language.default", map[string]any{"value": "en-US", "lower": map[string]any{"mode": mode}}).want(t, 400, "invalid")
		}
		f.root.do("PUT", "/api/admin/settings/language.default", map[string]any{"value": "en-US", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		want(f.admB, "en-US")
		f.admC.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/language.default", map[string]any{"value": "zh-CN"}).want(t, 409, "setting_locked")
	})
}
