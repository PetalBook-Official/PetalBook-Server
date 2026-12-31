package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Signing in with a mailed code (docs/api.md, "Signing in with a mailed code").

func codeBegin(c *client, email string) result {
	return c.do("POST", "/api/auth/email/begin", map[string]any{"email": email, "lang": "en"})
}

func codeFinish(c *client, email, code string) result {
	return c.do("POST", "/api/auth/email/finish", map[string]any{"email": email, "code": code})
}

// otherCode is a six-digit code that is not code.
func otherCode(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

// mailedCode waits for the work after the answer and returns the code of the
// last message to addr, which must be the n-th message to it.
func mailedCode(t *testing.T, a *acc, srv *mailtest.Server, addr string, n int) string {
	t.Helper()
	a.auth.WaitAfterAnswer()
	for end := time.Now().Add(5 * time.Second); countTo(srv, addr) < n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d messages to %s, want %d", countTo(srv, addr), addr, n)
		}
	}
	return codeOf(t, lastTo(t, srv, addr))
}

// The answer to a request for a code is the same, to the byte, for an address
// an account holds verified, one nobody has, one an account holds unverified,
// and a disabled account's; only the account's verified address gets a code.
func TestAnEmailCodeRequestAnswersTheSameWhateverTheAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting(settings.AccountsDisabledData, false).want(t, 200, "")
		verifiedUser(t, a, "tang", "tang@example.test")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "pat", Role: "member", Password: pw, Email: "pat@example.test"}); err != nil {
			t.Fatal(err)
		}
		verifiedUser(t, a, "gone", "gone@example.test")
		root.do("PATCH", "/api/users/"+mustUserID(t, a, "gone"), map[string]any{"disabled": true}).want(t, 200, "")
		if p := a.newClient("").do("GET", "/api/auth/providers", nil).want(t, 200, "").body; p["emailCode"] != true {
			t.Fatal(p)
		}
		var first string
		for i, addr := range []string{"tang@example.test", "nobody@example.test", "pat@example.test", "gone@example.test"} {
			r := codeBegin(a.newClient("203.0.113."+string(rune('1'+i))), addr).want(t, 202, "")
			if r.body["sent"] != true || r.body["resendAfter"] != float64(60) || r.body["expires"] == nil {
				t.Fatal(r.raw)
			}
			if first == "" {
				first = r.raw
			} else if r.raw != first {
				t.Fatalf("the answer tells: %s / %s", first, r.raw)
			}
		}
		a.auth.WaitAfterAnswer()
		code := mailedCode(t, a, srv, "tang@example.test", 1)
		settle()
		for _, addr := range []string{"nobody@example.test", "pat@example.test", "gone@example.test"} {
			if n := countTo(srv, addr); n != 0 {
				t.Fatalf("%d messages to %s", n, addr)
			}
		}
		m := lastTo(t, srv, "tang@example.test")
		if !strings.Contains(m.Subject, code) || !strings.Contains(m.Text, "203.0.113.1") || !strings.Contains(m.Text, "UTC") || !strings.Contains(m.Text, "tang") {
			t.Fatalf("%s\n%s", m.Subject, m.Text)
		}
		// A code for an address that was sent none is answered as a wrong code.
		codeFinish(a.newClient("203.0.113.20"), "nobody@example.test", code).want(t, 401, "email_code_failed")
		codeFinish(a.newClient("203.0.113.20"), "pat@example.test", code).want(t, 401, "email_code_failed")
		a.auth.FlushAudit(context.Background())
		if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'email_code_sent'`); n != 1 {
			t.Fatalf("%d sent rows", n)
		}
	})
}

// The right code signs in once; a wrong one is refused and counted, the fifth
// wrong one ends the code, a code ends after ten minutes, and a new one
// replaces the old.
func TestAnEmailCodeSignsInOnceWithinItsTriesAndTime(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		c := a.newClient("203.0.113.1")
		codeBegin(c, "Tang@Example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "tang@example.test", 1)
		// The wait between two codes of an address.
		codeBegin(a.newClient("203.0.113.2"), "tang@example.test").want(t, 429, "rate_limited")
		codeFinish(c, "tang@example.test", otherCode(code)).want(t, 401, "email_code_failed")
		codeFinish(c, "tang@example.test", "12").want(t, 401, "email_code_failed")
		r := codeFinish(c, "tang@example.test", " "+code[:3]+" "+code[3:]).want(t, 200, "")
		if r.user()["username"] != "tang" || r.body["hold"] != nil {
			t.Fatal(r.raw)
		}
		if s := c.do("GET", "/api/session", nil).want(t, 200, ""); s.user()["username"] != "tang" {
			t.Fatal(s.raw)
		}
		// Used up.
		codeFinish(a.newClient("203.0.113.3"), "tang@example.test", code).want(t, 401, "email_code_failed")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM sessions WHERE method = ?`, auth.MethodEmailCode); n != 1 {
			t.Fatalf("%d sessions", n)
		}

		// Five wrong tries end a code.
		a.clock.Advance(time.Minute)
		codeBegin(a.newClient("203.0.113.4"), "tang@example.test").want(t, 202, "")
		second := mailedCode(t, a, srv, "tang@example.test", 2)
		d := a.newClient("203.0.113.5")
		for range 5 {
			codeFinish(d, "tang@example.test", otherCode(second)).want(t, 401, "email_code_failed")
		}
		codeFinish(a.newClient("203.0.113.6"), "tang@example.test", second).want(t, 401, "email_code_failed")

		// A new code replaces the old one, and works ten minutes.
		a.clock.Advance(time.Minute)
		codeBegin(a.newClient("203.0.113.7"), "tang@example.test").want(t, 202, "")
		third := mailedCode(t, a, srv, "tang@example.test", 3)
		a.clock.Advance(10*time.Minute + time.Second)
		codeFinish(a.newClient("203.0.113.8"), "tang@example.test", third).want(t, 401, "email_code_failed")
	})
}

