package api_test

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// Changing the password asks for a verification made for it, every time (docs/design/step-up.md, "The password"): it
// is the session's own, good for five minutes, and used up by the one change.

const forPassword = "password"

func newPass(n int) map[string]any {
	return map[string]any{"new": fmt.Sprintf("a brand new password %d", n)}
}

// wantForPassword is the refusal of a change of the password that was not verified for it.
func wantForPassword(t *testing.T, r result) result {
	t.Helper()
	wantReverify(t, r)
	if r.body["purpose"] != forPassword {
		t.Fatalf("the refusal does not name its purpose: %s", r.raw)
	}
	return r
}

// verifyFor verifies the session by the password, to change it.
func (c *client) verifyFor(t *testing.T, password string) result {
	t.Helper()
	return c.do("POST", "/api/session/reverify/password", map[string]any{"password": password, "purpose": forPassword}).want(t, 200, "")
}

// changePassword verifies the session by the password it has and sets another.
func (c *client) changePassword(t *testing.T, was, is string) {
	t.Helper()
	c.verifyFor(t, was)
	c.do("POST", "/api/account/password", map[string]any{"new": is}).want(t, 204, "")
}

// firstPassword gives an account without one a password, for a test of something else: the session is marked as
// verified for it (TestAFirstPasswordIsVerifiedAtTheProvider has the way there).
func (c *client) firstPassword(t *testing.T, is string) {
	t.Helper()
	c.a.auth.Forget(c.do("GET", "/api/account", nil).want(t, 200, "").user()["id"].(string))
	if _, err := store.ChangeSessionProofs(context.Background(), c.a.st.Q(), c.a.auth.SessionID(c.session(t)), func(m map[string]store.Proof) {
		home := m[store.DefaultTenantID]
		home.For, home.ForAt = auth.ForPassword, c.a.clock.Now().UnixMilli()
		m[store.DefaultTenantID] = home
	}); err != nil {
		t.Fatal(err)
	}
	c.do("POST", "/api/account/password", map[string]any{"new": is}).want(t, 204, "")
}

func waysOf(r result) string { return fmt.Sprint(r.body["methods"]) }

func TestChangingThePasswordAsksEveryTime(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		// A sign-in made just now is not enough, nor the password sent along: the field is gone.
		wantForPassword(t, tang.do("POST", "/api/account/password", newPass(1)))
		wantForPassword(t, tang.do("POST", "/api/account/password", map[string]any{"current": pw, "new": "a brand new password 1"}))
		// Nor is a verification made for something else.
		tang.reverify(t)
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t")).want(t, 201, "")
		wantForPassword(t, tang.do("POST", "/api/account/password", newPass(1)))
		// Nothing changed so far.
		a.newClient("").do("POST", "/api/login", good("tang")).want(t, 200, "")

		// A verification made for it is, once. A new password that is refused does not use it up.
		r := tang.verifyFor(t, pw)
		if r.body["fresh"] != true || r.body["method"] != "password" || r.body["windowSeconds"] != 300.0 {
			t.Fatal(r.raw)
		}
		tang.do("POST", "/api/account/password", map[string]any{"new": "short"}).want(t, 400, "invalid")
		tang.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
		wantForPassword(t, tang.do("POST", "/api/account/password", newPass(2)))
		if r := tang.do("GET", "/api/session/reverify?purpose=password", nil).want(t, 200, ""); r.body["fresh"] != false {
			t.Fatal(r.raw)
		}
		tang.do("POST", "/api/session/reverify/password", map[string]any{"password": pw, "purpose": forPassword}).want(t, 403, "reverify_failed")

		// It is good for five minutes.
		tang.verifyFor(t, "a brand new password 1")
		a.clock.Advance(5*time.Minute + time.Second)
		wantForPassword(t, tang.do("POST", "/api/account/password", newPass(2)))
		// It counts for the rest as any verification does.
		tang.do("POST", "/api/account/tokens", tokBody(tang, "t2")).want(t, 201, "")

		// A purpose nobody knows is refused, wherever it is given.
		for _, p := range []string{"password", "passkey/begin", "email/begin", "signin/start"} {
			tang.do("POST", "/api/session/reverify/"+p, map[string]any{"password": pw, "purpose": "other"}).want(t, 400, "invalid")
		}
		tang.do("GET", "/api/session/reverify?purpose=other", nil).want(t, 400, "invalid")
	})
}

