package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

// The limits of a person's own addresses: nobody can use up another's, and a
// request over one changes nothing.

// from gives the client an address of its own.
func (c *client) from(ip string) *client {
	c.ip = ip
	return c
}

// mailsTo waits until n messages to an address were sent, and that no more follow.
func mailsTo(t *testing.T, srv *mailtest.Server, to string, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); countTo(srv, to) < n && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := countTo(srv, to); got != n {
		t.Fatalf("%d messages to %s, want %d", got, to, n)
	}
}

func TestOneAccountCannotUseUpAnAddressForOthers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, srv := beeWithMail(t, a)
		bee.from("198.51.100.21")
		mal := a.addUser("mal", pw, "member").from("198.51.100.22")
		unverifiedUser(t, a, "vee", "v@example.test")
		vee := a.newClient("198.51.100.23")
		body := map[string]any{"email": typedX}
		sent := 0
		for hour := range 3 {
			for _, c := range []struct {
				c    *client
				name string
			}{{bee, "bee"}, {mal, "mal"}, {vee, "vee"}} {
				c.c.do("POST", "/api/login", good(c.name)).want(t, 200, "")
			}
			// All that one account may ask for.
			for i := range 3 {
				path := "/api/account/emails/verify"
				if hour == 0 && i == 0 {
					path = "/api/account/emails"
				}
				mal.do("POST", path, body).want(t, 202, "")
			}
			mal.do("POST", "/api/account/emails/verify", body).want(t, 429, "rate_limited")
			sent += 3
			mailsTo(t, srv, typedX, sent)
			path := "/api/account/emails/verify"
			if hour == 0 {
				path = "/api/account/emails"
			}
			bee.do("POST", path, body).want(t, 202, "")
			sent++
			mailsTo(t, srv, typedX, sent)
			a.clock.Advance(time.Hour + time.Minute)
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": lastTo(t, srv, typedX).Token(t)}).want(t, 204, "")
		if emailsOf(t, bee)[typedX]["verified"] != true {
			t.Fatal("bee could not add the address")
		}
		// Nor can it keep somebody from proving the address they have.
		mal.do("POST", "/api/login", good("mal")).want(t, 200, "")
		mal.do("POST", "/api/account/emails", map[string]any{"email": "v@example.test"}).want(t, 202, "")
		for range 2 {
			mal.do("POST", "/api/account/emails/verify", map[string]any{"email": "v@example.test"}).want(t, 202, "")
		}
		mailsTo(t, srv, "v@example.test", 3)
		vee.do("POST", "/api/login", good("vee")).want(t, 200, "")
		vee.do("POST", "/api/account/email/verify", nil).want(t, 202, "")
		mailsTo(t, srv, "v@example.test", 4)
	})
}

// useUp has other accounts ask for all the messages an address gets in an hour,
// of which it had one already.
func useUp(t *testing.T, a *acc, srv *mailtest.Server, email string) int {
	t.Helper()
	body := map[string]any{"email": email}
	for name, ip := range map[string]string{"cee": "198.51.100.31", "dee": "198.51.100.32"} {
		c := a.addUser(name, pw, "member").from(ip)
		c.do("POST", "/api/account/emails", body).want(t, 202, "")
		for range 2 {
			c.do("POST", "/api/account/emails/verify", body).want(t, 202, "")
		}
	}
	mailsTo(t, srv, email, 6)
	return 6
}

// A primary address typed again while the address may have no message: the
// answer is the usual one, and the link that was sent keeps working.
func TestAPrimaryTypedAgainKeepsItsLinkWhenNoneMayGo(t *testing.T) {
	t.Parallel()
	for _, first := range []string{"primary", "added"} {
		for _, again := range []string{typedX, "X@example.test"} {
			t.Run(first+"/"+again, func(t *testing.T) {
				eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
					_, bee, srv := beeWithMail(t, a)
					bee.from("198.51.100.21")
					if first == "primary" {
						bee.do("PATCH", "/api/account", map[string]any{"email": typedX}).want(t, 200, "")
					} else {
						// Another address waits as the primary one: it is replaced, as ever.
						bee.do("PATCH", "/api/account", map[string]any{"email": "other@example.test"}).want(t, 200, "")
						bee.do("POST", "/api/account/emails", map[string]any{"email": typedX}).want(t, 202, "")
					}
					tok := lastTo(t, srv, typedX).Token(t)
					n := useUp(t, a, srv, typedX)
					r := bee.do("PATCH", "/api/account", map[string]any{"email": again}).want(t, 200, "")
					if r.body["emailPending"] != again {
						t.Fatalf("%v", r.body)
					}
					mailsTo(t, srv, typedX, n)
					if again != typedX && countTo(srv, again) != 0 {
						t.Fatal("a message went")
					}
					if n := rowCount(t, a, `SELECT COUNT(*) FROM email_tokens e JOIN users u ON u.id = e.user_id WHERE u.username = 'bee'`); n != 1 {
						t.Fatalf("%d links wait", n)
					}
					a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
					u := bee.do("GET", "/api/account", nil).want(t, 200, "").user()
					if u["email"] != again || u["emailVerified"] != true {
						t.Fatalf("%v", u)
					}
				})
			})
		}
	}
}

