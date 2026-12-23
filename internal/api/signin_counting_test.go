package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Wrong passwords are counted by what was typed. An account's username and its
// address have a count each, so failures against one never show on the other:
// the answers to somebody who tries a username and an address say nothing of
// whether they are one person's, for each scope of the lock and from one
// network address or two.
func TestFailedSignInsDoNotTellWhoseAddressItIs(t *testing.T) {
	t.Parallel()
	for _, scope := range []string{"ip_account", "account", "ip"} {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				admin := a.setup("root-1", pw)
				admin.putSetting("signin.lockout.enabled", true).want(t, 200, "")
				admin.putSetting("signin.lockout.scope", scope).want(t, 200, "")
				admin.putSetting("signin.maxFailures", 4).want(t, 200, "")
				for _, n := range []string{"ann", "bob", "cid", "dora"} {
					a.addUser(n, pw, "member")
					if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), mustUserID(t, a, n), n+"@mail.example", true, "", store.PrimaryOpts{}); err != nil {
						t.Fatal(err)
					}
				}
				net := 0
				// transcript is every answer to wrong passwords for the name and then the
				// address, and then for the name again.
				transcript := func(name, address string, twoNets bool) string {
					net += 2
					first, second := a.newClient(fmt.Sprintf("203.0.113.%d", net)), a.newClient(fmt.Sprintf("203.0.113.%d", net+1))
					if !twoNets {
						second = first
					}
					var b strings.Builder
					try := func(c *client, id string) {
						r := c.do("POST", "/api/login", bad(id))
						fmt.Fprintf(&b, "%d %s %s\n", r.code, r.resp.Header.Get("Retry-After"), r.raw)
					}
					for range 3 {
						try(first, name)
					}
					for range 5 {
						try(second, address)
					}
					try(first, name)
					try(first, name)
					return b.String()
				}
				for _, twoNets := range []bool{true, false} {
					own := transcript("ann", "Ann@mail.example", twoNets)
					others := transcript("bob", "dora@mail.example", twoNets)
					nobodys := transcript("cid", "nobody@mail.example", twoNets)
					nobody := transcript("no-such-name", "no-one@mail.example", twoNets)
					if own != others || own != nobodys || own != nobody {
						t.Fatalf("two networks %v: the answers differ\nthe person's own address:\n%s\nsomebody else's:\n%s\nnobody's:\n%s\nnobody at all:\n%s", twoNets, own, others, nobodys, nobody)
					}
					a.clock.Advance(24 * time.Hour)
				}
			})
		})
	}
}

// One address typed in different ways is one count, and a new password ends the
// counts of the username and of the address both.
func TestAnAddressIsCountedInTheFormItIsCompared(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		admin := a.setup("root-1", pw)
		enableMail(t, admin, srv)
		admin.putSetting("signin.lockout.enabled", true).want(t, 200, "")
		admin.putSetting("signin.lockout.scope", "account").want(t, 200, "")
		admin.putSetting("signin.maxFailures", 3).want(t, 200, "")
		a.addUser("ann", pw, "member")
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), mustUserID(t, a, "ann"), "ann@mail.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		n := 0
		try := func(id string) result {
			n++
			return a.newClient(fmt.Sprintf("203.0.113.%d", n)).do("POST", "/api/login", bad(id))
		}
		try("ann@mail.example").want(t, 401, "")
		try(" ANN@Mail.Example ").want(t, 401, "")
		try("Ann@mail.example.").want(t, 429, "rate_limited")
		for _, c := range []int{401, 401, 429} {
			try("ann").want(t, c, "")
		}
		for _, id := range []string{"ann", "ann@mail.example"} {
			a.newClient("203.0.113.200").do("POST", "/api/login", map[string]any{"identifier": id, "password": pw}).want(t, 429, "rate_limited")
		}
		// A new password by a mailed link ends both counts.
		forgot(a.newClient("203.0.113.201"), "ann").want(t, 202, "")
		const fresh = "a new password 42"
		a.newClient("203.0.113.201").do("POST", "/api/password/reset", map[string]any{"token": srv.Wait(1)[0].Token(t), "password": fresh}).want(t, 204, "")
		for _, id := range []string{"ann", "ann@mail.example"} {
			a.newClient("203.0.113.202").do("POST", "/api/login", map[string]any{"identifier": id, "password": fresh}).want(t, 200, "")
		}
	})
}
