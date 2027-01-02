package api_test

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

// Re-verification for high-risk actions (docs/design/step-up.md): a session is fresh for ten minutes from its
// sign-in or its last re-verification, by any one of a passkey, the password, a code mailed to a verified address
// (or, for someone with none of these, signing in again).

// highRisk is the pinned list of routes that ask for a fresh session. A route joins it on purpose: the test below
// fails until it is added here, and then until a test shows that a stale session is refused on it.
var highRisk = map[string]string{
	"POST /api/account/password":                                         "always",
	"POST /api/admin/tenant/scim/tokens":                                 "always",
	"PUT /api/admin/mail":                                                "always",
	"PUT /api/admin/push":                                                "always",
	"POST /api/admin/providers":                                          "always",
	"PUT /api/admin/providers/{id}":                                      "always",
	"PATCH /api/admin/providers/{id}":                                    "always",
	"DELETE /api/admin/providers/{id}":                                   "always",
	"POST /api/admin/providers/{id}/manifest":                            "always",
	"POST /api/admin/providers/{id}/manifest/retry":                      "always",
	"POST /api/admin/providers/{id}/saml/rotate":                         "always",
	"DELETE /api/admin/providers/{id}/saml/rotate":                       "always",
	"POST /api/admin/providers/{id}/saml/rotate/finish":                  "always",
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":        "always",
	"DELETE /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":      "always",
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate/finish": "always",
	"PUT /api/admin/security":                                            "always",
	"POST /api/admin/tenants/{tenant}/providers":                         "always",
	"PATCH /api/admin/tenants/{tenant}/providers/{id}":                   "always",
	// An organisation's custom roles: making, changing, deleting and giving one.
	"POST /api/admin/tenants/{tenant}/roles":                                 "always",
	"PATCH /api/admin/tenants/{tenant}/roles/{id}":                           "always",
	"DELETE /api/admin/tenants/{tenant}/roles/{id}":                          "always",
	"PUT /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}":    "always",
	"DELETE /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": "always",
	"POST /api/account/passkeys/begin":                                       "always",
	"POST /api/account/passkeys/finish":                                      "always",
	"DELETE /api/account/passkeys/{id}":                                      "always",
	"POST /api/account/emails":                                               "always",
	"POST /api/account/emails/primary":                                       "always",
	"DELETE /api/account/emails/{email}":                                     "always",
	"POST /api/account/tokens":                                               "always",
	"POST /api/account/export":                                               "always",
	"POST /api/account/deletion":                                             "always",
	"POST /api/admin/exports":                                                "always",
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency":                 "always",
	"DELETE /api/admin/tenants/{tenant}/providers/{id}":                      "always",
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}":                    "always",
	"PATCH /api/account":                                                     "the request changes the primary address",
	"POST /api/account/links/{provider}/start":                               "the purpose is signin",
	"DELETE /api/account/links/{id}":                                         "the link is a sign-in",
	"POST /api/oauth/consent":                                                "the request approves",
	"POST /api/users/{id}/password":                                          "a site administrator sets a temporary password",
	"POST /api/users/{id}/password-reset":                                    "a site administrator mails a reset link",
	"DELETE /api/users/{id}/passkeys/{passkey}":                              "a site administrator deletes a passkey",
	"DELETE /api/users/{id}":                                                 "a site administrator deletes an account",
	"PATCH /api/users/{id}":                                                  "a site administrator changes how the person signs in: the username, the role, the address or its verification, the passkey rule, the state or the site administration",
	"PUT /api/admin/tenants/{tenant}/settings/{key}":                         "the key is a rule of signing in or of who may join (signin.*, registration.*), or lets people without an account edit pages (sharing.guestEdit, but for turning it off)",
	"PUT /api/admin/settings/{key}":                                          "the key is a rule of signing in or of who may join (signin.*, registration.*), or lets people without an account edit pages (sharing.guestEdit, but for turning it off)",
	"DELETE /api/users/{id}/sessions":                                        "a site administrator ends the person's sessions",
	"DELETE /api/users/{id}/sessions/{session}":                              "a site administrator ends a session of the person",
	"DELETE /api/users/{id}/links/{link}":                                    "a site administrator removes a linked sign-in",
	"POST /api/admin/users":                                                  "an administrator makes an account (its link sets the password and proves the address)",
	"POST /api/invites":                                                      "the invitation makes an administrator, of the organisation or of the site",
	"POST /api/admin/members/batch":                                          "a row invites an administrator",
	"PATCH /api/admin/tenants/{tenant}/members/{id}":                         "the member becomes an active administrator",
	"POST /api/admin/offline-copies/remove":                                  "what a device has not sent yet is lost with the copy",
	"POST /api/admin/bulk":                                                   "the confirmed action's single twin asks (bulkTwins)",
	"DELETE /api/admin/guests/held":                                          "always",
	"POST /api/admin/announcements/{id}/send":                                "always",
	"POST /api/admin/announcements/{id}/mail/resume":                         "always",
	"POST /api/admin/announcements/{id}/mail/retry":                          "always",
}

