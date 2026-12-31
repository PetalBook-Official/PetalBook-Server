package api_test

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail/mailtest"
)

// An address a person types for themselves is pending until its link is
// followed, whoever holds it, and nothing they are answered or shown says
// whether somebody does.

const typedX = "x@example.test"

// The states another account can hold the typed address in.
var holderStates = []string{"free", "verified", "unverified", "deleted"}

func holdAs(t *testing.T, a *acc, state, email string) {
	t.Helper()
	switch state {
	case "verified":
		verifiedUser(t, a, "holder", email)
	case "unverified", "deleted":
		unverifiedUser(t, a, "holder", email)
	}
	if state == "deleted" {
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE users SET deleted_at = ? WHERE username = ?`, a.clock.Now().UnixMilli(), "holder"); err != nil {
			t.Fatal(err)
		}
	}
}

// beeWithMail is a server with mail and bee (bee@example.test, verified) signed in.
func beeWithMail(t *testing.T, a *acc) (root, bee *client, srv *mailtest.Server) {
	t.Helper()
	srv = fakeMail(t)
	root = a.setup("root", pw)
	enableMail(t, root, srv)
	verifiedUser(t, a, "bee", "bee@example.test")
	bee = a.newClient("")
	bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
	return root, bee, srv
}

// shownAccount is what bee reads of their addresses, without the times.
func shownAccount(t *testing.T, c *client) string {
	t.Helper()
	r := c.do("GET", "/api/account", nil).want(t, 200, "")
	var l []map[string]any
	for _, x := range r.body["emails"].([]any) {
		m := x.(map[string]any)
		delete(m, "created")
		l = append(l, m)
	}
	u := r.user()
	b, err := json.Marshal([]any{l, u["email"], u["emailVerified"], r.body["emailPending"]})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func subjectsTo(srv *mailtest.Server, to string) []string {
	var out []string
	for _, m := range srv.Messages() {
		if m.To == to {
			out = append(out, m.Subject)
		}
	}
	slices.Sort(out)
	return out
}

// seen is everything the person who typed the address gets to see.
type seen struct {
	steps []string
	note  []string
}

func (s *seen) add(label string, r result) {
	b, _ := json.Marshal(r.body)
	s.steps = append(s.steps, label+" "+strconv.Itoa(r.resp.StatusCode)+" "+string(b))
}

// checkTypedMail is the message of an address somebody typed: to one another
// account holds, it says so, with no link and no name; to any other, a link.
func checkTypedMail(t *testing.T, srv *mailtest.Server, state string) {
	t.Helper()
	m := lastTo(t, srv, typedX)
	link := strings.Contains(m.Text, "/verify-email#")
	switch state {
	case "verified", "deleted":
		if link || !strings.Contains(m.Text, "already belongs to an account") {
			t.Fatalf("%s: %+v", state, m)
		}
		for _, name := range []string{"bee", "holder", "root"} {
			if strings.Contains(strings.ReplaceAll(m.Text+m.Subject, "been", ""), name) {
				t.Fatalf("%s: the message names %q: %+v", state, name, m)
			}
		}
	default:
		if !link {
			t.Fatalf("%s: no link: %+v", state, m)
		}
	}
}

func TestAnAddedAddressIsPendingWhoeverHoldsIt(t *testing.T) {
	t.Parallel()
	var first *seen
	var firstState string
	for _, state := range holderStates {
		t.Run(state, func(t *testing.T) {
			eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
				_, bee, srv := beeWithMail(t, a)
				holdAs(t, a, state, typedX)
				got := &seen{}
				body := map[string]any{"email": typedX}
				got.add("add", bee.do("POST", "/api/account/emails", body))
				got.steps = append(got.steps, shownAccount(t, bee))
				checkTypedMail(t, srv, state)
				lastTo(t, srv, "bee@example.test")
				got.note = subjectsTo(srv, "bee@example.test")
				if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails e JOIN users u ON u.id = e.user_id WHERE u.username = 'bee'`); n != 1 {
					t.Fatalf("a row was made: %d", n)
				}
				got.add("again", bee.do("POST", "/api/account/emails", body))
				got.add("resend", bee.do("POST", "/api/account/emails/verify", body))
				srv.Wait(3)
				checkTypedMail(t, srv, state)
				got.steps = append(got.steps, shownAccount(t, bee))
				got.add("remove", bee.do("DELETE", "/api/account/emails/x%40example.test", nil))
				got.steps = append(got.steps, shownAccount(t, bee))
				if !strings.Contains(got.steps[1], `"pending":true`) {
					t.Fatalf("not pending: %v", got.steps)
				}
				if first == nil {
					first, firstState = got, state
					return
				}
				if !slices.Equal(first.steps, got.steps) || !slices.Equal(first.note, got.note) {
					t.Fatalf("%s differs from %s:\n%v %v\n%v %v", state, firstState, got.steps, got.note, first.steps, first.note)
				}
			})
		})
	}
}

