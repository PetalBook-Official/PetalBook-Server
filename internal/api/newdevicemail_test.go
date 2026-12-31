package api_test

import (
	"context"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/ipplaces"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/secrets"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The mail about a sign-in on a device that the account has not used.

const (
	windowsChrome = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36"
	veraMail      = "vera@example.test"
	knownCookie   = "__Host-petalbook_known"
)

type newDeviceFx struct {
	t    *testing.T
	a    *acc
	srv  *mailtest.Server
	root *client
	n    int
}

func newNewDeviceFx(t *testing.T, a *acc) *newDeviceFx {
	f := &newDeviceFx{t: t, a: a, srv: fakeMailOfAll(t), root: a.setup("root", pw)}
	enableMail(t, f.root, f.srv)
	verifiedUser(t, a, "vera", veraMail)
	return f
}

// mails waits for what the last sign-in left to do and wants more new messages to vera.
func (f *newDeviceFx) mails(more int, when string) {
	f.t.Helper()
	f.a.auth.WaitAfterAnswer()
	f.n += more
	for end := time.Now().Add(5 * time.Second); countTo(f.srv, veraMail) < f.n && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
	}
	settle()
	if got := countTo(f.srv, veraMail); got != f.n {
		f.t.Fatalf("%s: %d messages, want %d", when, got, f.n)
	}
}

// signIn signs vera in as the page does, which asks for the session next.
func (f *newDeviceFx) signIn(c *client, password string) {
	f.t.Helper()
	f.a.clock.Advance(time.Second)
	c.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": password}).want(f.t, 200, "")
	c.do("GET", "/api/session", nil).want(f.t, 200, "")
}

func TestANewBrowserIsMailed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		one, two := a.newClient(""), a.newClient("203.0.113.8")
		f.signIn(one, pw)
		f.mails(0, "the first sign-in of the account")
		one.do("POST", "/api/logout", nil)
		f.signIn(one, pw)
		f.mails(0, "the same browser after signing out")
		one.do("POST", "/api/logout", nil)
		one.ip = "203.0.113.99"
		f.signIn(one, pw)
		f.mails(0, "the same browser at another address")

		two.headers["User-Agent"] = windowsChrome
		f.signIn(two, pw)
		f.mails(1, "another browser")
		m := lastTo(t, f.srv, veraMail)
		for _, want := range []string{"203.0.113.8", a.clock.Now().Format("2006-01-02 15:04") + " UTC", "Windows", "Chrome", "change your password"} {
			if !strings.Contains(m.Text, want) || !strings.Contains(m.HTML, want) {
				t.Errorf("the message lacks %q:\n%s", want, m.Text)
			}
		}
		if m.Subject != "A new device signed in to your account" || strings.Contains(m.Text, "#") {
			t.Errorf("%s\n%s", m.Subject, m.Text)
		}
		two.cookies = a.newClient("").cookies
		f.signIn(two, pw)
		f.mails(1, "a browser that forgot everything")

		// A session from before there was a mark gets one.
		delete(one.cookies, knownCookie)
		one.do("GET", "/api/session", nil).want(t, 200, "")
		one.do("POST", "/api/logout", nil)
		f.signIn(one, pw)
		f.mails(0, "a session that had no mark")

		// Ended from elsewhere, a browser is as new.
		one.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		f.signIn(two, pw)
		f.mails(1, "a browser that was signed out from elsewhere")

		// Also one that had signed out by itself before, with what it had then: a copy is no way around it.
		old := *two.cookies[knownCookie]
		two.do("POST", "/api/logout", nil)
		f.signIn(two, pw)
		f.mails(0, "the same browser again")
		a.clock.Advance(time.Second)
		one.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		*two.cookies[knownCookie] = old
		f.signIn(two, pw)
		f.mails(1, "a mark from before the sign-out from elsewhere")

		// Who ends their own session in the list has signed out.
		var current string
		for _, x := range one.do("GET", "/api/account/sessions", nil).want(t, 200, "").body["sessions"].([]any) {
			if x := x.(map[string]any); x["current"] == true {
				current = x["id"].(string)
			}
		}
		one.do("DELETE", "/api/account/sessions/"+current, nil).want(t, 204, "")
		f.signIn(one, pw)
		f.mails(0, "a browser that ended its own session")

		// So is every other one after a new password, also one that had signed out before.
		two.do("POST", "/api/logout", nil)
		a.clock.Advance(time.Second)
		one.changePassword(t, pw, pw+"2")
		f.mails(1, "the notice of the password")
		f.signIn(two, pw+"2")
		f.mails(1, "another browser after a new password")
		one.do("POST", "/api/logout", nil)
		f.signIn(one, pw+"2")
		f.mails(0, "the browser that changed the password")

		one.do("POST", "/api/logout", nil)
		a.clock.Advance(31 * 24 * time.Hour)
		f.signIn(one, pw+"2")
		f.mails(1, "a browser that was away for a month")
	})
}