func TestHighRiskRoutesArePinned(t *testing.T) {
	t.Parallel()
	got := map[string]string{}
	for _, rt := range api.Routes() {
		if rt.StepUp != "" {
			got[rt.Method+" "+rt.Pattern] = rt.StepUp
		}
	}
	for k, v := range highRisk {
		if got[k] != v {
			t.Errorf("%s: the server asks %q, the pinned list says %q", k, got[k], v)
		}
	}
	for k, v := range got {
		if _, ok := highRisk[k]; !ok {
			t.Errorf("%s (%s) asks for a fresh session but is not in the pinned list: add it on purpose", k, v)
		}
	}
	// None is public.
	for _, rt := range api.Routes() {
		if rt.StepUp != "" && rt.Public {
			t.Errorf("%s %s: a high-risk route is public", rt.Method, rt.Pattern)
		}
	}
}

// tokBody is a request to make a token, for the client's personal space.
func tokBody(c *client, name string) map[string]any {
	return map[string]any{"name": name, "access": "read", "spaces": []string{c.personalSpace()}}
}

// stale makes every session older than the window.
func stale(a *acc) { a.clock.Advance(11 * time.Minute) }

func wantReverify(t *testing.T, r result) {
	t.Helper()
	r.want(t, 403, "reverify_required")
	if ms, _ := r.body["methods"].([]any); len(ms) == 0 {
		t.Fatalf("reverify_required without the methods: %s", r.raw)
	}
}

