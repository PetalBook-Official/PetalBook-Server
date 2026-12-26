package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

// What anyone may type (an address, a username) is charged to its allowance of
// mail and to the caller's before anything is looked up, so that no allowance
// tells whether an account was there (docs/api.md, "Password reset").

func TestAResetChargesWhatWasTypedWhoeverHoldsIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		sent := func(addr string, want int) {
			t.Helper()
			a.auth.WaitAfterAnswer()
			if want > 0 {
				for end := time.Now().Add(5 * time.Second); countTo(srv, addr) < want && time.Now().Before(end); {
					time.Sleep(5 * time.Millisecond)
				}
			}
			settle()
			if n := countTo(srv, addr); n != want {
				t.Fatalf("%d messages to %s, want %d", n, addr, want)
			}
		}
		// The caller: five resets for nobody use up its five.
		for i := range 5 {
			forgot(a.newClient("198.51.100.20"), fmt.Sprintf("nobody%d@example.test", i)).want(t, 202, "")
		}
		forgot(a.newClient("198.51.100.20"), "tang").want(t, 202, "")
		sent("tang@example.test", 0)
		// An address: three resets before anybody has it use up its three.
		for i := range 3 {
			forgot(a.newClient(fmt.Sprintf("203.0.113.%d", i+1)), "Late@Example.test").want(t, 202, "")
		}
		a.auth.WaitAfterAnswer()
		verifiedUser(t, a, "late", "late@example.test")
		forgot(a.newClient("203.0.113.10"), "late@example.test").want(t, 202, "")
		sent("late@example.test", 0)
		// A username, the same.
		for i := range 3 {
			forgot(a.newClient(fmt.Sprintf("203.0.113.%d", i+20)), []string{"Later", "@later", "later"}[i]).want(t, 202, "")
		}
		a.auth.WaitAfterAnswer()
		verifiedUser(t, a, "later", "later@example.test")
		forgot(a.newClient("203.0.113.30"), "later").want(t, 202, "")
		sent("later@example.test", 0)
		// The name and the address together still mail an account three times an hour.
		verifiedUser(t, a, "both", "both@example.test")
		for i := range 3 {
			forgot(a.newClient(fmt.Sprintf("203.0.113.%d", i+40)), "both").want(t, 202, "")
			forgot(a.newClient(fmt.Sprintf("203.0.113.%d", i+50)), "both@example.test").want(t, 202, "")
		}
		sent("both@example.test", 3)
	})
}

func TestASignInCodeChargesTheAddressTypedWhoeverHoldsIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		none := func(addr string) {
			t.Helper()
			a.auth.WaitAfterAnswer()
			settle()
			if n := countTo(srv, addr); n != 0 {
				t.Fatalf("%d messages to %s", n, addr)
			}
		}
		for i := range 5 {
			codeBegin(a.newClient("198.51.100.20"), fmt.Sprintf("nobody%d@example.test", i)).want(t, 202, "")
		}
		codeBegin(a.newClient("198.51.100.20"), "tang@example.test").want(t, 202, "")
		none("tang@example.test")
		for i := range 3 {
			codeBegin(a.newClient(fmt.Sprintf("203.0.113.%d", i+1)), "late@example.test").want(t, 202, "")
			a.clock.Advance(61 * time.Second)
		}
		a.auth.WaitAfterAnswer()
		verifiedUser(t, a, "late", "late@example.test")
		codeBegin(a.newClient("203.0.113.10"), "late@example.test").want(t, 202, "")
		none("late@example.test")
	})
}