// Wrong codes of an address are capped over all its codes, whichever
// addresses the guesses come from.
func TestWrongEmailCodesOfAnAddressAreCapped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		codeBegin(a.newClient("203.0.113.1"), "tang@example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "tang@example.test", 1)
		for i := range 10 {
			codeFinish(a.newClient("203.0.114."+string(rune('0'+i))), "tang@example.test", "99999"+string(rune('0'+i%10))).want(t, 401, "email_code_failed")
		}
		r := codeFinish(a.newClient("203.0.115.1"), "tang@example.test", code).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
	})
}

// A mailed code is never a second factor: a person who must sign in with a
// passkey and has one is asked for it; one who has none gets the session held
// until they register one.
func TestAnEmailCodeDoesNotStandInForARequiredPasskey(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		tid := mustUserID(t, a, "tang")
		root.do("PATCH", "/api/users/"+tid, map[string]any{"passkeyRequired": true}).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "tang@example.test").want(t, 202, "")
		c := a.newClient("203.0.113.2")
		r := codeFinish(c, "tang@example.test", mailedCode(t, a, srv, "tang@example.test", 1)).want(t, 200, "")
		if r.body["hold"] != "passkey" {
			t.Fatal(r.raw)
		}
		if err := store.InsertPasskey(context.Background(), a.st.Q(), store.PasskeyRow{ID: "pk-1", UserID: tid, CredentialID: "Y3JlZA", Credential: `{"id":"Y3JlZA"}`,
			Name: "Key", RPID: "notes.example.test", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		a.clock.Advance(time.Minute)
		// One who holds a passkey is sent no code (TestNoCodeGoesToAnAccountTheCodeWouldNotSignIn), and none signs in.
		codeBegin(a.newClient("203.0.113.3"), "tang@example.test").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "tang@example.test"); n != 1 {
			t.Fatalf("%d messages, want 1", n)
		}
		codeFinish(a.newClient("203.0.113.4"), "tang@example.test", otherCode("123456")).want(t, 401, "email_code_failed")
	})
}

// A disabled account gets the restricted session where the site allows it, as
// with a password; while it does not, no code is sent at all.
func TestAnEmailCodeOfADisabledAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		root.do("PATCH", "/api/users/"+mustUserID(t, a, "tang"), map[string]any{"disabled": true}).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "tang@example.test").want(t, 202, "")
		r := codeFinish(a.newClient("203.0.113.2"), "tang@example.test", mailedCode(t, a, srv, "tang@example.test", 1)).want(t, 200, "")
		if r.body["restricted"] != true {
			t.Fatal(r.raw)
		}
		root.putSetting(settings.AccountsDisabledData, false).want(t, 200, "")
		a.clock.Advance(time.Minute)
		codeBegin(a.newClient("203.0.113.3"), "tang@example.test").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "tang@example.test"); n != 1 {
			t.Fatalf("%d messages", n)
		}
	})
}