func TestATypedPrimaryIsPendingWhoeverHoldsIt(t *testing.T) {
	t.Parallel()
	for _, multi := range []bool{false, true} {
		var first *seen
		var firstState string
		for _, state := range holderStates {
			t.Run(strconv.FormatBool(multi)+"/"+state, func(t *testing.T) {
				eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
					root, bee, srv := beeWithMail(t, a)
					if !multi {
						root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
					}
					holdAs(t, a, state, typedX)
					got := &seen{}
					r := bee.do("PATCH", "/api/account", map[string]any{"email": typedX}).want(t, 200, "")
					if r.body["emailPending"] != typedX || r.user()["email"] != "bee@example.test" || r.user()["emailVerified"] != true {
						t.Fatalf("%v", r.body)
					}
					got.steps = append(got.steps, r.body["emailPending"].(string), shownAccount(t, bee))
					checkTypedMail(t, srv, state)
					lastTo(t, srv, "bee@example.test")
					got.note = subjectsTo(srv, "bee@example.test")
					if multi {
						got.add("resend", bee.do("POST", "/api/account/emails/verify", map[string]any{"email": typedX}).want(t, 202, ""))
						srv.Wait(3)
						checkTypedMail(t, srv, state)
						got.add("remove", bee.do("DELETE", "/api/account/emails/x%40example.test", nil).want(t, 204, ""))
						got.steps = append(got.steps, shownAccount(t, bee))
						if strings.Contains(got.steps[len(got.steps)-1], typedX) {
							t.Fatalf("still listed: %v", got.steps)
						}
					}
					if first == nil {
						first, firstState = got, state
						return
					}
					if !slices.Equal(first.steps, got.steps) || !slices.Equal(first.note, got.note) {
						t.Fatalf("%s differs from %s:\n%v %v\n%v %v", state, firstState, got.steps, got.note, first.steps, first.note)
					}
				})
			})
		}
	}
}

// Another account that proves the address meanwhile changes nothing the person
// who typed it sees, and nobody is told. The link, followed, says it is taken.
func TestAPendingAddressOutlivesAnothersProof(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, srv := beeWithMail(t, a)
		bee.do("POST", "/api/account/emails", map[string]any{"email": typedX}).want(t, 202, "")
		tok := lastTo(t, srv, typedX).Token(t)
		before := shownAccount(t, bee)
		lastTo(t, srv, "bee@example.test")
		srv.Quiet(100 * time.Millisecond)
		mails := countTo(srv, "bee@example.test")
		verifiedUser(t, a, "vee", typedX)
		if after := shownAccount(t, bee); after != before {
			t.Fatalf("%s\n%s", before, after)
		}
		srv.Quiet(100 * time.Millisecond)
		if countTo(srv, "bee@example.test") != mails || rowCount(t, a, `SELECT COUNT(*) FROM notifications n JOIN users u ON u.id = n.user_id WHERE u.username = 'bee'`) != 0 {
			t.Fatal("bee was told")
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 409, "email_taken")
	})
}

// With mail off nothing can be proved: a typed address is refused alike,
// whoever holds it, and a site administrator sets it.
func TestMailOffRefusesEveryTypedAddressAlike(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, bee, _ := beeWithMail(t, a)
		holdAs(t, a, "verified", "v@example.test")
		unverifiedUser(t, a, "squat", "u@example.test")
		root.do("PUT", "/api/admin/mail", map[string]any{"enabled": false}).want(t, 200, "")
		var bodies []string
		for _, e := range []string{"free@example.test", "v@example.test", "u@example.test"} {
			for _, r := range []result{
				bee.do("PATCH", "/api/account", map[string]any{"email": e, "name": "Other"}),
				bee.do("POST", "/api/account/emails", map[string]any{"email": e}),
			} {
				r.want(t, 409, "mail_not_configured")
				b, _ := json.Marshal(r.body)
				bodies = append(bodies, string(b))
			}
		}
		if bodies[0] != bodies[2] || bodies[0] != bodies[4] || bodies[1] != bodies[3] || bodies[1] != bodies[5] {
			t.Fatalf("%v", bodies)
		}
		u := bee.do("GET", "/api/account", nil).want(t, 200, "").user()
		if u["email"] != "bee@example.test" || u["name"] == "Other" {
			t.Fatalf("a part was saved: %v", u)
		}
		// The current address again, and removing it, are not refused for mail.
		bee.do("PATCH", "/api/account", map[string]any{"email": "bee@example.test"}).want(t, 200, "")
		// A site administrator sets it.
		id := bee.do("GET", "/api/account", nil).user()["id"].(string)
		root.do("PATCH", "/api/users/"+id, map[string]any{"email": "set@example.test", "emailMode": "mark"}).want(t, 200, "")
	})
}

func TestPendingAddressesCountTowardsTheLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, _ := beeWithMail(t, a)
		verifiedUser(t, a, "vee", "a0@example.test")
		for i := range 9 {
			if i%4 == 0 {
				a.clock.Advance(time.Hour + time.Minute)
				bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
			}
			bee.do("POST", "/api/account/emails", map[string]any{"email": "a" + strconv.Itoa(i) + "@example.test"}).want(t, 202, "")
		}
		bee.do("POST", "/api/account/emails", map[string]any{"email": "more@example.test"}).want(t, 409, "email_limit")
		bee.do("PATCH", "/api/account", map[string]any{"email": "more@example.test"}).want(t, 409, "email_limit")
		// One of those waiting becomes the primary one asked for: it has its place.
		bee.do("PATCH", "/api/account", map[string]any{"email": "a0@example.test"}).want(t, 200, "")
		if n := len(emailsOf(t, bee)); n != 9 {
			t.Fatalf("%d listed", n)
		}
	})
}

// The messages of a person's own addresses are counted apart from what a
// registration or a reset reads, so that neither tells which address an
// account has.
func TestOwnVerificationDoesNotUseTheAllowanceARegistrationReads(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		openRegistration(t, root, srv)
		unverifiedUser(t, a, "bee", "bee@example.test")
		bee := a.newClient("")
		bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
		for range 3 {
			bee.do("POST", "/api/account/email/verify", nil).want(t, 202, "")
		}
		bee.do("POST", "/api/account/email/verify", nil).want(t, 429, "rate_limited")
		srv.Wait(3)
		reg(a.newClient(""), map[string]any{"email": "bee@example.test"}).want(t, 202, "")
		srv.Wait(4)
	})
}

// A limit of an address over everybody who types it is never reported.
func TestTheLimitOfAnAddressOverAllCallersIsSilent(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, bee, srv := beeWithMail(t, a)
		bee.from("198.51.100.21")
		cee := a.addUser("cee", pw, "member").from("198.51.100.22")
		dee := a.addUser("dee", pw, "member").from("198.51.100.23")
		body := map[string]any{"email": typedX}
		cee.do("POST", "/api/account/emails", body).want(t, 202, "")
		first := lastTo(t, srv, typedX).Token(t)
		for _, c := range []*client{bee, dee} {
			c.do("POST", "/api/account/emails", body).want(t, 202, "")
			c.do("POST", "/api/account/emails/verify", body).want(t, 202, "")
		}
		bee.do("POST", "/api/account/emails/verify", body).want(t, 202, "")
		// Past the limit: answered alike, nothing is sent, and the link in the
		// message that was sent keeps working.
		cee.do("POST", "/api/account/emails/verify", body).want(t, 202, "")
		dee.do("POST", "/api/account/emails/verify", body).want(t, 202, "")
		mailsTo(t, srv, typedX, 6)
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": first}).want(t, 204, "")
	})
}

// Following the link of a new primary address keeps the old one only when the
// person holds it verified.
func TestAnUnverifiedPrimaryIsReplaced(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		unverifiedUser(t, a, "bee", "old@example.test")
		bee := a.newClient("")
		bee.do("POST", "/api/login", good("bee")).want(t, 200, "")
		bee.do("POST", "/api/account/emails", map[string]any{"email": "other@example.test"}).want(t, 202, "")
		bee.do("PATCH", "/api/account", map[string]any{"email": typedX}).want(t, 200, "")
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": lastTo(t, srv, typedX).Token(t)}).want(t, 204, "")
		l := emailsOf(t, bee)
		if len(l) != 2 || l[typedX]["primary"] != true || l["other@example.test"]["pending"] != true {
			t.Fatalf("%v", l)
		}
	})
}