// A mark is good for its own account only, and one that was changed for none.
func TestAMarkOfABrowserIsOfOneAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		f.signIn(a.newClient(""), pw)
		f.mails(0, "the first sign-in of the account")
		verifiedUser(t, a, "walt", "walt@example.test")
		c := a.newClient("")
		c.do("POST", "/api/login", good("walt")).want(t, 200, "")
		c.do("POST", "/api/logout", nil)
		f.signIn(c, pw)
		f.mails(1, "a browser that only somebody else used")
		// It knows both now.
		c.do("POST", "/api/logout", nil)
		c.do("POST", "/api/login", good("walt")).want(t, 200, "")
		c.do("POST", "/api/logout", nil)
		f.signIn(c, pw)
		f.mails(0, "a browser of two people")
		if n := countTo(f.srv, "walt@example.test"); n != 0 {
			t.Errorf("%d messages to walt", n)
		}
		c.do("POST", "/api/logout", nil)
		c.cookies[knownCookie].Value = "x" + c.cookies[knownCookie].Value
		f.signIn(c, pw)
		f.mails(1, "a mark that was changed")
	})
}

func TestWhoIsNotMailedAboutANewDevice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		f.signIn(a.newClient(""), pw)
		a.exec(t, `UPDATE users SET email_verified = 0 WHERE username = 'vera'`)
		a.auth.Forget(mustUserID(t, a, "vera"))
		f.signIn(a.newClient(""), pw)
		f.mails(0, "an address that is not verified")
		a.exec(t, `UPDATE users SET email_verified = 1 WHERE username = 'vera'`)
		a.auth.Forget(mustUserID(t, a, "vera"))

		f.root.do("PUT", "/api/admin/mail", map[string]any{"enabled": false}).want(t, 200, "")
		f.signIn(a.newClient(""), pw)
		f.mails(0, "mail is off")
		enableMail(t, f.root, f.srv)

		// A server that takes no mail does not keep anybody out, and the message is kept.
		f.srv.SetFailData("451 try later")
		f.signIn(a.newClient(""), pw)
		a.auth.WaitAfterAnswer()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox WHERE kind = 'new_device'`); n != 1 {
			t.Fatalf("%d messages kept", n)
		}
	})
}

func TestANewDeviceIsMailedSoOftenADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		f.signIn(a.newClient(""), pw)
		for range 12 {
			f.signIn(a.newClient(""), pw)
		}
		f.mails(10, "twelve new browsers")
		a.clock.Advance(25 * time.Hour)
		f.signIn(a.newClient(""), pw)
		f.mails(1, "the next day")
	})
}

// A sign-in that still needs something is mailed once it has it, and the first of an
// account is not, whatever it needed.
func TestAHeldSignInIsMailedWhenItIsWhole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		id := mustUserID(t, a, "vera")
		temporary := func() { f.root.do("POST", "/api/users/"+id+"/password", obj{"password": pw}).want(t, 204, "") }
		for i, want := range []int{0, 1} {
			temporary()
			c := a.newClient("")
			f.signIn(c, pw)
			c.do("GET", "/api/session", nil).want(t, 200, "")
			f.mails(0, "while the sign-in is held")
			c.do("POST", "/api/account/password", obj{"new": pw + "9"}).want(t, 204, "")
			a.auth.WaitAfterAnswer()
			told := func() int {
				n := 0
				for _, m := range f.srv.Messages() {
					if m.To == veraMail && strings.Contains(m.Subject, "new device") {
						n++
					}
				}
				return n
			}
			// (The message is kept by now, and sent beside this.)
			for end := time.Now().Add(5 * time.Second); told() < want && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			}
			settle()
			if n := told(); n != want {
				t.Fatalf("sign-in %d: %d messages about a device, want %d", i, n, want)
			}
			f.n = countTo(f.srv, veraMail)
		}
	})
}

func TestANewAppIsMailed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newNewDeviceFx(t, a)
		signIn := func(was string) *app {
			t.Helper()
			a.clock.Advance(time.Second)
			in := phoneApp()
			if was != "" {
				in["device"] = was
			}
			c := a.beginApp(t, in)
			c.do("POST", "/api/login", good("vera")).want(t, 200, "")
			c.do("GET", "/api/session", nil).want(t, 200, "")
			f.mails(0, "before the app has finished")
			return appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		}
		first := signIn("")
		f.mails(0, "the first sign-in of the account")
		p := signIn("")
		f.mails(1, "another device")
		m := lastTo(t, f.srv, veraMail)
		if !strings.Contains(m.Text, "Edith's phone") || !strings.Contains(m.Text, "iOS") || !strings.Contains(m.Text, "198.51.100.7") {
			t.Errorf("%s", m.Text)
		}
		signIn(p.id)
		f.mails(0, "a device that is signed in")
		p = signIn(p.id)
		a.form("/oauth/revoke", url.Values{"client_id": {p.clientID()}, "token": {p.refresh}}).want(t, 200, "")
		q := signIn(p.id)
		f.mails(0, "a device that had signed out itself")

		browser := a.newClient("")
		f.signIn(browser, pw)
		f.mails(1, "a browser")
		// An app that signs out takes nothing from a browser that has.
		browser.do("POST", "/api/logout", nil)
		a.clock.Advance(time.Second)
		q.pageOf(t)
		a.form("/oauth/revoke", url.Values{"client_id": {q.clientID()}, "token": {q.refresh}}).want(t, 200, "")
		f.signIn(browser, pw)
		f.mails(0, "a browser after an app signed out")
		left := q.id
		q = signIn(q.id)
		f.mails(0, "the app again")
		a.clock.Advance(time.Second)
		browser.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		signIn(q.id)
		f.mails(1, "a device that was signed out from elsewhere")
		signIn(left)
		f.mails(1, "what that device was before, which it had ended itself")

		// Another person's device is no device of theirs.
		verifiedUser(t, a, "walt", "walt@example.test")
		signIn(first.id)
		f.mails(1, "the device of the first sign-in, signed out from elsewhere too")
		c := a.beginApp(t, obj{"client": "ios", "os": "ios", "deviceName": "Go to evil.example.com", "device": q.id})
		a.clock.Advance(time.Second)
		c.do("POST", "/api/login", good("vera")).want(t, 200, "")
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		f.mails(1, "a name with a link")
		if m := lastTo(t, f.srv, veraMail); strings.Contains(m.Text, "evil") {
			t.Errorf("%s", m.Text)
		}
	})
}

// The answer of a SAML provider is posted from its own site, and a logout by the provider
// is no reason to take the browser for a new one.
func TestABrowserIsKnownToASAMLSignIn(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, sloOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		srv := fakeMailOfAll(t)
		admin := samlFixture(t, a, idp, nil)
		enableMail(t, admin, srv)
		c := samlSignedIn(t, a, idp, "ann", "idx-1")
		a.exec(t, `UPDATE users SET email = 'ann@example.test', email_verified = 1 WHERE username = 'ann'`)
		again := func(c *client, index string) int {
			t.Helper()
			at := idp.begin(t, c, samlSlug, map[string]any{})
			if r := c.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/" || signedInAs(t, c) != "ann" {
				t.Fatalf("%s", r.resp.Header.Get("Location"))
			}
			a.auth.WaitAfterAnswer()
			settle()
			return countTo(srv, "ann@example.test")
		}
		c.do("POST", "/api/logout", nil)
		if n := again(c, "idx-1"); n != 0 {
			t.Fatalf("%d messages for a known browser", n)
		}
		if _, _, err := store.EndSAMLSessions(context.Background(), a.st.Q(), providerIDOf(t, a, samlSlug), "ann", nil, store.EndProvider, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(mustUserID(t, a, "ann"))
		if r := c.do("GET", "/api/session", nil).want(t, 200, ""); r.user() != nil || r.body["endedReason"] != store.EndElsewhere {
			t.Fatalf("%s", r.raw)
		}
		if n := again(c, "idx-1"); n != 0 {
			t.Fatalf("%d messages after a logout by the provider", n)
		}
		if n := again(a.newClient(""), "idx-1"); n != 1 {
			t.Fatalf("%d messages for a new browser", n)
		}
		// A sign-in that fails after its session was made is none.
		a.exec(t, `DROP TABLE saml_sessions`)
		n := a.newClient("")
		at := idp.begin(t, n, samlSlug, map[string]any{})
		if r := n.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") == "/" {
			t.Fatal("signed in without the row of the session")
		}
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "ann@example.test"); n != 1 {
			t.Fatalf("%d messages after a failed sign-in", n)
		}
	})
}

func providerIDOf(t *testing.T, a *acc, slug string) string {
	t.Helper()
	var id string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT id FROM providers WHERE slug = ?`, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTheMailOfANewDeviceSaysWhereInTheReadersLanguage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAcc(t, st, accOpts{})
		places, err := ipplaces.New(ipplaces.Options{Dir: placesDir(t), Settings: settings.Of(st), Secrets: secrets.Of(st, nil), Query: st.Q(), Now: a.clock.Now,
			Public: func(ip netip.Addr) bool { return netip.MustParsePrefix("203.0.113.0/24").Contains(ip) }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(places.Close)
		a.apiOpts.Places = places
		a.restart(t)
		f := newNewDeviceFx(t, a)
		f.signIn(a.newClient(""), pw)
		a.exec(t, `UPDATE users SET lang = 'zh-CN' WHERE username = 'vera'`)
		a.auth.Forget(mustUserID(t, a, "vera"))
		f.signIn(a.newClient("203.0.113.8"), pw)
		f.mails(1, "a new browser")
		m := lastTo(t, f.srv, veraMail)
		for _, want := range []string{"日本 Chiyoda", "请修改密码并退出其他设备"} {
			if !strings.Contains(m.Text, want) {
				t.Errorf("the message lacks %q:\n%s", want, m.Text)
			}
		}
		if strings.Contains(m.Text, "http") || strings.Contains(m.Text, "DB-IP") {
			t.Errorf("a link or the source of the place:\n%s", m.Text)
		}
		f.signIn(a.newClient("10.1.2.3"), pw)
		f.mails(1, "a private address")
		if m := lastTo(t, f.srv, veraMail); strings.Contains(m.Text, "地区") {
			t.Errorf("a place for a private address:\n%s", m.Text)
		}

		// The site can leave the place out. Who does not know of the choice does not change it.
		put := func(change func(set map[string]any)) {
			t.Helper()
			set := f.root.do("GET", "/api/admin/ip-places", nil).want(t, 200, "").body["settings"].(map[string]any)
			change(set)
			f.root.do("PUT", "/api/admin/ip-places", obj{"settings": set}).want(t, 200, "")
		}
		put(func(set map[string]any) {
			if set["mail"] != true {
				t.Errorf("mail is %v on a new server", set["mail"])
			}
			set["mail"] = false
		})
		put(func(set map[string]any) { delete(set, "mail") })
		f.signIn(a.newClient("203.0.113.10"), pw)
		f.mails(1, "without the place")
		if m := lastTo(t, f.srv, veraMail); strings.Contains(m.Text, "地区") || !strings.Contains(m.Text, "203.0.113.10") {
			t.Errorf("the place is switched off:\n%s", m.Text)
		}
		put(func(set map[string]any) { set["mail"] = true })

		// A message with a place is kept as any other.
		f.srv.SetFailData("451 try later")
		f.signIn(a.newClient("203.0.113.9"), pw)
		a.auth.WaitAfterAnswer()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox WHERE kind = 'new_device'`); n != 1 {
			t.Errorf("%d messages with a place kept", n)
		}
	})
}