// An address whose organisation requires its single sign-on is sent there;
// a site that requires single sign-on refuses the code of a person who is not
// an administrator, after the code.
func TestAnEmailCodeGoesToSingleSignOnWhereItIsRequired(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newSSOFx(t, a, idp)
		enableMail(t, f.root, srv)
		own := f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		f.route(t, f.admB, f.tenB, "acme.example", own)
		verifiedUser(t, a, "ann", "ann@acme.example")
		anon := a.newClient("203.0.113.1")
		codeBegin(anon, "ann@acme.example").want(t, 202, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		a.clock.Advance(time.Minute)
		// The same answer for an address with an account and one without: about the domain alone.
		with := codeBegin(a.newClient("203.0.113.2"), "ann@acme.example").want(t, 409, "sso_required")
		without := codeBegin(a.newClient("203.0.113.3"), "nobody@acme.example").want(t, 409, "sso_required")
		if with.raw != without.raw {
			t.Fatalf("%s / %s", with.raw, without.raw)
		}
		if sso, _ := with.body["sso"].(map[string]any); sso == nil || sso["slug"] != "acme-sso" {
			t.Fatal(with.raw)
		}
		// The code mailed before the rule is refused now: the domain is asked again.
		code := mailedCode(t, a, srv, "ann@acme.example", 1)
		codeFinish(a.newClient("203.0.113.4"), "ann@acme.example", code).want(t, 409, "sso_required")
	})
}

// Sign-up by a code follows the rules of registration: nothing is mailed to an
// unknown address while registration is closed or its domain is not allowed;
// where it is open the code leads to the step that names the account, which
// asks for the terms, and makes an account whose address is verified.
func TestAnEmailCodeSignsUpWhereRegistrationIsOpen(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		codeBegin(a.newClient("203.0.113.1"), "new@example.test").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "new@example.test"); n != 0 {
			t.Fatalf("registration closed: %d messages", n)
		}
		root.do("PUT", "/api/admin/settings/registration.mode", map[string]any{"value": "open"}).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/registration.domains", map[string]any{"value": []string{"allowed.test"}}).want(t, 200, "")
		a.clock.Advance(time.Minute)
		codeBegin(a.newClient("203.0.113.2"), "new@example.test").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "new@example.test"); n != 0 {
			t.Fatalf("domain not allowed: %d messages", n)
		}
		root.do("PUT", "/api/admin/settings/registration.domains", map[string]any{"value": []string{}}).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/legal.termsUrl", map[string]any{"value": "https://notes.example.test/terms"}).want(t, 200, "")
		// The two requests that mailed nothing spent the address's allowance too.
		a.clock.Advance(time.Hour)
		codeBegin(a.newClient("203.0.113.3"), "New@example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "New@example.test", 1)
		if m := lastTo(t, srv, "New@example.test"); !strings.Contains(m.Subject, "sign-up") {
			t.Fatal(m.Subject)
		}
		c := a.newClient("203.0.113.4")
		r := codeFinish(c, "New@example.test", code).want(t, 200, "")
		step, _ := r.body["signup"].(map[string]any)
		if step == nil || step["email"] != "New@example.test" || step["termsUrl"] != "https://notes.example.test/terms" || step["ticket"] == "" || r.body["user"] != nil {
			t.Fatal(r.raw)
		}
		if s := c.do("GET", "/api/session", nil).want(t, 200, ""); s.body["user"] != nil {
			t.Fatal(s.raw)
		}
		ticket := step["ticket"].(string)
		c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": ticket, "name": "New Person"}).want(t, 400, "terms_required")
		c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": ticket, "name": "new@example.test", "acceptTerms": true}).want(t, 400, "invalid")
		s := c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": ticket, "name": "New Person", "acceptTerms": true}).want(t, 201, "")
		u := s.user()
		if u["username"] != "new-person" || u["name"] != "New Person" {
			t.Fatal(s.raw)
		}
		acct := c.do("GET", "/api/account", nil).want(t, 200, "")
		if au, _ := acct.body["user"].(map[string]any); au["emailVerified"] != true || au["email"] != "New@example.test" || acct.body["hasPassword"] != false {
			t.Fatal(acct.raw)
		}
		// The ticket is used up.
		a.newClient("203.0.113.5").do("POST", "/api/auth/email/signup", map[string]any{"ticket": ticket, "acceptTerms": true}).want(t, 404, "signup_expired")
		// The next code signs in to the account made.
		a.clock.Advance(time.Minute)
		codeBegin(a.newClient("203.0.113.6"), "new@example.test").want(t, 202, "")
		next := mailedCode(t, a, srv, "New@example.test", 2)
		if m := lastTo(t, srv, "New@example.test"); !strings.Contains(m.Subject, "sign-in") {
			t.Fatal(m.Subject)
		}
		codeFinish(a.newClient("203.0.113.7"), "new@example.test", next).want(t, 200, "")
		// It has no password: a reset sets one it can use.
		a.newClient("203.0.113.8").do("POST", "/api/password/forgot", map[string]any{"login": "new@example.test"}).want(t, 202, "")
		a.auth.WaitAfterAnswer()
		m := lastTo(t, srv, "New@example.test")
		for end := time.Now().Add(5 * time.Second); !strings.Contains(m.Text, "/reset-password#"); m = lastTo(t, srv, "New@example.test") {
			if time.Now().After(end) {
				t.Fatalf("no reset link: %s", m.Text)
			}
			time.Sleep(5 * time.Millisecond)
		}
		a.newClient("203.0.113.9").do("POST", "/api/password/reset", map[string]any{"token": m.Token(t), "password": "a brand new password"}).want(t, 204, "")
		a.newClient("203.0.113.10").do("POST", "/api/login", map[string]any{"identifier": "new-person", "password": "a brand new password"}).want(t, 200, "")
	})
}