// Asking for resets and codes, which may mail nothing, takes nothing from what
// an address may be sent for another reason: a registration, an invitation, or
// the other of the two.
func TestResetsAndCodesThatMailNothingBlockNoOtherMail(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		ip := 0
		from := func() *client { ip++; return a.newClient(fmt.Sprintf("203.0.113.%d", ip)) }
		spend := func(addr string) {
			t.Helper()
			for range 3 {
				forgot(from(), addr).want(t, 202, "")
				codeBegin(from(), addr).want(t, 202, "")
				a.clock.Advance(61 * time.Second)
			}
			a.auth.WaitAfterAnswer()
			settle()
			if n := countTo(srv, addr); n != 0 {
				t.Fatalf("%d messages to %s", n, addr)
			}
		}
		spend("asked@example.test")
		r := f.admA.do("POST", "/api/admin/members/batch", map[string]any{"rows": []map[string]any{{"user": "asked@example.test", "role": "member"}}}).want(t, 200, "")
		if got := r.body["results"].([]any)[0].(map[string]any)["mail"]; got != "sent" {
			t.Fatalf("the invitation: %v", got)
		}
		spend("new@example.test")
		f.root.putSetting("registration.mode", "open").want(t, 200, "")
		register(from(), "new@example.test").want(t, 202, "")
		lastTo(t, srv, "new@example.test")

		// Codes that are refused to the person leave their reset alone.
		verifiedUser(t, a, "tang", "tang@example.test")
		tid := mustUserID(t, a, "tang")
		f.root.do("PATCH", "/api/users/"+tid, map[string]any{"passkeyRequired": true}).want(t, 200, "")
		if err := store.InsertPasskey(context.Background(), a.st.Q(), store.PasskeyRow{ID: "pk-1", UserID: tid, CredentialID: "Y3JlZA", Credential: `{"id":"Y3JlZA"}`,
			Name: "Key", RPID: "notes.example.test", Created: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			codeBegin(from(), "tang@example.test").want(t, 202, "")
			a.clock.Advance(61 * time.Second)
		}
		a.auth.WaitAfterAnswer()
		settle()
		if n := countTo(srv, "tang@example.test"); n != 0 {
			t.Fatalf("%d codes to a person who must use their passkey", n)
		}
		forgot(from(), "tang@example.test").want(t, 202, "")
		lastTo(t, srv, "tang@example.test")
	})
}

// Mail that only the holder of an account gets is counted where no typed
// request meets it. Otherwise a stranger who asks three times for an address,
// then twice for others, could read in what is left of their own five whether
// the address had been sent any.
func TestMailToAHolderDoesNotShowInAStrangersAllowance(t *testing.T) {
	t.Parallel()
	asks := map[string]func(*client, string) result{
		"reset": func(c *client, addr string) result { return forgot(c, addr) },
		"code": func(c *client, addr string) result {
			c.a.clock.Advance(61 * time.Second) // the wait between two codes of an address
			return codeBegin(c, addr)
		},
		"registration": register,
	}
	// Each sends one message to the address of an account, or to the one it had.
	sends := map[string]func(t *testing.T, a *acc, root *client, name, addr string){
		"notice": func(t *testing.T, a *acc, root *client, name, addr string) {
			verifiedUser(t, a, name, addr)
			a.auth.NoteAccount(context.Background(), userNamed(t, a, name), mail.NoticePasswordChanged, "en")
		},
		"address changed": func(t *testing.T, a *acc, root *client, name, addr string) {
			verifiedUser(t, a, name, addr)
			root.do("PATCH", "/api/users/"+mustUserID(t, a, name), map[string]any{"email": "moved-" + addr, "emailVerified": true}).want(t, 200, "")
		},
		"address added": func(t *testing.T, a *acc, root *client, name, addr string) {
			verifiedUser(t, a, name, addr)
			c := a.newClient("192.0.2." + strings.TrimPrefix(name, "held"))
			c.do("POST", "/api/login", good(name)).want(t, 200, "")
			c.do("POST", "/api/account/emails", map[string]any{"email": "more-" + addr}).want(t, 202, "")
		},
		"welcome": func(t *testing.T, a *acc, root *client, name, addr string) {
			if r := root.do("POST", adminUsers, map[string]any{"username": name, "email": addr}).want(t, 201, ""); r.body["mail"] != "sent" {
				t.Fatal(r.raw)
			}
		},
		"administrator's reset": func(t *testing.T, a *acc, root *client, name, addr string) {
			verifiedUser(t, a, name, addr)
			root.do("POST", "/api/users/"+mustUserID(t, a, name)+"/password-reset", map[string]any{}).want(t, 202, "")
		},
	}
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		n := 0
		// left says whether a stranger still has a message of their own after
		// asking for the address three times and for two that nobody holds.
		left := func(ask func(*client, string) result, addr string) bool {
			t.Helper()
			n++
			ip, own := fmt.Sprintf("198.51.100.%d", 100+n), fmt.Sprintf("eve%d@example.test", n)
			verifiedUser(t, a, fmt.Sprintf("eve%d", n), own)
			for range 3 {
				ask(a.newClient(ip), addr).want(t, 202, "")
			}
			for i := range 2 {
				forgot(a.newClient(ip), fmt.Sprintf("nobody%d-%d@example.test", n, i)).want(t, 202, "")
			}
			forgot(a.newClient(ip), own).want(t, 202, "")
			a.auth.WaitAfterAnswer()
			settle()
			return countTo(srv, own) > 0
		}
		k := 0
		for what, send := range sends {
			for how, ask := range asks {
				k++
				held := fmt.Sprintf("held%d@example.test", k)
				root = a.newClient("") // a fresh sign-in: the clock has moved on
				root.do("POST", "/api/login", good("root")).want(t, 200, "")
				send(t, a, root, fmt.Sprintf("held%d", k), held)
				lastTo(t, srv, held)
				if h, f := left(ask, held), left(ask, fmt.Sprintf("free%d@example.test", k)); h != f || h {
					t.Errorf("%s, then a %s: a message is left with a holder %v, with none %v", what, how, h, f)
				}
			}
		}
	})
}