// The account's own routes of the list: a stale session is refused on each, with the methods the person has; a
// session that verified again is not.
func TestAStaleSessionIsRefusedOnEveryHighRiskAccountRoute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		rootID := mustUserID(t, a, "root")
		type req struct {
			method, path string
			body         any
		}
		always := []req{
			{"POST", "/api/account/password", map[string]any{"new": "another long password"}},
			{"POST", "/api/account/passkeys/begin", map[string]any{}},
			{"POST", "/api/account/passkeys/finish?ceremony=x", "{}"},
			{"DELETE", "/api/account/passkeys/nope", nil},
			{"POST", "/api/account/emails", map[string]any{"email": "second@example.test"}},
			{"POST", "/api/account/emails/primary", map[string]any{"email": "second@example.test"}},
			{"DELETE", "/api/account/emails/second@example.test", nil},
			{"POST", "/api/account/tokens", tokBody(tang, "t")},
			// Under a condition the handler sees.
			{"PATCH", "/api/account", map[string]any{"email": "new@example.test"}},
			{"POST", "/api/account/links/some/start", map[string]any{"purpose": "signin"}},
		}
		admin := []req{
			{"POST", "/api/users/" + id + "/password", map[string]any{"password": "a temporary one"}},
			{"POST", "/api/users/" + id + "/password-reset", map[string]any{}},
			{"DELETE", "/api/users/" + id + "/passkeys/nope", nil},
			{"PATCH", "/api/users/" + id, map[string]any{"disabled": true}},
			{"DELETE", "/api/users/" + id, map[string]any{}},
			// Whatever changes how the person signs in or is reached, on another account or one's own.
			{"PATCH", "/api/users/" + id, map[string]any{"email": "elsewhere@example.test", "emailVerified": true}},
			{"PATCH", "/api/users/" + rootID, map[string]any{"email": "evil@example.test", "emailVerified": true}},
			{"PATCH", "/api/users/" + id, map[string]any{"email": "elsewhere@example.test"}},
			{"PATCH", "/api/users/" + id, map[string]any{"emailVerified": true}},
			{"PATCH", "/api/users/" + id, map[string]any{"siteAdmin": true}},
			{"PATCH", "/api/users/" + id, map[string]any{"passkeyRequired": true}},
			{"PATCH", "/api/users/" + id, map[string]any{"disabled": false}},
			{"PATCH", "/api/users/" + id, map[string]any{"role": "admin"}},
			{"PATCH", "/api/users/" + id, map[string]any{"username": "tang2"}},
			{"DELETE", "/api/users/" + id + "/sessions", nil},
			{"DELETE", "/api/users/" + id + "/sessions/nope", nil},
			{"DELETE", "/api/users/" + id + "/links/nope", nil},
			{"POST", "/api/admin/users", map[string]any{"username": "newcomer", "email": "newcomer@example.test"}},
			{"POST", "/api/invites", map[string]any{"role": "admin"}},
			{"POST", "/api/invites", map[string]any{"role": "member", "siteAdmin": true}},
			{"POST", "/api/admin/members/batch", map[string]any{"rows": []any{map[string]any{"user": "boss@example.test", "role": "admin"}}}},
		}
		stale(a)
		for _, r := range always {
			wantReverify(t, tang.do(r.method, r.path, r.body))
		}
		for _, r := range admin {
			wantReverify(t, root.do(r.method, r.path, r.body))
		}
		// What is not high-risk is not asked: reading, renaming, a change of name.
		tang.do("GET", "/api/account", nil).want(t, 200, "")
		tang.do("PATCH", "/api/account", map[string]any{"name": "Tang"}).want(t, 200, "")
		tang.do("PATCH", "/api/account", map[string]any{"email": ""}).want(t, 200, "") // no address to change: not a change of it
		root.do("PATCH", "/api/users/"+id, map[string]any{"name": "Tang T"}).want(t, 200, "")
		root.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		root.do("POST", "/api/admin/members/batch", map[string]any{"rows": []any{map[string]any{"user": "helper@example.test", "role": "member"}}}).want(t, 200, "")
		root.do("POST", "/api/admin/members/batch", map[string]any{"dryRun": true, "rows": []any{map[string]any{"user": "boss@example.test", "role": "admin"}}}).want(t, 200, "")
		// A tenant administrator is not asked: they are refused before.
		tang.do("POST", "/api/users/"+id+"/password", map[string]any{"password": "a temporary one"}).want(t, 403, "forbidden")

		// After the password, the same requests go on (a wrong body is the handler's own answer).
		tang.reverify(t)
		tang.do("DELETE", "/api/account/passkeys/nope", nil).want(t, 404, "not_found")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		root.reverify(t)
		root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": true}).want(t, 200, "")
	})
}

func TestAFreshSessionLastsTenMinutesAndDoesNotSlide(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		fresh := func() result { return tang.do("GET", "/api/session/reverify", nil).want(t, 200, "") }
		// A sign-in counts for ten minutes, however much the session is used in them.
		if r := fresh(); r.body["fresh"] != true || r.body["method"] != "signin" || r.body["windowSeconds"] != float64(600) {
			t.Fatal(r.raw)
		}
		a.clock.Advance(9 * time.Minute)
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		a.clock.Advance(90 * time.Second)
		if r := fresh(); r.body["fresh"] != false || r.body["until"] == nil {
			t.Fatalf("using a session slid the window: %s", r.raw)
		}
		wantReverify(t, tang.do("POST", "/api/account/tokens", tokBody(tang, "t2")))
		// A re-verification starts a window of its own, from the moment it was made.
		tang.reverify(t)
		r := fresh()
		if r.body["fresh"] != true || r.body["method"] != "password" {
			t.Fatal(r.raw)
		}
		a.clock.Advance(9*time.Minute + 59*time.Second)
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t3")).want(t, 201, "")
		a.clock.Advance(2 * time.Second)
		wantReverify(t, tang.do("POST", "/api/account/tokens", tokBody(tang, "t4")))
		// It is audited, with its method.
		root := a.newClient("")
		root.do("POST", "/api/login", good("root")).want(t, 200, "")
		rows := auditKinds(t, root, "reverified")
		if len(rows) != 1 || rows[0].(map[string]any)["detail"].(map[string]any)["method"] != "password" {
			t.Fatalf("%v", rows)
		}
	})
}