// An address an account holds unverified is no account's to sign in with: the
// code that comes is a sign-up's (registration open), and the address is taken
// from the account that had not proved it.
func TestAnUnverifiedAddressSignsInToNoAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		openRegistration(t, root, srv)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "pat", Role: "member", Password: pw, Email: "pat@example.test"}); err != nil {
			t.Fatal(err)
		}
		codeBegin(a.newClient("203.0.113.1"), "pat@example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "pat@example.test", 1)
		if m := lastTo(t, srv, "pat@example.test"); !strings.Contains(m.Subject, "sign-up") {
			t.Fatal(m.Subject)
		}
		r := codeFinish(a.newClient("203.0.113.2"), "pat@example.test", code).want(t, 200, "")
		if r.body["signup"] == nil {
			t.Fatal(r.raw)
		}
	})
}

// signin.emailCode: on by default; off at the site (or for an organisation's
// own page) refuses the code and leaves it out of the sign-in page, and so
// does mail that is not enabled.
func TestTheEmailCodeSettingAndMail(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		anon := a.newClient("203.0.113.1")
		if p := anon.do("GET", "/api/auth/providers", nil).body; p["emailCode"] != false {
			t.Fatal(p)
		}
		codeBegin(anon, "tang@example.test").want(t, 409, "mail_not_configured")
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		codeBegin(a.newClient("203.0.113.2"), "tang@example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "tang@example.test", 1)
		root.putSetting(settings.SigninEmailCode, false).want(t, 200, "")
		if p := anon.do("GET", "/api/auth/providers", nil).body; p["emailCode"] != false {
			t.Fatal(p)
		}
		codeBegin(a.newClient("203.0.113.3"), "tang@example.test").want(t, 403, "email_code_off")
		// A code mailed before the switch went off does not work either.
		codeFinish(a.newClient("203.0.113.4"), "tang@example.test", code).want(t, 403, "email_code_off")
		codeBegin(a.newClient("203.0.113.5"), "not an address").want(t, 403, "email_code_off")
		root.putSetting(settings.SigninEmailCode, true).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.6"), "not an address").want(t, 400, "invalid")
	})
}

