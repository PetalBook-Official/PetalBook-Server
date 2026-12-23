package api_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// madeLiWen is the username made from the display name "Li Wen".
var madeLiWen = regexp.MustCompile(`^li-wen-[1-9][0-9]{4}$`)

// madeUser is the username made from a name with no Latin letters or digits.
var madeUser = regexp.MustCompile(`^user-[1-9][0-9]{4}$`)

func usernameOf(t *testing.T, a *acc, id string) string {
	t.Helper()
	u, err := store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}

// personByEmail is the account that holds the address.
func personByEmail(t *testing.T, a *acc, email string) *store.User {
	t.Helper()
	row, err := store.EmailOwner(context.Background(), a.st.Q(), email)
	if err != nil {
		t.Fatal(email, err)
	}
	u, err := store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), row.UserID)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// Whichever way a person comes in, the username is made from the display name
// and a random number. The address, and what a provider calls the person, is
// never in it: the part before the @ often is the address once the domain is
// known.
func TestEveryWayInMakesTheUsernameFromTheName(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "soc")
	idp.addUser("li", testidp.Claims{"sub": "s-li", "preferred_username": "secret.sso@corp.test", "email": "secret.sso@corp.test", "email_verified": true, "name": "Li Wen"})
	idp.addUser("bare", testidp.Claims{"sub": "s-bare", "preferred_username": "secret.bare", "email": "secret.bare@corp.test", "email_verified": true, "name": ""})
	idp.addUser("mailname", testidp.Claims{"sub": "s-mn", "preferred_username": "secret.mn", "email": "secret.mn@corp.test", "email_verified": true, "name": "secret.mn@corp.test"})
	o := providersOpts()
	o.realNames = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		ctx := context.Background()
		check := func(way, id string) {
			t.Helper()
			if got := usernameOf(t, a, id); !madeLiWen.MatchString(got) {
				t.Errorf("%s: %q is not made from the name", way, got)
			}
		}
		root := a.newClient("")
		r := root.do("POST", "/api/setup", map[string]any{"token": a.auth.SetupToken(), "name": "Li Wen", "password": pw}).want(t, 201, "")
		rootID := r.user()["id"].(string)
		check("setup", rootID)
		// The account made without an address signs in with the username it was told.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": r.user()["username"], "password": pw}).want(t, 200, "")

		srv := fakeMail(t)
		openRegistration(t, root, srv)
		c := a.newClient("203.0.113.10")
		c.do("POST", "/api/register", map[string]any{"name": "Li Wen", "email": "secret.reg@example.test", "password": pw, "acceptTerms": true}).want(t, 202, "")
		c.do("POST", "/api/register/confirm", map[string]any{"token": lastTo(t, srv, "secret.reg@example.test").Token(t)}).want(t, 201, "")
		check("registration", personByEmail(t, a, "secret.reg@example.test").ID)

		codeBegin(a.newClient("203.0.113.11"), "secret.code@example.test").want(t, 202, "")
		c = a.newClient("203.0.113.12")
		step := codeFinish(c, "secret.code@example.test", mailedCode(t, a, srv, "secret.code@example.test", 1)).want(t, 200, "").body["signup"].(map[string]any)
		u := c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": step["ticket"], "name": "Li Wen", "acceptTerms": true}).want(t, 201, "").user()
		check("email code", u["id"].(string))

		inv := root.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		u = a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "name": "Li Wen", "password": pw}).want(t, 201, "").user()
		check("invitation", u["id"].(string))

		u = root.do("POST", adminUsers, map[string]any{"name": "Li Wen", "email": "secret.admin@example.test"}).want(t, 201, "").user()
		check("administrator", u["id"].(string))

		root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social"})).want(t, 201, "")
		for _, who := range []string{"li", "bare", "mailname"} {
			if loc := idp.signIn2(t, a.newClient(""), "soc", who, nil); loc != "/" {
				t.Fatal(who, loc)
			}
		}
		check("provider", personByEmail(t, a, "secret.sso@corp.test").ID)
		// A provider that gives no name, or an address for one, leaves the username as the name.
		for _, e := range []string{"secret.bare@corp.test", "secret.mn@corp.test"} {
			if p := personByEmail(t, a, e); !madeUser.MatchString(p.Username) || p.Name != p.Username {
				t.Errorf("%s: username %q, name %q", e, p.Username, p.Name)
			}
		}
		users, err := a.auth.Users(ctx, store.AllTenants())
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range users {
			if strings.Contains(u.Username+u.Name, "secret") {
				t.Errorf("the address is in %q %q", u.Username, u.Name)
			}
		}
	})
}