func TestAnotherSessionOfTheSamePersonIsNotFresh(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		one := a.addUser("tang", pw, "member")
		stale(a)
		two := a.newClient("")
		two.do("POST", "/api/login", good("tang")).want(t, 200, "") // a new sign-in: fresh in itself
		wantReverify(t, one.do("POST", "/api/account/tokens", tokBody(one, "t")))
		two.do("POST", "/api/account/tokens", tokBody(one, "t")).want(t, 201, "")
		// Verifying the first session does not make a third fresh, nor does it need the second.
		one.reverify(t)
		one.do("POST", "/api/account/tokens", tokBody(one, "t2")).want(t, 201, "")
		stale(a)
		wantReverify(t, two.do("POST", "/api/account/tokens", tokBody(one, "t3")))
		// Signing out ends it: nothing is left to be fresh.
		one.do("POST", "/api/logout", nil).want(t, 204, "")
		one.do("GET", "/api/session/reverify", nil).want(t, 401, "")
	})
}

func TestAWrongPasswordIsCountedAndLocksLikeASignIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		stale(a)
		for range 20 {
			r := tang.do("POST", "/api/session/reverify/password", map[string]any{"password": "not the password"})
			if r.code == 429 {
				// The account is locked, and the right password is refused too, until the lock ends: as at sign-in.
				tang.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 429, "rate_limited")
				wantReverify(t, tang.do("POST", "/api/account/tokens", tokBody(tang, "t")))
				a.newClient("").do("POST", "/api/login", good("tang")).want(t, 429, "rate_limited")
				return
			}
			r.want(t, 403, "reverify_failed")
		}
		t.Fatal("twenty wrong passwords did not lock")
	})
}

func TestAnAccountWithoutAPasswordIsToldSo(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	idp.addUser("sso", testidp.Claims{"sub": "s1", "preferred_username": "sso", "email": "sso@example.test", "email_verified": true, "name": "Sso"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", idp.providerBody("one", nil)).want(t, 201, "")
		a.setSetting(t, "registration.mode", "open")
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "one", "sso", nil); loc != "/" {
			t.Fatal(loc)
		}
		c.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 409, "no_password")
	})
}

// A person whose only way in is a provider is never shut out of their own account's actions: the methods say to
// sign in again through it, and a fresh sign-in makes the session fresh.
func TestAPersonWhoOnlySignsInThroughAProviderCanStillAct(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	idp.addUser("sso", testidp.Claims{"sub": "s1", "preferred_username": "sso", "email": "sso@example.test", "email_verified": true, "name": "Sso"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", idp.providerBody("one", map[string]any{"icon": "preset:microsoft"})).want(t, 201, "")
		a.setSetting(t, "registration.mode", "open")
		c := a.newClient("")
		idp.signIn2(t, c, "one", "sso", nil)
		c.do("GET", "/api/account", nil).want(t, 200, "")
		stale(a)
		r := c.do("POST", "/api/account/tokens", tokBody(c, "t"))
		wantReverify(t, r)
		if ms := r.body["methods"].([]any); len(ms) != 1 || ms[0] != "signin" {
			t.Fatalf("%s", r.raw)
		}
		so := r.body["signin"].([]any)
		if len(so) != 1 || so[0].(map[string]any)["slug"] != "one" || so[0].(map[string]any)["icon"] != "preset:microsoft" || so[0].(map[string]any)["start"] != "/api/auth/oidc/one/start" {
			t.Fatalf("%s", r.raw)
		}
		v := c.do("GET", "/api/session/reverify", nil).want(t, 200, "")
		if v.body["fresh"] != false || len(v.body["methods"].([]any)) != 1 {
			t.Fatal(v.raw)
		}
		// Signing in again through it is a fresh sign-in: the action goes on.
		again := a.newClient("")
		idp.signIn2(t, again, "one", "sso", nil)
		again.do("POST", "/api/account/tokens", tokBody(again, "t")).want(t, 201, "")
	})
}

// --- the mailed code -------------------------------------------------------------------

var sixDigits = regexp.MustCompile(`\b(\d{6})\b`)

func codeOf(t *testing.T, m mailtest.Message) string {
	t.Helper()
	c := sixDigits.FindString(m.Subject)
	if c == "" {
		t.Fatalf("no code in %q", m.Subject)
	}
	return c
}

