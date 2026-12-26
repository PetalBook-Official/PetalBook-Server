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
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// emailsOf is the addresses GET /api/account shows, by address.
func emailsOf(t *testing.T, c *client) map[string]map[string]any {
	t.Helper()
	r := c.do("GET", "/api/account", nil).want(t, 200, "")
	out := map[string]map[string]any{}
	l, _ := r.body["emails"].([]any)
	for _, x := range l {
		m := x.(map[string]any)
		out[m["email"].(string)] = m
	}
	return out
}

// multiSetup is a server with mail and tang (primary
// tang@example.test, verified) signed in.
func multiSetup(t *testing.T, a *acc) (root, tang *client, srv *mailtest.Server) {
	t.Helper()
	srv = fakeMail(t)
	root = a.setup("root", pw)
	enableMail(t, root, srv)
	verifiedUser(t, a, "tang", "tang@example.test")
	tang = a.newClient("")
	tang.do("POST", "/api/login", good("tang")).want(t, 200, "")
	return root, tang, srv
}

// addAndConfirm adds an address and follows the link sent to it.
func addAndConfirm(t *testing.T, a *acc, c *client, srv *mailtest.Server, email string) {
	t.Helper()
	n := len(srv.Messages())
	c.do("POST", "/api/account/emails", map[string]any{"email": email}).want(t, 202, "")
	var tok string
	for _, m := range srv.Wait(n + 1)[n:] {
		if m.To == email {
			tok = m.Token(t)
		}
	}
	if tok == "" {
		tok = lastTo(t, srv, email).Token(t)
	}
	a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
}

// More than one address is on by default; an administrator turns it off for the
// site, and then the routes of it are closed.
func TestMoreThanOneAddressIsOnByDefaultAndCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		c := a.newClient("")
		c.do("POST", "/api/login", good("tang")).want(t, 200, "")
		feature := func(want bool) {
			t.Helper()
			if got := c.do("GET", "/api/settings", nil).want(t, 200, "").body["features"].(map[string]any)["accounts.multipleEmails"]; got != want {
				t.Fatalf("the feature is %v, want %v", got, want)
			}
		}
		feature(true)
		addAndConfirm(t, a, c, srv, "one@example.test")
		if got := emailsOf(t, c); len(got) != 2 || got["one@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		feature(false)
		r := c.do("POST", "/api/account/emails", map[string]any{"email": "two@example.test"}).want(t, 403, "feature_off")
		if r.body["feature"] != "accounts.multipleEmails" {
			t.Fatalf("%v", r.body)
		}
		c.do("DELETE", "/api/account/emails/"+url.PathEscape("two@example.test"), nil).want(t, 403, "feature_off")
		c.do("POST", "/api/account/emails/primary", map[string]any{"email": "two@example.test"}).want(t, 403, "feature_off")
		c.do("POST", "/api/account/emails/verify", map[string]any{"email": "two@example.test"}).want(t, 403, "feature_off")
		got := emailsOf(t, c)
		if len(got) != 1 || got["tang@example.test"]["primary"] != true || got["tang@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
	})
}

// An organisation turns it off for the sessions opened in it, and in no other.
func TestAnOrganisationTurnsSeveralAddressesOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		enableMail(t, f.root, fakeMail(t))
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/accounts.multipleEmails", map[string]any{"value": false}).want(t, 200, "")
		f.memB.do("POST", "/api/account/emails", map[string]any{"email": "b@example.test"}).want(t, 403, "feature_off")
		f.memA.do("POST", "/api/account/emails", map[string]any{"email": "a@example.test"}).want(t, 202, "")
	})
}

// An account without an address (the first administrator, one made with a
// username alone) has the first address it proves as its primary one: there is
// no other for notices, and nothing would say that one is missing.
func TestTheFirstAddressProvedIsThePrimaryOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		c := a.addUser("li", pw, "member")
		addAndConfirm(t, a, c, srv, "li@example.test")
		if got := emailsOf(t, c); len(got) != 1 || got["li@example.test"]["primary"] != true || got["li@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		if u := c.do("GET", "/api/account", nil).user(); u["email"] != "li@example.test" || u["emailVerified"] != true {
			t.Fatalf("%v", u)
		}
		// The second one is not.
		addAndConfirm(t, a, c, srv, "li@home.test")
		if got := emailsOf(t, c); len(got) != 2 || got["li@home.test"]["primary"] != false {
			t.Fatalf("%v", got)
		}
		// An address held unverified by somebody else, proved, comes the same way.
		d := a.addUser("chen", pw, "member")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "sq", Role: "member", Password: pw, Email: "chen@example.test"}); err != nil {
			t.Fatal(err)
		}
		addAndConfirm(t, a, d, srv, "chen@example.test")
		if got := emailsOf(t, d); len(got) != 1 || got["chen@example.test"]["primary"] != true {
			t.Fatalf("%v", got)
		}
	})
}

