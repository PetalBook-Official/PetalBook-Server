package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// claimSetup is a server with mail (and accounts.multipleEmails when multi),
// the verified account bee (bee@example.test) signed in, and squat, which holds
// x@example.test without having proved it.
func claimSetup(t *testing.T, a *acc, multi bool) (root, bee, squat *client, srv *mailtest.Server) {
	t.Helper()
	srv = fakeMail(t)
	root = a.setup("root", pw)
	enableMail(t, root, srv)
	if multi {
		root.putSetting("accounts.multipleEmails", true).want(t, 200, "")
	}
	verifiedUser(t, a, "bee", "bee@example.test")
	bee = a.newClient("")
	bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
	squat = a.addUser("squat", pw, "member")
	squat.do("PATCH", "/api/account", map[string]any{"email": "x@example.test"}).want(t, 200, "")
	return root, bee, squat, srv
}

// An address another account holds unverified is not refused by PATCH: a link
// goes to it, the account keeps its own address, and following the link makes
// the address the account's primary one, taken from the account that held it.
func TestPatchToAnAddressHeldUnverifiedWaitsForItsLink(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		multi := multi
		name := "single"
		if multi {
			name = "multiple"
		}
		t.Run(name, func(t *testing.T) {
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				root, bee, squat, srv := claimSetup(t, a, multi)
				r := bee.do("PATCH", "/api/account", map[string]any{"email": "x@example.test"}).want(t, 200, "")
				if got := r.body["emailPending"]; got != "x@example.test" {
					t.Fatalf("emailPending = %v", got)
				}
				if u := r.user(); u["email"] != "bee@example.test" || u["emailVerified"] != true {
					t.Fatalf("the account changed before the proof: %v", u)
				}
				m := lastTo(t, srv, "x@example.test")
				tok := m.Token(t)
				if !strings.Contains(m.Subject, "Confirm") || !strings.Contains(m.Text, "bee") {
					t.Fatalf("%+v", m)
				}
				if acct := bee.do("GET", "/api/account", nil).want(t, 200, ""); acct.body["emailPending"] != "x@example.test" || acct.user()["email"] != "bee@example.test" {
					t.Fatalf("%v", acct.body)
				}
				// Nothing moved yet.
				if squat.do("GET", "/api/account", nil).user()["email"] != "x@example.test" {
					t.Fatal("the holder lost the address before the proof")
				}
				a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
				acct := bee.do("GET", "/api/account", nil).want(t, 200, "")
				if u := acct.user(); u["email"] != "x@example.test" || u["emailVerified"] != true {
					t.Fatalf("%v", u)
				}
				if _, ok := acct.body["emailPending"]; ok {
					t.Fatalf("still pending: %v", acct.body)
				}
				if squat.do("GET", "/api/account", nil).user()["email"] != "" {
					t.Fatal("the unverified holder kept the address")
				}
				u, row, err := store.UserByVerifiedEmail(context.Background(), a.st.Q(), "x@example.test")
				if err != nil || u.Username != "bee" || !row.Primary {
					t.Fatalf("%v %v %v", u, row, err)
				}
				emails := emailsOf(t, bee)
				if multi {
					if emails["bee@example.test"] == nil || emails["bee@example.test"]["primary"] == true || emails["x@example.test"]["primary"] != true {
						t.Fatalf("the old primary stays as another address: %v", emails)
					}
				} else if len(emails) != 1 || emails["x@example.test"] == nil || rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE email = ?`, "bee@example.test") != 0 {
					t.Fatalf("the old address goes: %v", emails)
				}
				// The old address is told, the holder is told, the change is audited.
				lastTo(t, srv, "bee@example.test")
				if n := len(auditKinds(t, root, "email_released")); n != 1 {
					t.Fatalf("email_released: %d", n)
				}
				if n := len(auditKinds(t, root, "user_changed")); n != 2 { // squat's own change of address, then bee's
					t.Fatalf("user_changed: %d", n)
				}
				if n := len(auditKinds(t, root, "email_added")); n != 1 {
					t.Fatalf("email_added: %d", n)
				}
				a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 404, "not_found")
			})
		})
	}
}

// An address another account holds verified stays 409 email_taken, and so does
// one held unverified while mail is off (nothing can prove it).
func TestPatchToAVerifiedOrUnprovableAddressIsStill409(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, _, srv := claimSetup(t, a, false)
		verifiedUser(t, a, "vee", "vee@example.test")
		n := len(srv.Messages())
		bee.do("PATCH", "/api/account", map[string]any{"email": "VEE@example.test"}).want(t, 409, "email_taken")
		if got := bee.do("GET", "/api/account", nil).want(t, 200, ""); got.body["emailPending"] != nil || got.user()["email"] != "bee@example.test" {
			t.Fatalf("%v", got.body)
		}
		srv.Quiet(100 * time.Millisecond)
		if len(srv.Messages()) != n {
			t.Fatal("a link went to the holder's address")
		}
	})
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, bee, _, _ := claimSetup(t, a, false)
		root.do("PUT", "/api/admin/mail", map[string]any{"enabled": false}).want(t, 200, "")
		bee.do("PATCH", "/api/account", map[string]any{"email": "x@example.test"}).want(t, 409, "email_taken")
	})
}

// A later PATCH replaces or withdraws the pending claim (there is one), a free
// address is set at once as before, and a holder that proved the address first
// wins.
func TestAPendingPrimaryClaimIsReplacedWithdrawnOrLost(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		multi := multi
		t.Run(map[bool]string{false: "single", true: "multiple"}[multi], func(t *testing.T) {
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				_, bee, squat, srv := claimSetup(t, a, multi)
				other := a.addUser("other", pw, "member")
				other.do("PATCH", "/api/account", map[string]any{"email": "z@example.test"}).want(t, 200, "")
				bee.do("PATCH", "/api/account", map[string]any{"email": "x@example.test"}).want(t, 200, "")
				first := lastTo(t, srv, "x@example.test").Token(t)
				// Another claim replaces the first: its link stops working.
				r := bee.do("PATCH", "/api/account", map[string]any{"email": "z@example.test"}).want(t, 200, "")
				if r.body["emailPending"] != "z@example.test" {
					t.Fatalf("%v", r.body)
				}
				second := lastTo(t, srv, "z@example.test").Token(t)
				anon := a.newClient("")
				anon.do("POST", "/api/email/confirm", map[string]any{"token": first}).want(t, 404, "not_found")
				// The current address again withdraws it.
				r = bee.do("PATCH", "/api/account", map[string]any{"email": "bee@example.test"}).want(t, 200, "")
				if _, ok := r.body["emailPending"]; ok || r.user()["email"] != "bee@example.test" {
					t.Fatalf("%v", r.body)
				}
				anon.do("POST", "/api/email/confirm", map[string]any{"token": second}).want(t, 404, "not_found")
				if bee.do("GET", "/api/account", nil).body["emailPending"] != nil {
					t.Fatal("still pending")
				}
				// The holder proves the address before the link is followed: it stays theirs.
				n := len(srv.Messages())
				bee.do("PATCH", "/api/account", map[string]any{"email": "x@example.test"}).want(t, 200, "")
				if got := srv.Wait(n + 1); got[len(got)-1].To != "x@example.test" {
					t.Fatalf("%+v", got[len(got)-1])
				}
				late := srv.Messages()[n].Token(t)
				if err := store.SetEmailRowVerified(context.Background(), a.st.Q(), mustUserID(t, a, "squat"), "x@example.test", true, ""); err != nil {
					t.Fatal(err)
				}
				anon.do("POST", "/api/email/confirm", map[string]any{"token": late}).want(t, 409, "email_taken")
				if u := bee.do("GET", "/api/account", nil).user(); u["email"] != "bee@example.test" {
					t.Fatalf("%v", u)
				}
				if squat.do("GET", "/api/account", nil).user()["email"] != "x@example.test" {
					t.Fatal("the holder lost a proved address")
				}
				// A free address is set at once, with no link.
				r = bee.do("PATCH", "/api/account", map[string]any{"email": "free@example.test"}).want(t, 200, "")
				if _, ok := r.body["emailPending"]; ok || r.user()["email"] != "free@example.test" || r.user()["emailVerified"] != false {
					t.Fatalf("%v", r.body)
				}
			})
		})
	}
}

// The link goes to an address someone typed: it is held to the address's cap,
// and a refusal changes nothing.
func TestAPrimaryClaimIsRateLimited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, _, _ := claimSetup(t, a, false)
		for _, nm := range []string{"One", "Two", "Three"} {
			bee.do("PATCH", "/api/account", map[string]any{"name": nm, "email": "x@example.test"}).want(t, 200, "")
		}
		bee.do("PATCH", "/api/account", map[string]any{"name": "Four", "email": "x@example.test"}).want(t, 429, "rate_limited")
		if u := bee.do("GET", "/api/account", nil).user(); u["name"] != "Three" {
			t.Fatalf("a refused request changed the name: %v", u["name"])
		}
	})
}