// verified gives the client an address it holds verified, through the real link.
func verified(t *testing.T, srv *mailtest.Server, c *client, addr string) {
	t.Helper()
	before := len(srv.Messages())
	c.unproved(addr)
	c.do("POST", "/api/account/email/verify", map[string]any{}).want(t, 202, "")
	tok := verifyLinkTo(t, srv, before, addr)
	c.a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
}

// verifyLinkTo waits for the link that proves addr, in a message taken after the first before, and returns its
// token. The queue delivers after the request is answered, so the message at a position can be another one still on
// its way from an earlier request (a notice, or another address's link): the link is found by its address and its
// purpose, never by where it lands.
func verifyLinkTo(t *testing.T, srv *mailtest.Server, before int, addr string) string {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, m := range srv.Messages()[before:] {
			if m.To == addr && strings.Contains(m.Text, "/verify-email#") {
				return m.Token(t)
			}
		}
	}
	t.Fatalf("no link to verify %s was mailed", addr)
	return ""
}

func TestAMailedCodeVerifiesTheSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		// No verified address: no code to send, and the methods do not offer one.
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 409, "no_verified_email")
		if ms := tang.do("GET", "/api/session/reverify", nil).want(t, 200, "").body["methods"].([]any); len(ms) != 1 || ms[0] != "password" {
			t.Fatalf("%v", ms)
		}
		verified(t, srv, tang, "tang@example.test")
		stale(a)
		v := tang.do("GET", "/api/session/reverify", nil).want(t, 200, "")
		if ms := v.body["methods"].([]any); len(ms) != 2 || ms[0] != "password" || ms[1] != "email" || v.body["addresses"].([]any)[0] != "tang@example.test" {
			t.Fatal(v.raw)
		}
		base := len(srv.Messages())
		b := tang.do("POST", "/api/session/reverify/email/begin", map[string]any{"lang": "zh-Hans"}).want(t, 202, "")
		if b.body["address"] != "tang@example.test" || b.body["expires"] == nil {
			t.Fatal(b.raw)
		}
		m := srv.Wait(base + 1)[base]
		code := codeOf(t, m)
		if m.To != "tang@example.test" || !strings.Contains(m.Subject, "验证码") || !strings.Contains(m.Text, code) {
			t.Fatalf("%+v", m)
		}
		// A wrong code is refused and counted; the right one works once.
		wantWrong := "000000"
		if code == wantWrong {
			wantWrong = "000001"
		}
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": wantWrong}).want(t, 403, "reverify_failed")
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": "12"}).want(t, 403, "reverify_failed")
		wantReverify(t, tang.do("POST", "/api/account/tokens", tokBody(tang, "t")))
		r := tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code}).want(t, 200, "")
		if r.body["fresh"] != true || r.body["method"] != "email" {
			t.Fatal(r.raw)
		}
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		// The code is used up.
		stale(a)
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code}).want(t, 403, "reverify_failed")
	})
}

func TestAMailedCodeEndsAfterFiveWrongTriesAndTenMinutes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		stale(a)
		base := len(srv.Messages())
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
		code := codeOf(t, srv.Wait(base + 1)[base])
		bad := "999999"
		if code == bad {
			bad = "999998"
		}
		for range 5 {
			tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": bad}).want(t, 403, "reverify_failed")
		}
		// The fifth wrong try ended the code: the right one does not work now.
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code}).want(t, 403, "reverify_failed")
		// A new code replaces whatever was live (one live code per session), and works ten minutes at most.
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
		second := codeOf(t, srv.Wait(base + 2)[base+1])
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
		third := codeOf(t, srv.Wait(base + 3)[base+2])
		if second != third {
			tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": second}).want(t, 403, "reverify_failed")
		}
		a.clock.Advance(10*time.Minute + time.Second)
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": third}).want(t, 403, "reverify_failed")
	})
}

func TestAtMostFiveCodesAreMailedAnHourToAnAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		base := len(srv.Messages())
		for i := range 5 {
			tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
			// The attempts of a session are capped too: spread them over the minutes.
			a.clock.Advance(time.Minute)
			_ = i
		}
		r := tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		if n := len(srv.Wait(base + 5)); n != base+5 {
			t.Fatalf("%d messages", n-base)
		}
		// Another account has its own five.
		other := a.addUser("pat", pw, "member")
		verified(t, srv, other, "pat@example.test")
		other.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
	})
}

