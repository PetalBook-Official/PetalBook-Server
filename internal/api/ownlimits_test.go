package api_test

import (
	"testing"
	"time"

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