func TestAVerificationForThePasswordIsTheSessionsOwn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		one := a.addUser("tang", pw, "member")
		two := a.newClient("")
		two.do("POST", "/api/login", good("tang")).want(t, 200, "")
		one.verifyFor(t, pw)
		wantForPassword(t, two.do("POST", "/api/account/password", newPass(1)))
		one.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
		two.do("GET", "/api/account", nil).want(t, 401, "")
	})
}

// Of two changes at the same moment one uses the verification.
func TestOneVerificationIsOneChange(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		tang.verifyFor(t, pw)
		var wg sync.WaitGroup
		codes := make([]int, 4)
		for i := range codes {
			c := a.newClient("")
			for k, v := range tang.cookies {
				c.cookies[k] = v
			}
			wg.Go(func() { codes[i] = c.do("POST", "/api/account/password", newPass(i)).code })
		}
		wg.Wait()
		n := map[int]int{}
		for _, c := range codes {
			n[c]++
		}
		if n[204] != 1 || n[403] != len(codes)-1 {
			t.Fatalf("%v", codes)
		}
	})
}

func TestEveryWayVerifiesForThePassword(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		tang := a.addUser("tang", pw, "member")
		verified(t, srv, tang, "tang@example.test")
		key := newVKey(mustUserID(t, a, "tang"))
		tang.register(t, key, "key").want(t, 201, "")

		// What was added to the account since this session signed in is no way for it: whoever holds an unlocked
		// device could have added it.
		if r := wantForPassword(t, tang.do("POST", "/api/account/password", newPass(1))); waysOf(r) != "[password]" {
			t.Fatal(r.raw)
		}
		tang.do("POST", "/api/session/reverify/email/begin", map[string]any{"purpose": forPassword}).want(t, 409, "no_verified_email")
		tang.do("POST", "/api/session/reverify/passkey/begin", map[string]any{"purpose": forPassword}).want(t, 409, "passkey_not_presentable")
		// For anything else it is, as before.
		if r := tang.do("GET", "/api/session/reverify", nil).want(t, 200, ""); waysOf(r) != "[passkey password email]" {
			t.Fatal(r.raw)
		}

		a.clock.Advance(time.Second)
		c := a.newClient("")
		c.do("POST", "/api/login", good("tang")).want(t, 200, "")
		if r := wantForPassword(t, c.do("POST", "/api/account/password", newPass(1))); waysOf(r) != "[passkey password email]" {
			t.Fatal(r.raw)
		}
		// A passkey presented for something else is not one presented for this.
		c.reverifyWith(t, key).want(t, 200, "")
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(1)))
		c.reverifyPasskey(t, key, map[string]any{"purpose": forPassword}).want(t, 200, "")
		c.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")

		// Nor is a code that was mailed for something else.
		code := func(body map[string]any) string {
			n := len(srv.Messages())
			c.do("POST", "/api/session/reverify/email/begin", body).want(t, 202, "")
			return reverifyCode(t, srv, n)
		}
		c.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code(map[string]any{}), "purpose": forPassword}).want(t, 200, "")
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(2)))
		if r := c.do("POST", "/api/session/reverify/email/finish", map[string]any{"code": code(map[string]any{"purpose": forPassword})}).want(t, 200, ""); r.body["method"] != "email" || r.body["windowSeconds"] != 300.0 {
			t.Fatal(r.raw)
		}
		c.do("POST", "/api/account/password", newPass(2)).want(t, 204, "")
	})
}