func TestACodeIsNeverSentToAnUnverifiedOrAnotherAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		// A second address, added but not confirmed; and someone else's address.
		tang.do("POST", "/api/account/emails", map[string]any{"email": "later@example.test"}).want(t, 202, "")
		pat := a.addUser("pat", pw, "member")
		verified(t, srv, pat, "pat@example.test")
		srv.Quiet(300 * time.Millisecond)
		base := len(srv.Messages())
		for _, addr := range []string{"later@example.test", "pat@example.test", "nobody@example.test"} {
			r := tang.do("POST", "/api/session/reverify/email/begin", map[string]any{"address": addr}).want(t, 404, "not_found")
			_ = r
		}
		if n := srv.Quiet(300 * time.Millisecond); n != base {
			t.Fatalf("%d messages were sent", n-base)
		}
		// The primary is the default, and the named verified address works.
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{"address": "TANG@example.test"}).want(t, 202, "")
		srv.Wait(base + 1)
	})
}

// A stolen session of a site administrator that is not fresh cannot give its own account an address and verify
// itself with a code mailed there: the patch that would give and mark the address asks first.
func TestAStaleAdministratorCannotGiveThemselvesAnAddressToVerifyWith(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		rootID := mustUserID(t, a, "root")
		stale(a)
		wantReverify(t, root.do("PATCH", "/api/users/"+rootID, map[string]any{"email": "evil@example.test", "emailVerified": true}))
		wantReverify(t, root.do("PATCH", "/api/users/"+rootID, map[string]any{"email": "evil@example.test", "emailMode": "mark"}))
		root.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 409, "no_verified_email")
		wantReverify(t, root.do("POST", "/api/account/password", map[string]any{"new": "a password of the thief"}))
		// Nor another person's: their address stays theirs, so the public reset goes nowhere else.
		a.addUser("tang", pw, "member")
		tangID := mustUserID(t, a, "tang")
		stale(a)
		wantReverify(t, root.do("PATCH", "/api/users/"+tangID, map[string]any{"email": "evil@example.test", "emailVerified": true}))
		if u := root.do("GET", "/api/users/"+tangID, nil).want(t, 200, "").user(); u["email"] != "" {
			t.Fatalf("the address changed: %v", u)
		}
	})
}

// An address that came to the account after a session stopped being fresh is no target of a code for that session,
// even once its own link verified it: only an address the account had while the session was fresh is.
func TestAnAddressAddedAfterTheSessionWentStaleIsNoCodeTargetForIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		stale(a)
		// Another session of the person, fresh, adds a second address, which its own link proves.
		other := a.newClient("")
		other.do("POST", "/api/login", good("tang")).want(t, 200, "")
		before := len(srv.Messages())
		other.do("POST", "/api/account/emails", map[string]any{"email": "later@example.test"}).want(t, 202, "")
		tok := verifyLinkTo(t, srv, before, "later@example.test")
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		// The stale session is offered, and is mailed to, only the address it had while fresh.
		v := tang.do("GET", "/api/session/reverify", nil).want(t, 200, "")
		if l := v.body["addresses"].([]any); len(l) != 1 || l[0] != "tang@example.test" {
			t.Fatal(v.raw)
		}
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{"address": "later@example.test"}).want(t, 404, "not_found")
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
		// The session that was fresh when it came may use it.
		other.do("POST", "/api/session/reverify/email/begin", map[string]any{"address": "later@example.test"}).want(t, 202, "")
	})
}

func TestMailOffMeansNoCodeButNoHarm(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 409, "mail_not_configured")
		if ms := tang.do("GET", "/api/session/reverify", nil).want(t, 200, "").body["methods"].([]any); len(ms) != 1 || ms[0] != "password" {
			t.Fatalf("%v", ms)
		}
		// The action goes on without a notice when mail is off.
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
	})
}

// --- the passkey ------------------------------------------------------------------------

func (c *client) reverifyWith(t *testing.T, v *vkey) result {
	t.Helper()
	return c.reverifyPasskey(t, v, map[string]any{})
}