// A new primary address over the limits is refused with nothing changed: what
// waited before still waits, and its link works.
func TestAPrimaryOverTheLimitsChangesNothing(t *testing.T) {
	t.Parallel()
	const typedY = "y@example.test"
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, srv := beeWithMail(t, a)
		bee.do("PATCH", "/api/account", map[string]any{"email": typedX}).want(t, 200, "")
		bee.do("POST", "/api/account/emails", map[string]any{"email": typedY}).want(t, 202, "")
		x, y := lastTo(t, srv, typedX).Token(t), lastTo(t, srv, typedY).Token(t)
		cee := a.addUser("cee", pw, "member") // behind the same address
		for _, e := range []string{"c1@example.test", "c2@example.test", "c3@example.test"} {
			cee.do("POST", "/api/account/emails", map[string]any{"email": e}).want(t, 202, "")
		}
		before := shownAccount(t, bee)
		bee.do("PATCH", "/api/account", map[string]any{"email": typedY, "name": "Other", "username": "other", "lang": "zh-CN"}).want(t, 429, "rate_limited")
		if after := shownAccount(t, bee); after != before {
			t.Fatalf("%s\n%s", before, after)
		}
		if u := bee.do("GET", "/api/account", nil).want(t, 200, "").user(); u["name"] == "Other" || u["username"] != "bee" || u["lang"] == "zh-CN" {
			t.Fatalf("a part was saved: %v", u)
		}
		for _, tok := range []string{y, x} {
			a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		}
		if l := emailsOf(t, bee); l[typedX]["primary"] != true || l[typedY]["verified"] != true {
			t.Fatalf("%v", l)
		}
	})
}

// A name that was saved is looked at by the filter, whatever becomes of the
// address in the same request.
func TestAFlaggedNameWithARefusedAddressIsReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, bee, _ := beeWithMail(t, a)
		addWords(t, root, "", "flag", "zzflag", "zzother")
		reports := func(want ...string) {
			t.Helper()
			a.h.WaitPublic()
			var got []string
			for _, r := range filterReportsOf(t, root) {
				got = append(got, entriesOfReport(r)...)
			}
			if strings.Join(got, " ") != strings.Join(want, " ") {
				t.Fatalf("reported %v, want %v", got, want)
			}
		}
		body := map[string]any{"email": typedX}
		for range 3 {
			bee.do("PATCH", "/api/account", body).want(t, 200, "")
		}
		bee.do("PATCH", "/api/account", map[string]any{"email": typedX, "name": "Miss zzflag"}).want(t, 429, "rate_limited")
		if u := bee.do("GET", "/api/account", nil).want(t, 200, "").user(); u["name"] == "Miss zzflag" {
			t.Fatal("the name was saved with a refusal")
		}
		reports()
		// The queue refuses the link after the rest was stored.
		a.clock.Advance(time.Hour + time.Minute)
		bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
		auth.FailMail(a.auth, func(kind string) error {
			if kind == mail.KindEmailClaimPrimary {
				return mail.ErrQueueFull
			}
			return nil
		})
		bee.do("PATCH", "/api/account", map[string]any{"email": typedX, "name": "Miss zzflag"}).want(t, 503, "unavailable")
		if u := bee.do("GET", "/api/account", nil).want(t, 200, "").user(); u["name"] != "Miss zzflag" {
			t.Fatalf("%v", u)
		}
		reports("zzflag")
		bee.do("PATCH", "/api/account", map[string]any{"email": typedX, "username": "zzother-b"}).want(t, 503, "unavailable")
		reports("zzflag", "zzother")
	})
}