// SCIM, and a request to join that an administrator approves. A request holds
// no username: there is no account yet.
func TestSCIMAndAnApprovedRequestMakeTheUsername(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		a.usernames.setReal()
		f.b("POST", "/Users", entraUser("secret.scim@acme.example", "Li Wen", "x1")).want(t, 201, "")
		if got := personByEmail(t, a, "secret.scim@acme.example").Username; !madeLiWen.MatchString(got) {
			t.Errorf("SCIM: %q", got)
		}

		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		setJoin(f.admB, f.tenB, "acme.example", "request").want(t, 200, "")
		c := a.newClient("203.0.113.20")
		c.do("POST", "/api/register", map[string]any{"name": "Li Wen", "email": "secret.join@acme.example", "password": pw, "acceptTerms": true}).want(t, 202, "")
		tok := lastTo(t, srv, "secret.join@acme.example").Token(t)
		r := c.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 202, "")
		if _, has := r.body["request"].(map[string]any)["username"]; has {
			t.Errorf("a request without an account names a username: %s", r.raw)
		}
		l := f.admB.do("GET", joinPath(f.tenB), nil).want(t, 200, "")
		asked := func(l result) map[string]any {
			for _, it := range l.body["items"].([]any) {
				if m := it.(map[string]any); m["email"] == "secret.join@acme.example" {
					return m
				}
			}
			t.Fatalf("the request is not listed: %s", l.raw)
			return nil
		}
		it := asked(l)
		if it["username"] != "" || it["name"] != "Li Wen" {
			t.Errorf("the pending request: %s", l.raw)
		}
		id := it["id"].(string)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		got := personByEmail(t, a, "secret.join@acme.example").Username
		if !madeLiWen.MatchString(got) {
			t.Errorf("approved: %q", got)
		}
		// Once there is an account the request shows its username.
		l = f.admB.do("GET", joinPath(f.tenB)+"?state=all", nil).want(t, 200, "")
		if asked(l)["username"] != got {
			t.Errorf("the approved request: %s", l.raw)
		}
	})
}

// A provider that has only an address for a name sends it again with every
// update: it stays out of the display name there as it does at the start.
func TestSCIMUpdatesKeepAnAddressOutOfTheName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		id := f.b("POST", "/Users", entraUser("li@acme.example", "Li Wen", "x1")).want(t, 201, "").body["id"].(string)
		name := func() string { return personByEmail(t, a, "li@acme.example").Name }
		f.b("PUT", "/Users/"+id, entraUser("li@acme.example", "secret.a@acme.example", "x1")).want(t, 200, "")
		if got := name(); got != "Li Wen" {
			t.Errorf("PUT: %q", got)
		}
		f.b("PATCH", "/Users/"+id, entraPatch("replace", "displayName", `"secret.b@acme.example"`)).want(t, 200, "")
		if got := name(); got != "Li Wen" {
			t.Errorf("PATCH: %q", got)
		}
		f.b("PATCH", "/Users/"+id, entraPatch("replace", "displayName", `"Li Wen Chen"`)).want(t, 200, "")
		if got := name(); got != "Li Wen Chen" {
			t.Errorf("a name: %q", got)
		}
	})
}

// A name of the form x@y would bring the address back through the name.
func TestAnAddressIsNoDisplayName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{realNames: true}, func(t *testing.T, a *acc) {
		anon := a.newClient("")
		refuse := func(c *client, method, path string, body map[string]any) {
			t.Helper()
			if r := c.do(method, path, body).want(t, 400, "invalid"); r.body["message"] != "Enter a name, not an email address." {
				t.Error(path, r.raw)
			}
		}
		refuse(anon, "POST", "/api/setup", map[string]any{"token": a.auth.SetupToken(), "name": "li@example.test", "password": pw})
		root := a.setup("root", pw)
		refuse(root, "PATCH", "/api/account", map[string]any{"name": "Li <li@example.test>"})
		refuse(root, "POST", adminUsers, map[string]any{"name": "li@example.test"})
		// An @ alone is no address.
		root.do("PATCH", "/api/account", map[string]any{"name": "Li @ Work"}).want(t, 200, "")
	})
}