func (c *client) reverifyPasskey(t *testing.T, v *vkey, begin map[string]any) result {
	t.Helper()
	r := c.do("POST", "/api/session/reverify/passkey/begin", begin).want(t, 200, "")
	opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, r))
	if err != nil {
		t.Fatal(err)
	}
	body := virtualwebauthn.CreateAssertionResponse(v.rp, v.auth, v.cred, *opts)
	return c.do("POST", "/api/session/reverify/passkey/finish?ceremony="+url.QueryEscape(r.body["ceremony"].(string)), body)
}

func TestAPasskeyVerifiesTheSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		key := newVKey(mustUserID(t, a, "tang"))
		tang.register(t, key, "key").want(t, 201, "")
		stale(a)
		v := tang.do("GET", "/api/session/reverify", nil).want(t, 200, "")
		if ms := v.body["methods"].([]any); ms[0] != "passkey" || ms[1] != "password" {
			t.Fatalf("the passkey is not offered first: %s", v.raw)
		}
		wantReverify(t, tang.do("POST", "/api/account/tokens", tokBody(tang, "t")))
		r := tang.reverifyWith(t, key).want(t, 200, "")
		if r.body["fresh"] != true || r.body["method"] != "passkey" {
			t.Fatal(r.raw)
		}
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		// Another person's key does not.
		stale(a)
		other := newVKey(mustUserID(t, a, "tang"))
		other.auth.AddCredential(key.cred)
		tang.reverifyWith(t, newVKey("someone-else")).want(t, 403, "reverify_failed")
	})
}

// A passkey added in a session that presented none (beside another) never counts, as for any presentation (PR 6).
func TestAPasskeyAddedWithoutPresentingAnotherDoesNotVerify(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		first := newVKey(id)
		tang.register(t, first, "first").want(t, 201, "")
		// A new password session (nothing presented in it) adds a second key: it is marked unpresented.
		stolen := a.newClient("")
		stolen.do("POST", "/api/login", good("tang")).want(t, 200, "")
		second := newVKey(id)
		stolen.register(t, second, "second").want(t, 201, "")
		stale(a)
		// The key it added does not answer: the ceremony offers only the first.
		r := stolen.do("POST", "/api/session/reverify/passkey/begin", map[string]any{}).want(t, 200, "")
		opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, r))
		if err != nil {
			t.Fatal(err)
		}
		body := virtualwebauthn.CreateAssertionResponse(second.rp, second.auth, second.cred, *opts)
		stolen.do("POST", "/api/session/reverify/passkey/finish?ceremony="+url.QueryEscape(r.body["ceremony"].(string)), body).want(t, 409, "passkey_not_presentable")
		wantReverify(t, stolen.do("POST", "/api/account/tokens", tokBody(tang, "t")))
		// The first key (presented before) does, and presenting it makes the second one count in this session.
		stolen.reverifyWith(t, first).want(t, 200, "")
		stolen.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
	})
}

// --- credentials and scoped sessions ------------------------------------------------------

func TestACredentialCannotVerifyAndReachesNoHighRiskRoute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		r := tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + r.body["secret"].(string)
		for _, rt := range []struct{ m, p string }{
			{"GET", "/api/session/reverify"}, {"POST", "/api/session/reverify/password"},
			{"POST", "/api/account/tokens"}, {"POST", "/api/account/password"}, {"DELETE", "/api/account/passkeys/x"}, {"POST", "/api/account/emails"},
		} {
			tok.do(rt.m, rt.p, map[string]any{"password": pw, "name": "x", "access": "read"}).want(t, 403, "token_scope")
		}
	})
}

// --- the code is hashed ------------------------------------------------------------------

func TestAnEmailCodeIsNotStoredAnywhereInTheClear(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		base := len(srv.Messages())
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
		code := codeOf(t, srv.Wait(base + 1)[base])
		for _, q := range []string{`SELECT COUNT(*) FROM sessions WHERE proofs LIKE ?`, `SELECT COUNT(*) FROM email_tokens WHERE hash LIKE ?`} {
			if n := rowCount(t, a, q, "%"+code+"%"); n != 0 {
				t.Fatalf("the code is in the database: %s", q)
			}
		}
	})
}