// reverifyCode waits for the code mailed after the first n messages.
func reverifyCode(t *testing.T, srv *mailtest.Server, n int) string {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, m := range srv.Messages()[n:] {
			if c := sixDigits.FindString(m.Subject); c != "" {
				return c
			}
		}
	}
	t.Fatal("no code was mailed")
	return ""
}

// Whoever has only a provider verifies at it, in the session that asked, and chooses a first password.
func TestAFirstPasswordIsVerifiedAtTheProvider(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	for _, n := range []string{"sso", "other"} {
		idp.addUser(n, testidp.Claims{"sub": "s-" + n, "preferred_username": n, "email": n + "@example.test", "email_verified": true, "name": n})
	}
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", idp.providerBody("one", nil)).want(t, 201, "")
		a.setSetting(t, "registration.mode", "open")
		idp.signIn2(t, a.newClient(""), "one", "other", nil)
		c := a.newClient("")
		idp.signIn2(t, c, "one", "sso", nil)
		if r := wantForPassword(t, c.do("POST", "/api/account/password", newPass(1))); waysOf(r) != "[signin]" {
			t.Fatal(r.raw)
		}
		// Signing in again is a sign-in, and no more enough than the first.
		idp.signIn2(t, c, "one", "sso", nil)
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(1)))

		const start, back = "/api/session/reverify/signin/start", "/api/auth/oidc/one/callback"
		body := map[string]any{"provider": "one", "purpose": forPassword, "return": "/settings/security"}
		// It takes a purpose, and is begun by its own route alone.
		c.do("POST", start, map[string]any{"provider": "one"}).want(t, 400, "invalid")
		c.do("POST", start, map[string]any{"provider": "none", "purpose": forPassword}).want(t, 404, "not_found")
		c.do("POST", "/api/auth/oidc/one/start", map[string]any{"intent": "reverify"}).want(t, 400, "invalid")
		// Somebody else's identity does not verify, nor does the answer in another session.
		if loc, _ := finish(t, c, idp.beginAt(t, c, start, back, "other", body).cb); loc != "/settings/security?reverify_error=different_account" {
			t.Fatal(loc)
		}
		at := idp.beginAt(t, c, start, back, "sso", body)
		idp.signIn2(t, c, "one", "sso", nil)
		if loc, _ := finish(t, c, at.cb); loc == "/settings/security" {
			t.Fatal("an attempt of another session verified this one")
		}
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(1)))

		// The provider is asked for a new sign-in, and one that says it made none is refused.
		says := func(at time.Time) { idp.idp.Mutate = func(m map[string]any) { m["auth_time"] = at.Unix() } }
		says(a.clock.Now().Add(-time.Hour))
		asked := idp.beginAt(t, c, start, back, "sso", body)
		u, _ := url.Parse(asked.start.body["url"].(string))
		if q := u.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
			t.Fatal(u)
		}
		if loc, _ := finish(t, c, asked.cb); loc != "/settings/security?reverify_error=expired" {
			t.Fatal(loc)
		}
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(1)))
		says(a.clock.Now())
		verify := func() {
			t.Helper()
			before := c.session(t)
			if loc, _ := finish(t, c, idp.beginAt(t, c, start, back, "sso", body).cb); loc != "/settings/security" || c.session(t) != before {
				t.Fatal(loc)
			}
		}
		verify()
		idp.idp.Mutate = nil // it does not say when: not refused for that
		verify()
		c.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(2)))
		if r := c.do("GET", "/api/account", nil).want(t, 200, ""); r.body["hasPassword"] != true {
			t.Fatal(r.raw)
		}
	})
}