func TestTheUsernameChangesOnceInThirtyDaysAndTheFirstChangeIsFree(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("li", pw, "member")
		id := mustUserID(t, a, "li")
		li := func() *client { // sessions end while the clock moves
			c := a.newClient("")
			c.do("POST", "/api/login", map[string]any{"identifier": usernameOf(t, a, id), "password": pw}).want(t, 200, "")
			return c
		}
		change := func(to string) result {
			return li().do("PATCH", "/api/account", map[string]any{"username": to})
		}
		const day = 24 * time.Hour
		change("li-one").want(t, 200, "")
		// The name it has already is no change.
		change("li-one").want(t, 200, "")
		change("li-two").want(t, 200, "")
		at := a.clock.Now()
		r := change("li-three").want(t, 409, "username_change_limit")
		if r.body["nextAt"] != at.Add(30*day).UTC().Format(time.RFC3339) {
			t.Fatal(r.raw)
		}
		// Refused, it changes nothing else of the request either.
		li().do("PATCH", "/api/account", map[string]any{"username": "li-three", "name": "Other"}).want(t, 409, "username_change_limit")
		if u, _ := store.GetUser(t.Context(), a.st.Q(), store.AllTenants(), id); u.Name == "Other" {
			t.Fatal("half of a refused request was kept")
		}
		a.clock.Advance(29 * day)
		change("li-three").want(t, 409, "username_change_limit")
		a.clock.Advance(day)
		change("li-three").want(t, 200, "")
		change("li-four").want(t, 409, "username_change_limit")

		// The site's administrator changes it at any time, and the person's own time stays as it was.
		root = a.newClient("")
		root.do("POST", "/api/login", map[string]any{"identifier": "root", "password": pw}).want(t, 200, "")
		root.do("PATCH", "/api/users/"+id, map[string]any{"username": "li-set"}).want(t, 200, "")
		change("li-four").want(t, 409, "username_change_limit")
		a.clock.Advance(30 * day)
		change("li-four").want(t, 200, "")
	})
}

// Two changes at once are one change: the time is checked where it is written.
func TestTwoUsernameChangesAtOnceAreOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		c := a.addUser("li", pw, "member")
		c.do("PATCH", "/api/account", map[string]any{"username": "li-one"}).want(t, 200, "")
		ck := c.cookies
		codes := make(chan int, 6)
		for i := range 6 {
			go func() {
				d := a.newClient("")
				for k, v := range ck {
					d.cookies[k] = v
				}
				codes <- d.do("PATCH", "/api/account", map[string]any{"username": "li-many-" + string(rune('a'+i))}).code
			}()
		}
		ok := 0
		for range 6 {
			if code := <-codes; code == 200 {
				ok++
			} else if code != 409 {
				t.Error(code)
			}
		}
		if ok != 1 {
			t.Fatalf("%d changes went through", ok)
		}
	})
}

func TestAClearedProfileKeepsItsMadeUsernameForThirtyDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newReportFx(t, a)
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB, "space": f.sid}, "privacy", "to", "site")).want(t, 201, "")
		name, _ := wantClosed(t, f.root, oneReport(t, f.root), []string{"clear_profile"})["username"].(string)
		if !madeUser.MatchString(name) {
			t.Fatal(name)
		}
		// Another report of the same profile finds nothing left to clear: the name stays.
		f.dualB.do("POST", "/api/reports", rpBody(map[string]any{"kind": "person", "user": f.userB}, "spam", "to", "site")).want(t, 201, "")
		if again := wantClosed(t, f.root, oneReport(t, f.root), []string{"clear_profile"})["username"]; again != name {
			t.Errorf("cleared again: %v, was %s", again, name)
		}
		f.memB.do("PATCH", "/api/account", map[string]any{"username": "mem-b"}).want(t, 409, "username_change_limit")
		a.clock.Advance(30 * 24 * time.Hour)
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": name, "password": pw}).want(t, 200, "")
		c.do("PATCH", "/api/account", map[string]any{"username": "mem-b"}).want(t, 200, "")
	})
}

// An old username is free at once, and whoever takes it takes a name and
// nothing else: what was shared, the tokens and the history are the person's.
func TestAnOldUsernameIsFreeAtOnceAndBringsNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		li := a.addUser("li", pw, "member")
		other := a.addUser("other", pw, "member")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Shared"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "li", "role": "editor"}).want(t, 201, "")
		tok := li.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "spaces": []string{sid}}).want(t, 201, "").body["secret"].(string)

		li.do("PATCH", "/api/account", map[string]any{"username": "li-new"}).want(t, 200, "")
		other.do("PATCH", "/api/account", map[string]any{"username": "li"}).want(t, 200, "")

		other.do("GET", spacePath(sid)+"/tree", nil).want(t, 404, "")
		li.do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		if r := other.do("GET", "/api/account/tokens", nil).want(t, 200, ""); strings.Contains(r.raw, `"name":"t"`) {
			t.Fatal(r.raw)
		}
		a.bearer(tok, "").do("GET", spacePath(sid)+"/tree", nil).want(t, 200, "")
		// The old name signs in to the account that has it now, with that account's password only.
		a.setPassword(t, "li", "another long password")
		a.newClient("203.0.113.30").do("POST", "/api/login", map[string]any{"identifier": "li", "password": pw}).want(t, 401, "")
		a.newClient("203.0.113.31").do("POST", "/api/login", map[string]any{"identifier": "li-new", "password": pw}).want(t, 200, "")
	})
}