// A bulk action asks as its single twin does: a stale administrator refused on disabling one account is refused on
// disabling it through a confirmation and a bulk job too, and the confirmation is kept for when they verified.
func TestABulkActionAsksAsItsSingleTwinDoes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		space := tang.do("POST", "/api/spaces", map[string]any{"name": "One"}).want(t, 201, "").body["id"].(string)
		stale(a)
		wantReverify(t, root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": true}))
		toks := map[string]string{}
		for _, action := range []string{"disable_users", "enable_users", "delete_users"} {
			toks[action] = root.do("POST", "/api/admin/confirm", map[string]any{"action": action, "users": []string{id}}).want(t, 200, "").body["confirm"].(string)
			wantReverify(t, root.do("POST", "/api/admin/bulk", map[string]any{"confirm": toks[action]}))
		}
		if u := root.do("GET", "/api/users/"+id, nil).want(t, 200, "").user(); u["disabled"] != false {
			t.Fatalf("disabled by a stale bulk action: %v", u)
		}
		// What its twin does not ask, the bulk action does not either.
		tok := root.do("POST", "/api/admin/confirm", map[string]any{"action": "disable_spaces", "spaces": []string{space}}).want(t, 200, "").body["confirm"].(string)
		waitJob(t, root, root.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		// Once verified, the same confirmation goes on: the refusal did not spend it.
		root.reverify(t)
		j := waitJob(t, root, root.do("POST", "/api/admin/bulk", map[string]any{"confirm": toks["disable_users"]}).want(t, 202, "").body["job"].(map[string]any)["id"].(string))
		if j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		if u := root.do("GET", "/api/users/"+id, nil).want(t, 200, "").user(); u["disabled"] != true {
			t.Fatalf("not disabled: %v", u)
		}
	})
}

// Anyone can lock an account's password sign-in by typing wrong passwords; that lock holds the password way to
// verify again (it shares the sign-in's counts), never the passkey or the mailed code, so the owner is not shut out of
// their own account's actions. Wrong codes are the code's own: they do not lock the sign-in either.
func TestASignInLockDoesNotStopTheOwnerVerifyingByPasskeyOrCode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("signin.lockout.enabled", true).want(t, 200, "")
		root.putSetting("signin.lockout.minutes", 60).want(t, 200, "")
		root.putSetting("signin.lockout.scope", "account").want(t, 200, "")
		root.putSetting("signin.maxFailures", 3).want(t, 200, "")
		tang := a.addUser("tang", pw, "member")
		key := newVKey(mustUserID(t, a, "tang"))
		tang.register(t, key, "key").want(t, 201, "")
		verified(t, srv, tang, "tang@example.test")
		nextCode := func() string {
			t.Helper()
			base := len(srv.Messages())
			tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
			// The notices of what was done before may come in between: the code is the message with one.
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				for _, m := range srv.Messages()[base:] {
					if c := sixDigits.FindString(m.Subject); c != "" {
						return c
					}
				}
			}
			t.Fatal("no code was mailed")
			return ""
		}
		code := nextCode()
		bad := "000000"
		if code == bad {
			bad = "000001"
		}
		for range 4 {
			tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": bad}).want(t, 403, "reverify_failed")
		}
		a.newClient("203.0.113.8").do("POST", "/api/login", good("tang")).want(t, 200, "")

		for range 3 {
			a.newClient("203.0.113.9").do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "not the password"})
		}
		a.newClient("203.0.113.8").do("POST", "/api/login", good("tang")).want(t, 429, "rate_limited")
		stale(a)
		tang.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 429, "rate_limited")
		tang.reverifyWith(t, key).want(t, 200, "")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		stale(a)
		code = nextCode()
		tang.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code}).want(t, 200, "")
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t2")).want(t, 201, "")
	})
}

// A code that could not be mailed (the queue refused it: 503) is not one of the account's five an hour.
func TestACodeThatCouldNotBeMailedIsNotCounted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		auth.FailMail(a.auth, func(kind string) error {
			if kind == mail.KindReverifyCode {
				return mail.ErrQueueFull
			}
			return nil
		})
		for range 5 {
			tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 503, "unavailable")
			a.clock.Advance(time.Minute)
		}
		auth.FailMail(a.auth, nil)
		for range 5 {
			tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 202, "")
			a.clock.Advance(time.Minute)
		}
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{}).want(t, 429, "rate_limited")
	})
}