// A sign-up by a code joins the organisation whose verified domain the address
// is of, by the domain's join mode, as a registration does: in at once (auto),
// or as a request its administrators decide (request). The site's own
// registration stays by invitation.
func TestAnEmailCodeSignUpJoinsByTheDomain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		setJoin(f.admC, f.tenC, "beta.example", "request").want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "ann@acme.example").want(t, 202, "")
		r := codeFinish(a.newClient("203.0.113.2"), "ann@acme.example", mailedCode(t, a, f.srv, "ann@acme.example", 1)).want(t, 200, "")
		step, _ := r.body["signup"].(map[string]any)
		if step == nil || step["org"] != "Acme" {
			t.Fatal(r.raw)
		}
		c := a.newClient("203.0.113.3")
		s := c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": step["ticket"], "name": "Ann", "acceptTerms": true}).want(t, 201, "")
		if j, _ := s.body["joined"].(map[string]any); j == nil || j["slug"] != "acme" {
			t.Fatal(s.raw)
		}
		codeBegin(a.newClient("203.0.113.4"), "bob@beta.example").want(t, 202, "")
		r = codeFinish(a.newClient("203.0.113.5"), "bob@beta.example", mailedCode(t, a, f.srv, "bob@beta.example", 1)).want(t, 200, "")
		step, _ = r.body["signup"].(map[string]any)
		q := a.newClient("203.0.113.6").do("POST", "/api/auth/email/signup", map[string]any{"ticket": step["ticket"], "username": "bob", "acceptTerms": true}).want(t, 202, "")
		if req, _ := q.body["request"].(map[string]any); req == nil || req["state"] != "pending" || q.body["user"] != nil {
			t.Fatal(q.raw)
		}
		// An address of no joining domain while the site's registration is by invitation: nothing is mailed.
		codeBegin(a.newClient("203.0.113.7"), "cat@other.example").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(f.srv, "cat@other.example"); n != 0 {
			t.Fatalf("%d messages", n)
		}
	})
}

// An organisation may turn codes off for its own sign-in page; the site's page
// keeps them, and the site may lock them off for every organisation.
func TestAnOrganisationTurnsEmailCodesOffForItsPage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		anon := a.newClient("203.0.113.1")
		if p := anon.do("GET", "/api/auth/providers?tenant=acme", nil).want(t, 200, "").body; p["emailCode"] != true {
			t.Fatal(p)
		}
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/"+settings.SigninEmailCode, map[string]any{"value": false}).want(t, 200, "")
		if p := anon.do("GET", "/api/auth/providers?tenant=acme", nil).body; p["emailCode"] != false {
			t.Fatal(p)
		}
		a.newClient("203.0.113.2").do("POST", "/api/auth/email/begin", map[string]any{"email": "ann@acme.example", "tenant": "acme"}).want(t, 403, "email_code_off")
		codeBegin(a.newClient("203.0.113.3"), "ann@acme.example").want(t, 202, "")
		if p := anon.do("GET", "/api/auth/providers?tenant=beta", nil).body; p["emailCode"] != true {
			t.Fatal(p)
		}
		// Off at the site, and locked: every organisation's page with it.
		f.root.do("PUT", "/api/admin/settings/"+settings.SigninEmailCode, map[string]any{"value": false, "lower": map[string]any{"mode": "tighten"}}).want(t, 200, "")
		if p := anon.do("GET", "/api/auth/providers?tenant=beta", nil).body; p["emailCode"] != false {
			t.Fatal(p)
		}
		f.admC.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/"+settings.SigninEmailCode, map[string]any{"value": true}).want(t, 409, "setting_restricted")
	})
}

// While the site requires single sign-on, codes are off: the page shows the
// single sign-on, no code is sent and none is checked. The site's
// administrators keep their password.
func TestASiteThatRequiresSingleSignOnRefusesAMembersCode(t *testing.T) {
	t.Parallel()
	f := newFakeIDP(t)
	eachAccounts(t, f.opts(false), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		c := a.newClient("")
		at := f.begin(t, c, "alice", map[string]any{"intent": "setup", "token": a.auth.SetupToken()})
		finish(t, c, at.cb)
		enableMail(t, c, srv)
		a.addUser("boss", pw, "admin")
		verifiedUser(t, a, "tang", "tang@example.test")
		c.putSetting("signin.ssoOnly", true).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "tang@example.test").want(t, 403, "email_code_off")
		m := a.newClient("203.0.113.2")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "tang@example.test"); n != 0 {
			t.Fatalf("%d codes to a member of a single sign-on only site", n)
		}
		codeFinish(m, "tang@example.test", otherCode("123456")).want(t, 403, "email_code_off")
		if signedInAs(t, m) != "" {
			t.Fatal("signed in")
		}
	})
}

// An organisation that requires its single sign-on takes nobody by a code,
// whichever page asked: not by the join of its domain either, routed to its
// provider or not.
func TestAnEmailCodeSignUpDoesNotJoinAnSSOOnlyOrganisation(t *testing.T) {
	t.Parallel()
	idp := ssoIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		f := newSSOFx(t, a, idp)
		enableMail(t, f.root, srv)
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "ann@acme.example").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "ann@acme.example"); n != 0 {
			t.Fatalf("%d messages", n)
		}
	})
}