// The same change sent twice at once is one change: the second does not use up
// the one that is counted.
func TestTheSameFirstChangeSentTwiceIsOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("li", pw, "member")
		u, err := store.GetUserByUsername(t.Context(), a.st.Q(), "li")
		if err != nil {
			t.Fatal(err)
		}
		// As two requests do that both read the account before either wrote.
		for range 2 {
			if next, err := store.ChangeUsername(t.Context(), a.st.Q(), u.ID, "li-wen", auth.UsernameChangeEvery, a.clock.Now()); err != nil || !next.IsZero() {
				t.Fatal(next, err)
			}
		}
		if next, err := store.ChangeUsername(t.Context(), a.st.Q(), u.ID, "li-chen", auth.UsernameChangeEvery, a.clock.Now()); err != nil || !next.IsZero() {
			t.Fatal(next, err)
		}
	})
}

// A lock stands against what was typed. A name that moves to somebody else
// comes without it.
func TestANameThatWasLockedComesWithoutTheLock(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("signin.lockout.enabled", true).want(t, 200, "")
		root.putSetting("signin.lockout.scope", "account").want(t, 200, "")
		li := a.addUser("li", pw, "member")
		other := a.addUser("other", pw, "member")
		for i := range 30 {
			if a.newClient(fmt.Sprintf("203.0.113.%d", 40+i)).do("POST", "/api/login", map[string]any{"identifier": "li", "password": "wrong password"}).code == 429 {
				break
			}
		}
		a.newClient("203.0.113.90").do("POST", "/api/login", map[string]any{"identifier": "li", "password": pw}).want(t, 429, "")
		li.do("PATCH", "/api/account", map[string]any{"username": "li-new"}).want(t, 200, "")
		other.do("PATCH", "/api/account", map[string]any{"username": "li"}).want(t, 200, "")
		a.newClient("203.0.113.91").do("POST", "/api/login", map[string]any{"identifier": "li", "password": pw}).want(t, 200, "")
	})
}

func TestReservedUsernamesAreNotChosenButKeepWorking(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		// Whoever runs the server may give one on the command line, which calls CreateUser with it.
		if _, err := a.auth.CreateUser(t.Context(), auth.CreateParams{Username: "admin", Role: "admin", Password: pw, FirstOK: true, Email: "ops@example.test", EmailVerified: true}); err != nil {
			t.Fatal(err)
		}
		admin := a.newClient("")
		admin.do("POST", "/api/login", map[string]any{"identifier": "admin", "password": pw}).want(t, 200, "")
		li := a.addUser("li", pw, "member")
		id := mustUserID(t, a, "li")
		for _, w := range []string{"admin", "Administrator", "guest", "local", "petalbook", "@root", "security", "support", "system", "deleted-x"} {
			li.do("PATCH", "/api/account", map[string]any{"username": w}).want(t, 400, "username_reserved")
			admin.do("PATCH", "/api/users/"+id, map[string]any{"username": w}).want(t, 400, "username_reserved")
			admin.do("POST", adminUsers, map[string]any{"username": w}).want(t, 400, "username_reserved")
		}
		li.do("PATCH", "/api/account", map[string]any{"username": "administrators"}).want(t, 200, "")

		// The account that has one saves its profile, signs in with a passkey, and resets its password.
		admin.do("PATCH", "/api/account", map[string]any{"name": "Ops", "username": "admin"}).want(t, 200, "")
		v := newVKey(mustUserID(t, a, "admin"))
		admin.register(t, v, "key").want(t, 201, "")
		a.newClient("").signInWithPasskey(t, v, "@Admin", "").want(t, 200, "")
		enableMail(t, admin, srv)
		a.newClient("203.0.113.40").do("POST", "/api/password/forgot", map[string]any{"login": "@admin"}).want(t, 202, "")
		a.auth.WaitAfterAnswer()
		a.newClient("").do("POST", "/api/password/reset", map[string]any{"token": lastTo(t, srv, "ops@example.test").Token(t), "password": "another long password"}).want(t, 204, "")
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "admin", "password": "another long password"}).want(t, 200, "")
	})
}

// A username is shown with an @ before it, so it may be typed with one.
func TestAUsernameMayBeTypedWithItsAt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("li", pw, "member")
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": " @Li ", "password": pw}).want(t, 200, "")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Shared"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "@li", "role": "viewer"}).want(t, 201, "")
		a.addUser("wen", pw, "member")
		r := root.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"rows": []map[string]any{{"user": "@Wen", "role": "viewer"}}}).want(t, 200, "")
		if !strings.Contains(r.raw, `"status":"ok"`) {
			t.Fatal(r.raw)
		}
	})
}