// The page of an app verifies in its own session: another page of the same device is not verified with it. The app
// itself, whose credential is a token, changes no password.
func TestThePasswordInTheAppOfAPerson(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, phoneOpts(t), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		a.clock.Advance(time.Second)
		p := a.signInApp(t, "duo")
		page, twin := p.pageOf(t), p.pageOf(t)
		wantForPassword(t, page.do("POST", "/api/account/password", newPass(1)))
		page.verifyFor(t, pw)
		wantForPassword(t, twin.do("POST", "/api/account/password", newPass(1)))
		if r := p.ask("POST", "/api/account/password", newPass(1)); r.code != 403 {
			t.Fatalf("%d %s", r.code, r.raw)
		}

		// At a provider: a ticket for the app, as to link one, and the page stays as it is. Only without a password.
		twin.do("POST", "/api/session/reverify/signin/start", obj{"provider": "acme-sso", "purpose": forPassword}).want(t, 404, "not_found")
		a.noPassword(t, mustUserID(t, a, "duo"))
		r := twin.do("POST", "/api/session/reverify/signin/start", obj{"provider": "acme-sso", "purpose": forPassword}).want(t, 200, "")
		if r.body["url"] != nil || r.body["provider"] != "acme-sso" || len(r.resp.Cookies()) > 0 {
			t.Fatal(r.raw)
		}
		b := p.ask("POST", "/api/app/signin", obj{"client": "ios", "os": "ios", "link": r.body["link"]}).want(t, 200, "").body
		c := a.newClient("")
		c.headers[signinHeader], c.attempt = b["secret"].(string), b["attempt"].(string)
		s := newSheet(t, a, c, "acme-sso")
		s.give(c, s.through(t, idp, "alice")).want(t, 204, "")
		twin.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
		wantForPassword(t, twin.do("POST", "/api/account/password", newPass(2)))
		// Nor has a page opened after it.
		twin.verifyFor(t, "a brand new password 1")
		wantForPassword(t, p.pageOf(t).do("POST", "/api/account/password", newPass(2)))
	})
}

// A temporary password: who has just signed in with it chooses their own without being asked for it again. A held
// session left open is asked, like any other.
func TestATemporaryPasswordIsReplaced(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		const temp = "temporary-pass-1"
		held := func() *client {
			t.Helper()
			root.reverify(t)
			root.do("POST", "/api/users/"+id+"/password", map[string]any{"password": temp}).want(t, 204, "")
			c := a.newClient("")
			if r := c.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": temp}).want(t, 200, ""); r.body["hold"] != "password" {
				t.Fatal(r.raw)
			}
			return c
		}
		c := held()
		c.do("POST", "/api/account/password", map[string]any{"new": temp}).want(t, 400, "invalid") // the administrator knows it
		c.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(2))) // the sign-in was for the one change

		c = held()
		stale(a)
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(2)))
		c.do("GET", "/api/session/reverify?purpose=password", nil).want(t, 200, "")
		c.verifyFor(t, temp)
		c.do("GET", "/api/spaces", nil).want(t, 403, "password_change_required") // verifying lifts no hold
		c.do("POST", "/api/account/password", newPass(2)).want(t, 204, "")
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
	})
}

// noPassword takes the password of an account away, as of one that was made at a provider.
func (a *acc) noPassword(t *testing.T, user string) {
	t.Helper()
	a.exec(t, `DELETE FROM passwords WHERE user_id = ?`, user)
	a.auth.Forget(user)
}