// A new primary address typed in the profile waits for its link. The old one,
// if it was proved, then stays on the account and goes on signing in, and with
// the switch off an account has one address, as before.
func TestATypedPrimaryKeepsTheProvedOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, c, srv := multiSetup(t, a)
		follow := func(email string) {
			t.Helper()
			a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": lastTo(t, srv, email).Token(t)}).want(t, 204, "")
		}
		r := c.do("PATCH", "/api/account", map[string]any{"email": "right@example.test"}).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["tang@example.test"]["primary"] != true || r.body["emailPending"] != "right@example.test" {
			t.Fatalf("%v %v", got, r.body)
		}
		follow("right@example.test")
		got := emailsOf(t, c)
		if len(got) != 2 || got["right@example.test"]["primary"] != true || got["right@example.test"]["verified"] != true ||
			got["tang@example.test"]["primary"] != false || got["tang@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "tang@example.test", "password": pw}).want(t, 200, "")
		// Back to the other proved one: it is the primary again at once, proved as it was.
		c.do("PATCH", "/api/account", map[string]any{"email": "tang@example.test"}).want(t, 200, "")
		if got = emailsOf(t, c); len(got) != 2 || got["tang@example.test"]["primary"] != true || got["tang@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		// No address over the limit.
		for i := range 8 {
			if _, err := store.AddEmail(context.Background(), a.st.Q(), mustUserID(t, a, "tang"), fmt.Sprintf("n%d@example.test", i), true, "", false, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		c.do("PATCH", "/api/account", map[string]any{"email": "eleventh@example.test"}).want(t, 409, "email_limit")
		root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		c.do("PATCH", "/api/account", map[string]any{"email": "only@example.test"}).want(t, 200, "")
		follow("only@example.test")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE email = 'tang@example.test'`); n != 0 {
			t.Fatal("with the switch off the old address stayed")
		}
	})
}

// lateBody is a request body that arrives only after during has run: the
// session was read before it.
type lateBody struct {
	during func()
	body   io.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	if b.during != nil {
		b.during()
		b.during = nil
	}
	return b.body.Read(p)
}

// A profile change whose body comes late writes nothing of the account as it was
// when the request began: an address removed in between does not come back.
func TestALateProfileChangeBringsNoAddressBack(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, c, srv := multiSetup(t, a)
		uid := mustUserID(t, a, "tang")
		late := func(body string, during func()) result {
			return c.do("PATCH", "/api/account", &lateBody{during: during, body: strings.NewReader(body)})
		}
		// An administrator changes the address meanwhile.
		late(`{"name":"Tang One"}`, func() {
			root.do("PATCH", "/api/users/"+uid, map[string]any{"email": "b@example.test", "emailVerified": true}).want(t, 200, "")
		}).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["b@example.test"]["primary"] != true || got["b@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		// The person makes another one primary and removes the first.
		addAndConfirm(t, a, c, srv, "c@example.test")
		swap := func(to, from string) func() {
			return func() {
				c.do("POST", "/api/account/emails/primary", map[string]any{"email": to}).want(t, 200, "")
				c.do("DELETE", "/api/account/emails/"+url.PathEscape(from), nil).want(t, 204, "")
			}
		}
		late(`{"name":"Tang Two"}`, swap("c@example.test", "b@example.test")).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["c@example.test"]["primary"] != true {
			t.Fatalf("%v", got)
		}
		addAndConfirm(t, a, c, srv, "d@example.test")
		late(`{"email":"typed@example.test"}`, swap("d@example.test", "c@example.test")).want(t, 200, "")
		got := emailsOf(t, c)
		if len(got) != 1 || got["d@example.test"]["primary"] != true || c.do("GET", "/api/account", nil).body["emailPending"] != "typed@example.test" {
			t.Fatalf("%v", got)
		}
		// Nor does the name go back to what it was.
		late(`{"lang":"en-US"}`, func() {
			c.do("PATCH", "/api/account", map[string]any{"name": "Tang Three"}).want(t, 200, "")
		}).want(t, 200, "")
		if u := c.do("GET", "/api/account", nil).user(); u["name"] != "Tang Three" {
			t.Fatalf("%v", u)
		}
	})
}

// The profile does not take the last way in either, and another spelling of the
// same mailbox stays proved.
func TestTheProfileKeepsAWayIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, _, srv := multiSetup(t, a)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "code", Role: "member", Email: "code@example.test", EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		c := a.newClient("")
		codeBegin(c, "code@example.test").want(t, 202, "")
		codeFinish(c, "code@example.test", mailedCode(t, a, srv, "code@example.test", 1)).want(t, 200, "")
		c.do("PATCH", "/api/account", map[string]any{"email": ""}).want(t, 409, "last_method")
		c.do("PATCH", "/api/account", map[string]any{"email": "Code@Example.test"}).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["Code@Example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		// With one address only, a typed one waits for its link: the proved one stays.
		root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		c.do("PATCH", "/api/account", map[string]any{"email": "typo@example.test"}).want(t, 200, "")
		if got := emailsOf(t, c); got["Code@Example.test"] == nil {
			t.Fatalf("%v", got)
		}
		root.putSetting("accounts.multipleEmails", true).want(t, 200, "")
		// The primary is not removed while there are others.
		addAndConfirm(t, a, c, srv, "two@example.test")
		c.do("PATCH", "/api/account", map[string]any{"email": ""}).want(t, 409, "primary_email")
	})
}

// A mark a tenant's administrator made is not turned into a proof by typing the
// address again in another spelling.
func TestAnotherSpellingDoesNotProveAMarkedAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, _ := multiSetup(t, a)
		uid := mustUserID(t, a, "tang")
		if err := store.SetEmail(context.Background(), a.st.Q(), uid, "tang@example.test", true, store.VerifiedByTenantAdmin); err != nil {
			t.Fatal(err)
		}
		c.do("PATCH", "/api/account", map[string]any{"email": "Tang@example.test"}).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["Tang@example.test"]["verified"] != false {
			t.Fatalf("%v", got)
		}
	})
}

// An address typed as the primary goes to who proves it, and the person's
// proved one is the primary again. A link that waits for another address stays.
func TestLosingATypedPrimaryRestoresTheProvedOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, srv := multiSetup(t, a)
		c.do("PATCH", "/api/account", map[string]any{"email": "owner@example.test"}).want(t, 200, "")
		c.do("POST", "/api/account/emails", map[string]any{"email": "third@example.test"}).want(t, 202, "")
		tok := lastTo(t, srv, "third@example.test").Token(t)
		addAndConfirm(t, a, a.addUser("owner", pw, "member"), srv, "owner@example.test")
		got := emailsOf(t, c)
		if len(got) != 2 || got["tang@example.test"]["primary"] != true || got["tang@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		if u := c.do("GET", "/api/account", nil).user(); u["email"] != "tang@example.test" || u["emailVerified"] != true {
			t.Fatalf("%v", u)
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
	})
}

// Off for the server is off everywhere, also in an organisation that had it on;
// off in one organisation changes nothing of signing in.
func TestTheServersSwitchIsAboveTheOrganisations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		addAndConfirm(t, a, f.memB, srv, "b1@example.test")
		addAndConfirm(t, a, f.memB, srv, "b2@example.test")
		signIn := func(code int) {
			t.Helper()
			if r := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "b2@example.test", "password": pw}); r.code != code {
				t.Fatalf("%d %s", r.code, r.raw)
			}
		}
		set := func(v bool) {
			t.Helper()
			f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/accounts.multipleEmails", map[string]any{"value": v}).want(t, 200, "")
		}
		set(false)
		signIn(200)
		set(true)
		f.root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		signIn(401)
		f.memB.do("POST", "/api/account/emails", map[string]any{"email": "b3@example.test"}).want(t, 403, "feature_off")
		if got := f.memB.do("GET", "/api/settings", nil).want(t, 200, "").body["features"].(map[string]any)["accounts.multipleEmails"]; got != false {
			t.Fatal("the feature is said to be on")
		}
	})
}

// The organisation's batch does not say who typed an address, and invites the
// one it belongs to.
func TestTheOrganisationsBatchInvitesTheOwnerOfATypedAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		f.memA.do("POST", "/api/account/emails", map[string]any{"email": "boss@example.test"}).want(t, 202, "")
		rows := []map[string]any{{"user": "boss@example.test", "role": "member", "groups": []string{"Group A"}}}
		for _, dry := range []bool{true, false} {
			r := f.admA.do("POST", "/api/admin/members/batch", map[string]any{"dryRun": dry, "rows": rows}).want(t, 200, "")
			if got := statuses(r); got != "invited" || strings.Contains(r.raw, "mem-a") {
				t.Fatal(dry, got, r.raw)
			}
		}
	})
}

// A typed primary and added addresses at the same moment stay within the limit.
func TestATypedPrimaryAndAnAddedAddressStayWithinTheLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, _ := multiSetup(t, a)
		uid := mustUserID(t, a, "tang")
		for i := range 8 {
			if _, err := store.AddEmail(context.Background(), a.st.Q(), uid, fmt.Sprintf("n%d@example.test", i), true, "", false, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 3 {
			wg.Go(func() {
				<-start
				c.do("POST", "/api/account/emails", map[string]any{"email": fmt.Sprintf("at-once%d@example.test", i)})
			})
		}
		wg.Go(func() {
			<-start
			c.do("PATCH", "/api/account", map[string]any{"email": "typed@example.test"})
		})
		close(start)
		wg.Wait()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE user_id = ?`, uid) +
			rowCount(t, a, `SELECT COUNT(*) FROM email_tokens WHERE user_id = ? AND used = 0`, uid); n != 10 {
			t.Fatalf("%d addresses", n)
		}
	})
}