// An organisation that turned codes off is not joined by one, from any page;
// a person who already has an account signs in to it by code on the site's
// page all the same (the account is theirs, not the organisation's).
func TestAnOrganisationWithCodesOffIsNotJoinedByOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/"+settings.SigninEmailCode, map[string]any{"value": false}).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "ann@acme.example").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(f.srv, "ann@acme.example"); n != 0 {
			t.Fatalf("%d messages", n)
		}
		verifiedUser(t, a, "bea", "bea@acme.example")
		codeBegin(a.newClient("203.0.113.2"), "bea@acme.example").want(t, 202, "")
		codeFinish(a.newClient("203.0.113.3"), "bea@acme.example", mailedCode(t, a, f.srv, "bea@acme.example", 1)).want(t, 200, "")
	})
}

// A code is for the address it was mailed to: another spelling that is one
// address for uniqueness but may be another mailbox (U+017F, the long s, folds
// to "s") is answered as a wrong code, and the sign-up is for the mailed
// address. Only A to Z differ in case and stay one mailbox.
func TestAnEmailCodeIsForTheAddressItWasMailedTo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.do("PUT", "/api/admin/settings/registration.mode", map[string]any{"value": "open"}).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/users.emailNonAscii", map[string]any{"value": true}).want(t, 200, "")
		codeBegin(a.newClient("203.0.113.1"), "ſam@example.test").want(t, 202, "")
		code := mailedCode(t, a, srv, "ſam@example.test", 1)
		c := a.newClient("203.0.113.2")
		codeFinish(c, "sam@example.test", code).want(t, 401, "email_code_failed")
		r := codeFinish(c, "ſam@example.test", code).want(t, 200, "")
		if step, _ := r.body["signup"].(map[string]any); step == nil || step["email"] != "ſam@example.test" {
			t.Fatal(r.raw)
		}
		// A to Z in another case: the same mailbox; the step names the address as mailed.
		codeBegin(a.newClient("203.0.113.3"), "Kim@example.test").want(t, 202, "")
		code = mailedCode(t, a, srv, "Kim@example.test", 1)
		r = codeFinish(a.newClient("203.0.113.4"), "kim@EXAMPLE.test", code).want(t, 200, "")
		step, _ := r.body["signup"].(map[string]any)
		if step == nil || step["email"] != "Kim@example.test" {
			t.Fatal(r.raw)
		}
		s := a.newClient("203.0.113.4").do("POST", "/api/auth/email/signup", map[string]any{"ticket": step["ticket"], "acceptTerms": true}).want(t, 201, "")
		if u, _ := s.body["user"].(map[string]any); u == nil || u["email"] != "Kim@example.test" {
			t.Fatal(s.raw)
		}
	})
}

// An address is sent at most emailCodePerDay codes in a day, on top of its
// three messages an hour.
func TestAnAddressGetsAFewCodesADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		// Each is delivered before the clock moves on (a queued code is dropped once it has expired).
		for i := 0; i < 11; i++ {
			codeBegin(a.newClient(fmt.Sprintf("203.0.113.%d", i+1)), "tang@example.test").want(t, 202, "")
			if i < 10 {
				mailedCode(t, a, srv, "tang@example.test", i+1)
			}
			a.auth.WaitAfterAnswer()
			a.clock.Advance(25 * time.Minute)
		}
		settle()
		if n := countTo(srv, "tang@example.test"); n != 10 {
			t.Fatalf("%d codes in a day, want 10", n)
		}
		a.clock.Advance(24 * time.Hour)
		codeBegin(a.newClient("203.0.113.50"), "tang@example.test").want(t, 202, "")
		mailedCode(t, a, srv, "tang@example.test", 11)
	})
}

// A person the code could not sign in (a required passkey they hold, a site
// that requires single sign-on of its members) is sent none; the answer is the
// same as for anyone.
func TestNoCodeGoesToAnAccountTheCodeWouldNotSignIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		tid := mustUserID(t, a, "tang")
		root.do("PATCH", "/api/users/"+tid, map[string]any{"passkeyRequired": true}).want(t, 200, "")
		if err := store.InsertPasskey(context.Background(), a.st.Q(), store.PasskeyRow{ID: "pk-1", UserID: tid, CredentialID: "Y3JlZA", Credential: `{"id":"Y3JlZA"}`,
			Name: "Key", RPID: "notes.example.test", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		codeBegin(a.newClient("203.0.113.1"), "tang@example.test").want(t, 202, "")
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "tang@example.test"); n != 0 {
			t.Fatalf("%d codes to a person who must use their passkey", n)
		}
	})
}