// A browser may still be signed in at the provider, which then answers without a question: it does not stand in for a
// password that the account has.
func TestAProviderDoesNotStandInForThePassword(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "one")
	idp.addUser("tang", testidp.Claims{"sub": "s-tang", "preferred_username": "tang", "email": "tang@example.test", "email_verified": true})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		const start, back = "/api/session/reverify/signin/start", "/api/auth/oidc/one/callback"
		body := map[string]any{"provider": "one", "purpose": forPassword}
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", idp.providerBody("one", nil)).want(t, 201, "")
		c := a.addUser("tang", pw, "member")
		finish(t, c, idp.beginAt(t, c, "/api/account/links/one/start", back, "tang", map[string]any{"purpose": "signin"}).cb)
		a.clock.Advance(time.Second)
		c = a.newClient("")
		c.do("POST", "/api/login", good("tang")).want(t, 200, "")

		if r := wantForPassword(t, c.do("POST", "/api/account/password", newPass(1))); waysOf(r) != "[password]" || r.body["signin"] != nil {
			t.Fatal(r.raw)
		}
		c.do("POST", start, body).want(t, 404, "not_found")
		// For anything else it is a way, as before.
		if r := c.do("GET", "/api/session/reverify", nil).want(t, 200, ""); waysOf(r) != "[password signin]" {
			t.Fatal(r.raw)
		}

		// Nor when the password came while the person was at the provider.
		a.noPassword(t, mustUserID(t, a, "tang"))
		at := idp.beginAt(t, c, start, back, "tang", body)
		c.firstPassword(t, pw)
		if loc, _ := finish(t, c, at.cb); loc != "/settings/security?reverify_error=expired" {
			t.Fatal(loc)
		}
		wantForPassword(t, c.do("POST", "/api/account/password", newPass(1)))
	})
}

// A link for repositories only, made before the session, is a way to sign in from when it was made one.
func TestALinkVerifiesFromWhenItSignsIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin := a.setup("root", pw)
		saveGitHub(t, a, admin, nil)
		bob := a.addUser("bob", pw, "member")
		a.fake.AddUser("other-gh")
		ghLink(t, a, bob, "repos", "other-gh")
		session := func() *client {
			t.Helper()
			a.clock.Advance(time.Second)
			c := a.newClient("")
			c.do("POST", "/api/login", good("bob")).want(t, 200, "")
			a.clock.Advance(time.Second)
			return c
		}
		c, later := session(), (*client)(nil)
		ghLink(t, a, c, "signin", "other-gh")
		later = session()
		a.noPassword(t, mustUserID(t, a, "bob"))
		offered := func(c *client) int {
			t.Helper()
			providers, _ := wantForPassword(t, c.do("POST", "/api/account/password", newPass(1))).body["signin"].([]any)
			return len(providers)
		}
		body := map[string]any{"provider": "github", "purpose": forPassword}
		if n := offered(c); n != 0 {
			t.Fatalf("%d providers", n)
		}
		c.do("POST", "/api/session/reverify/signin/start", body).want(t, 404, "not_found")
		if n := offered(later); n != 1 {
			t.Fatalf("%d providers", n)
		}
		later.do("POST", "/api/session/reverify/signin/start", body).want(t, 200, "")
	})
}

// slowBody does something before it is read: after the request was let in.
type slowBody struct {
	before func()
	io.Reader
}

func (b *slowBody) Read(p []byte) (int, error) {
	if f := b.before; f != nil {
		b.before = nil
		f()
	}
	return b.Reader.Read(p)
}

// A request of a held session that was let in before the change, and read after it, does not change the password again.
func TestAHeldSessionChoosesItsPasswordOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("tang", pw, "member")
		root.reverify(t)
		root.do("POST", "/api/users/"+mustUserID(t, a, "tang")+"/password", map[string]any{"password": "temporary-pass-1"}).want(t, 204, "")
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "temporary-pass-1"}).want(t, 200, "")
		d := a.newClient("")
		for k, v := range c.cookies {
			d.cookies[k] = v
		}
		wantForPassword(t, d.do("POST", "/api/account/password", io.Reader(&slowBody{func() {
			c.do("POST", "/api/account/password", newPass(1)).want(t, 204, "")
			c.do("GET", "/api/spaces", nil).want(t, 200, "")
		}, strings.NewReader(`{"new":"the password of another"}`)})))
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "the password of another"}).want(t, 401, "")
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "tang", "password": "a brand new password 1"}).want(t, 200, "")
	})
}