// Requests sent at the same moment do not pass the limit together.
func TestAddressesAddedAtOnceStayWithinTheLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, _ := multiSetup(t, a)
		uid := mustUserID(t, a, "tang")
		for i := range 8 {
			if _, err := store.AddEmail(context.Background(), a.st.Q(), uid, fmt.Sprintf("n%d@example.test", i), true, "", false, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				<-start
				c.do("POST", "/api/account/emails", map[string]any{"email": fmt.Sprintf("at-once%d@example.test", i)})
			})
		}
		close(start)
		wg.Wait()
		if n := rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE user_id = ?`, uid) +
			rowCount(t, a, `SELECT COUNT(*) FROM email_tokens WHERE user_id = ? AND used = 0`, uid); n != 10 {
			t.Fatalf("%d addresses", n)
		}
	})
}

// Somebody who signs in with a mailed code alone cannot remove the last address
// that a code can go to.
func TestTheLastAddressThatSignsInIsNotRemoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, _, srv := multiSetup(t, a)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "code", Role: "member", Email: "code@example.test", EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		c := a.newClient("")
		codeBegin(c, "code@example.test").want(t, 202, "")
		codeFinish(c, "code@example.test", mailedCode(t, a, srv, "code@example.test", 1)).want(t, 200, "")
		c.unproved("typo@example.test")
		old := "/api/account/emails/" + url.PathEscape("code@example.test")
		c.do("DELETE", old, nil).want(t, 409, "last_method")
		if got := emailsOf(t, c); got["code@example.test"] == nil {
			t.Fatalf("%v", got)
		}
		// With a password there is another way in.
		c.firstPassword(t, "another long password")
		c.do("DELETE", old, nil).want(t, 204, "")
	})
}

// A role for an address goes to whoever proved it, never to somebody who only
// typed it into their own account.
func TestARoleForAnAddressNeverGoesToSomebodyWhoTypedIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		f.memA.do("POST", "/api/account/emails", map[string]any{"email": "boss@example.test"}).want(t, 202, "")
		tok := lastTo(t, srv, "boss@example.test").Token(t)
		space, group := "/api/spaces/"+f.spaceA+"/members/batch", "/api/admin/groups/"+f.groupA+"/members/batch"
		groupRows := []map[string]any{{"user": "boss@example.test", "role": "member"}}
		for _, dry := range []bool{true, false} {
			for _, b := range []struct {
				path string
				rows []map[string]any
			}{{space, batchRows("boss@example.test")}, {group, groupRows}} {
				r := f.admA.do("POST", b.path, map[string]any{"dryRun": dry, "rows": b.rows}).want(t, 200, "")
				if got := statuses(r); got != "not_found" || strings.Contains(r.raw, "mem-a") {
					t.Fatalf("%s: %s %s", b.path, got, r.raw)
				}
			}
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		r := f.admA.do("POST", space, map[string]any{"dryRun": true, "rows": batchRows("boss@example.test")}).want(t, 200, "")
		if got := statuses(r); got == "not_found" {
			t.Fatal(r.raw)
		}
	})
}

// Add, then confirm: the address counts only once its link is followed, and
// then it signs in (with the password) and resets as the primary does.
func TestASecondAddressSignsInOnceConfirmed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, c, srv := multiSetup(t, a)
		c.do("POST", "/api/account/emails", map[string]any{"email": "Second@Example.test", "lang": "en"}).want(t, 202, "")
		ms := srv.Wait(2)
		var link mailtest.Message
		toPrimary := 0
		for _, m := range ms {
			switch m.To {
			case "Second@Example.test":
				link = m
			case "tang@example.test":
				toPrimary++
			}
		}
		if link.To == "" || toPrimary != 1 {
			t.Fatalf("the link to the new address and a note to the primary: %+v", ms)
		}
		got := emailsOf(t, c)
		if len(got) != 2 || got["Second@Example.test"]["verified"] != false || got["Second@Example.test"]["primary"] != false {
			t.Fatalf("%v", got)
		}
		// Unverified: it does not sign in, and the answer is a wrong password's.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "second@example.test", "password": pw}).want(t, 401, "")
		// Adding it again, in any spelling, is refused.
		c.do("POST", "/api/account/emails", map[string]any{"email": "SECOND@example.test"}).want(t, 409, "exists")
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": link.Token(t)}).want(t, 204, "")
		if got := emailsOf(t, c); got["Second@Example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		in := a.newClient("")
		in.do("POST", "/api/login", map[string]any{"identifier": "second@EXAMPLE.test", "password": pw}).want(t, 200, "")
		if in.do("GET", "/api/account", nil).user()["username"] != "tang" {
			t.Fatal("signed in to another account")
		}
		// The primary signs in by address too; a wrong password by address is a wrong password.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "tang@example.test", "password": pw}).want(t, 200, "")
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "second@example.test", "password": "not the password at all"}).want(t, 401, "")
		// A reset asked for by the second address goes to it, and works.
		n := len(srv.Messages())
		a.newClient("").do("POST", "/api/password/forgot", map[string]any{"login": "second@example.test"}).want(t, 202, "")
		m := srv.Wait(n + 1)[n]
		if m.To != "Second@Example.test" {
			t.Fatalf("the reset went to %s", m.To)
		}
		a.newClient("").do("POST", "/api/password/reset", map[string]any{"token": m.Token(t), "password": "a new password, long enough"}).want(t, 204, "")
		for _, k := range []string{"email_added", "email_verified"} {
			if len(root.audit(t, k)) == 0 {
				t.Fatalf("%s is not audited", k)
			}
		}
	})
}

// The rule of who holds an address applies to every address: one held
// verified elsewhere waits like any other and gets no link; one held
// unverified elsewhere goes to whoever proves it first.
func TestAnotherAccountsAddressAndTheRaceToProveIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, srv := multiSetup(t, a)
		verifiedUser(t, a, "mei", "mei@example.test")
		// Held verified elsewhere: answered as any other, and the address is told it is in use.
		c.do("POST", "/api/account/emails", map[string]any{"email": "MEI@example.test"}).want(t, 202, "")
		if m := lastTo(t, srv, "MEI@example.test"); strings.Contains(m.Text, "verify-email") {
			t.Fatalf("%+v", m)
		}
		srv.Wait(2)
		c.do("DELETE", "/api/account/emails/"+url.PathEscape("MEI@example.test"), nil).want(t, 204, "")
		// Held unverified by an account that is not the person's: the claim
		// waits as a link, with no row until it is followed.
		squat := a.addUser("squat", pw, "member")
		squat.unproved("wanted@example.test")
		n := len(srv.Messages())
		c.do("POST", "/api/account/emails", map[string]any{"email": "wanted@example.test"}).want(t, 202, "")
		var tangTok string
		for _, m := range srv.Wait(n + 2)[n:] {
			if m.To == "wanted@example.test" {
				tangTok = m.Token(t)
			}
		}
		if got := emailsOf(t, c)["wanted@example.test"]; got == nil || got["pending"] != true || got["verified"] != false {
			t.Fatalf("a claim of another account's address shows as pending until it is proved: %v", got)
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tangTok}).want(t, 204, "")
		if got := emailsOf(t, c); got["wanted@example.test"]["verified"] != true {
			t.Fatalf("%v", got)
		}
		if squat.do("GET", "/api/account", nil).user()["email"] != "" {
			t.Fatal("the unverified holder kept the address")
		}
		// The other way round: someone proves the address first; the person's
		// link then finds it taken.
		lee := a.addUser("lee", pw, "member")
		n = len(srv.Messages())
		c.do("POST", "/api/account/emails", map[string]any{"email": "race@example.test"}).want(t, 202, "")
		var raceTok string
		for _, m := range srv.Wait(n + 2)[n:] {
			if m.To == "race@example.test" {
				raceTok = m.Token(t)
			}
		}
		lee.do("PATCH", "/api/account", map[string]any{"email": "race@example.test"}).want(t, 200, "")
		ctx := context.Background()
		if _, err := store.AddEmail(ctx, a.st.Q(), mustUserID(t, a, "lee"), "race@example.test", true, "", true, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": raceTok}).want(t, 409, "email_taken")
	})
}

// The primary moves only to a verified address; the primary is never removed;
// each change tells the person and is audited.
func TestPrimaryNeedsAVerifiedAddressAndCannotBeRemoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, c, srv := multiSetup(t, a)
		c.do("POST", "/api/account/emails", map[string]any{"email": "work@example.test"}).want(t, 202, "")
		srv.Wait(2)
		c.do("POST", "/api/account/emails/primary", map[string]any{"email": "work@example.test"}).want(t, 409, "email_unverified")
		c.do("POST", "/api/account/emails/primary", map[string]any{"email": "nobody@example.test"}).want(t, 404, "not_found")
		c.do("DELETE", "/api/account/emails/"+url.PathEscape("tang@example.test"), nil).want(t, 409, "primary_email")
		// Ask for the link again, then follow it.
		c.do("POST", "/api/account/emails/verify", map[string]any{"email": "work@example.test"}).want(t, 202, "")
		srv.Wait(3)
		tok := lastTo(t, srv, "work@example.test").Token(t)
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
		c.do("POST", "/api/account/emails/verify", map[string]any{"email": "work@example.test"}).want(t, 409, "email_verified")
		n := len(srv.Messages())
		r := c.do("POST", "/api/account/emails/primary", map[string]any{"email": "work@example.test"}).want(t, 200, "")
		if r.user()["email"] != "work@example.test" || r.user()["emailVerified"] != true {
			t.Fatalf("%v", r.user())
		}
		// The old primary is told, and the new one.
		ms := srv.Wait(n + 2)[n:]
		if !(ms[0].To == "tang@example.test" || ms[1].To == "tang@example.test") {
			t.Fatalf("%+v", ms)
		}
		got := emailsOf(t, c)
		if got["work@example.test"]["primary"] != true || got["tang@example.test"]["primary"] != false {
			t.Fatalf("%v", got)
		}
		// The old primary is now another address: it may go, and both are told.
		n = len(srv.Messages())
		c.do("DELETE", "/api/account/emails/"+url.PathEscape("tang@example.test"), nil).want(t, 204, "")
		told := map[string]bool{}
		for _, m := range srv.Wait(n + 2)[n:] {
			told[m.To] = contains(m.Text, "tang@example.test")
		}
		if len(told) != 2 || !told["tang@example.test"] || !told["work@example.test"] {
			t.Fatalf("told of the removal: %v", told)
		}
		if _, ok := emailsOf(t, c)["tang@example.test"]; ok {
			t.Fatal("not removed")
		}
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "tang@example.test", "password": pw}).want(t, 401, "")
		c.do("DELETE", "/api/account/emails/"+url.PathEscape("tang@example.test"), nil).want(t, 404, "not_found")
		for _, k := range []string{"email_primary_changed", "email_removed"} {
			if len(root.audit(t, k)) != 1 {
				t.Fatalf("%s is not audited once", k)
			}
		}
	})
}

// Turned off again, the extra addresses are kept, but neither shown nor used to
// sign in or reset; on again, they are back.
func TestTurningTheSwitchOffKeepsTheExtraAddressesUnused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root, c, srv := multiSetup(t, a)
		addAndConfirm(t, a, c, srv, "second@example.test")
		root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 1 || got["tang@example.test"] == nil {
			t.Fatalf("%v", got)
		}
		if rowCount(t, a, `SELECT COUNT(*) FROM user_emails WHERE email = 'second@example.test'`) != 1 {
			t.Fatal("the address was dropped")
		}
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "second@example.test", "password": pw}).want(t, 401, "")
		n := len(srv.Messages())
		a.newClient("").do("POST", "/api/password/forgot", map[string]any{"login": "second@example.test"}).want(t, 202, "")
		// The primary's reset goes out; the second's did not, before it.
		a.newClient("").do("POST", "/api/password/forgot", map[string]any{"login": "tang@example.test"}).want(t, 202, "")
		if m := srv.Wait(n + 1)[n]; m.To != "tang@example.test" {
			t.Fatalf("a reset went to %s with the switch off", m.To)
		}
		// The admin's view of the person shows only the primary too.
		uid := mustUserID(t, a, "tang")
		if l, _ := root.do("GET", "/api/users/"+uid, nil).want(t, 200, "").user()["emails"].([]any); len(l) != 1 {
			t.Fatalf("%v", l)
		}
		root.putSetting("accounts.multipleEmails", true).want(t, 200, "")
		if got := emailsOf(t, c); len(got) != 2 {
			t.Fatalf("%v", got)
		}
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "second@example.test", "password": pw}).want(t, 200, "")
		if l, _ := root.do("GET", "/api/users/"+uid, nil).want(t, 200, "").user()["emails"].([]any); len(l) != 2 {
			t.Fatalf("%v", l)
		}
	})
}

// An organisation's domain requirement is met by any address the account
// holds verified in one of its domains, a second address too; an unverified
// one, one only a tenant administrator marked, or one of a subdomain does not
// meet it.
func TestTheDomainRequirementCountsASecondAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, _ := multiSetup(t, a)
		ctx := context.Background()
		uid := mustUserID(t, a, "tang")
		u, err := store.GetUser(ctx, a.st.Q(), store.AllTenants(), uid)
		if err != nil {
			t.Fatal(err)
		}
		has := func() bool {
			ok, err := a.auth.HasVerifiedEmailIn(ctx, *u, []string{"acme.example"})
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if has() {
			t.Fatal("no address in the domain yet")
		}
		if _, err := store.AddEmail(ctx, a.st.Q(), uid, "tang@eng.acme.example", false, "", false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		_ = c
		if has() {
			t.Fatal("an unverified address met the requirement")
		}
		if err := store.SetEmailRowVerified(ctx, a.st.Q(), uid, "tang@eng.acme.example", true, store.VerifiedByTenantAdmin); err != nil {
			t.Fatal(err)
		}
		if has() {
			t.Fatal("a tenant administrator's mark met the requirement")
		}
		if err := store.SetEmailRowVerified(ctx, a.st.Q(), uid, "tang@eng.acme.example", true, ""); err != nil {
			t.Fatal(err)
		}
		if has() {
			t.Fatal("an address of a subdomain met the requirement: the domain counts exactly")
		}
		if _, err := store.AddEmail(ctx, a.st.Q(), uid, "tang@acme.example", true, "", false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if !has() {
			t.Fatal("a verified second address in the domain did not meet it")
		}
	})
}

// Asking for links is held to the mail caps of the address.
func TestAddingAndResendingAreHeldToTheMailCaps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		_, c, srv := multiSetup(t, a)
		// Each message is waited for: sent at the same time, they may arrive in
		// another order, and only the link of the last one asked for is valid.
		arrived := func(n int) {
			t.Helper()
			for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				got := 0
				for _, m := range srv.Messages() {
					if m.To == "cap@example.test" {
						got++
					}
				}
				if got >= n {
					return
				}
				if time.Now().After(end) {
					t.Fatalf("%d messages of %d", got, n)
				}
			}
		}
		c.do("POST", "/api/account/emails", map[string]any{"email": "cap@example.test"}).want(t, 202, "")
		arrived(1)
		c.do("POST", "/api/account/emails/verify", map[string]any{"email": "cap@example.test"}).want(t, 202, "")
		arrived(2)
		c.do("POST", "/api/account/emails/verify", map[string]any{"email": "cap@example.test"}).want(t, 202, "")
		arrived(3)
		r := c.do("POST", "/api/account/emails/verify", map[string]any{"email": "cap@example.test"}).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// The only valid link is the last one sent.
		tok := lastTo(t, srv, "cap@example.test").Token(t)
		a.newClient("").do("POST", "/api/email/confirm", map[string]any{"token": tok}).want(t, 204, "")
	})
}