func register(c *client, addr string) result {
	return c.do("POST", "/api/register", map[string]any{"name": "New", "email": addr, "password": "a brand new password", "acceptTerms": true, "lang": "en"})
}

// The answer to a registration waits for nothing that depends on who holds the
// address: the "you already have an account" message is made after it.
func TestARegistrationAnswersBeforeAnyWorkForTheHolder(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		verifiedUser(t, a, "tang", "tang@example.test")
		release := make(chan struct{})
		auth.FailMail(a.auth, func(kind string) error {
			if kind == mail.KindRegisterDup || kind == mail.KindRegister {
				<-release
			}
			return nil
		})
		var once bool
		free := func() {
			if !once {
				once = true
				close(release)
			}
		}
		defer free()
		for i, addr := range []string{"tang@example.test", "new@example.test"} {
			done := make(chan int, 1)
			go func() {
				r := a.newClient(fmt.Sprintf("203.0.113.%d", i+1)).do("POST", "/api/register", map[string]any{
					"name": "Tang", "email": addr, "password": "a brand new password", "acceptTerms": true, "lang": "en"})
				done <- r.code
			}()
			select {
			case code := <-done:
				if code != 202 {
					t.Fatalf("%s: %d", addr, code)
				}
			case <-time.After(5 * time.Second):
				free()
				t.Fatalf("%s: the answer waited for the holder's work", addr)
			}
		}
		free()
		srv.Wait(2)
	})
}

// An address a provider does not vouch for is never stored, whether an account
// holds it or not: the person adds it themselves.
func TestAnAddressASignInDoesNotVouchForIsNotStored(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "m")
	for _, key := range []string{"free", "held"} {
		f.addUser(key, testidp.Claims{"sub": "s-" + key, "preferred_username": key, "email": key + "@example.test", "email_verified": false, "name": key})
	}
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("m", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		verifiedUser(t, a, "holder", "held@example.test")
		for _, key := range []string{"free", "held"} {
			c := a.newClient("")
			if loc := f.signIn2(t, c, "m", key, map[string]any{}); loc != "/" {
				t.Fatalf("%s: %s", key, loc)
			}
			if u := c.do("GET", "/api/session", nil).want(t, 200, "").user(); u["email"] != nil && u["email"] != "" {
				t.Fatalf("%s: %v", key, u["email"])
			}
			if _, err := store.EmailOwner(context.Background(), a.st.Q(), key+"@example.test"); key == "free" && err == nil {
				t.Fatalf("%s: the address has an owner", key)
			}
		}
	})
}
