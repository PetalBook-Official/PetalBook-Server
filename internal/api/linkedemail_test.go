package api_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"

	crewjamsaml "github.com/crewjam/saml"
)

// The address of a provider a person links to an account they have is recorded
// on the account, by the rules of an account made by the same sign-in.

type linkFx struct {
	a    *acc
	idp  *fakeIDP
	root *client
	srv  *mailtest.Server
}

// linkIDP is an identity provider with the people of the tests, for the
// providers "one" and "two".
func linkIDP(t *testing.T) *fakeIDP {
	idp := newIDPFor(t, "one")
	idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/two/callback")
	for key, c := range map[string]testidp.Claims{
		"new":     {"email": "new@example.test", "email_verified": true},
		"unsure":  {"email": "new@example.test", "email_verified": false},
		"wide":    {"email": "名字@example.test", "email_verified": true},
		"twin":    {"email": "new@example.test", "email_verified": true},
		"another": {"email": "another@example.test", "email_verified": true},
	} {
		c["sub"], c["preferred_username"] = "s-"+key, key
		idp.addUser(key, c)
	}
	return idp
}

// newLinkFx is a server with mail and the two providers, whose verified
// addresses the site trusts.
func newLinkFx(t *testing.T, a *acc, idp *fakeIDP) *linkFx {
	t.Helper()
	f := &linkFx{a: a, idp: idp, srv: fakeMail(t), root: a.setup("root", pw)}
	enableMail(t, f.root, f.srv)
	for _, slug := range []string{"one", "two"} {
		f.root.do("POST", "/api/admin/providers", idp.providerBody(slug, map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
	}
	return f
}

// user makes an account with an address (or none, "") and signs it in.
func (f *linkFx) user(t *testing.T, name, email string, verified bool) *client {
	t.Helper()
	if _, err := f.a.auth.CreateUser(context.Background(), auth.CreateParams{Username: name, Role: "member", Password: pw, Email: email, EmailVerified: verified}); err != nil {
		t.Fatal(err)
	}
	c := f.a.newClient("")
	c.do("POST", "/api/login", good(name)).want(t, 200, "")
	return c
}

func (f *linkFx) link(t *testing.T, c *client, slug, who string) {
	t.Helper()
	if loc := f.idp.signIn2(t, c, slug, who, map[string]any{"intent": "link", "return": "/settings"}); loc != "/settings" {
		t.Fatal(loc)
	}
}

func (f *linkFx) unlink(t *testing.T, c *client) {
	t.Helper()
	for _, l := range c.do("GET", "/api/account/links", nil).want(t, 200, "").body["links"].([]any) {
		c.do("DELETE", "/api/account/links/"+l.(map[string]any)["id"].(string), nil).want(t, 204, "")
	}
}

// addresses are the account's, in the order they are kept: "*" the primary,
// "!" one it does not hold, and who vouched for it.
func addresses(t *testing.T, a *acc, username string) string {
	t.Helper()
	rows, err := store.UserEmails(context.Background(), a.st.Q(), mustUserID(t, a, username))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		s := r.Email
		if r.Primary {
			s = "*" + s
		}
		if !r.Holds() {
			s = "!" + s
		}
		if r.VerifiedBy != "" {
			s += " " + r.VerifiedBy
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func wantAddresses(t *testing.T, a *acc, username, want string) {
	t.Helper()
	if got := addresses(t, a, username); got != want {
		t.Fatalf("%s has %q, want %q", username, got, want)
	}
}

func TestLinkingGivesAnAccountWithoutAnAddressTheProviders(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "", false)
		// Not vouched for: linked, and nothing else.
		f.link(t, c, "one", "unsure")
		wantAddresses(t, a, "tang", "")
		f.unlink(t, c)
		f.link(t, c, "one", "new")
		wantAddresses(t, a, "tang", "*new@example.test provider:one")
		if u := c.do("GET", "/api/session", nil).user(); u["email"] != "new@example.test" || u["emailVerified"] != true {
			t.Fatal(u)
		}
		// Nobody else could be told: the address itself is.
		if m := lastTo(t, f.srv, "new@example.test"); !contains(m.Text, "linked", "new@example.test", "until it is removed") {
			t.Fatal(m.Text)
		}
		for kind, more := range map[string]map[string]any{"email_added": {}, "email_verified": {"primary": true}} {
			rows := f.root.audit(t, kind)
			if len(rows) != 1 {
				t.Fatalf("%s: %v", kind, rows)
			}
			d := rows[0]["detail"].(map[string]any)
			if d["email"] != "new@example.test" || d["provider"] != "one" || more["primary"] != d["primary"] {
				t.Fatalf("%s: %v", kind, d)
			}
		}
		// It outlives the link.
		f.unlink(t, c)
		wantAddresses(t, a, "tang", "*new@example.test provider:one")
	})
}

func TestLinkingAddsAFurtherAddressThatCanBeRemovedForGood(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "tang@example.test", true)
		f.link(t, c, "one", "new")
		wantAddresses(t, a, "tang", "*tang@example.test, new@example.test provider:one")
		if m := lastTo(t, f.srv, "tang@example.test"); !contains(m.Text, "linked", "new@example.test") {
			t.Fatal(m.Text)
		}
		c.do("DELETE", "/api/account/emails/new@example.test", nil).want(t, 204, "")
		// Signing in with the link does not bring it back.
		d := a.newClient("")
		if loc := idp.signIn2(t, d, "one", "new", nil); loc != "/" || signedInAs(t, d) != "tang" {
			t.Fatal(loc)
		}
		wantAddresses(t, a, "tang", "*tang@example.test")
	})
}

func TestLinkingAddsNothingWhereTheAccountTakesNoFurtherAddress(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		// Outside ASCII, which the site does not accept.
		wide := f.user(t, "wide", "", false)
		f.link(t, wide, "one", "wide")
		wantAddresses(t, a, "wide", "")
		// Full.
		full := f.user(t, "full", "full@example.test", true)
		for i := range 9 {
			if _, err := store.AddEmail(context.Background(), a.st.Q(), mustUserID(t, a, "full"), fmt.Sprintf("n%d@example.test", i), true, "", false, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		f.link(t, full, "one", "another")
		if got := addresses(t, a, "full"); strings.Contains(got, "another") {
			t.Fatal(got)
		}
		// One address only: a second is not added, a first one is.
		f.root.putSetting("accounts.multipleEmails", false).want(t, 200, "")
		one := f.user(t, "single", "single@example.test", true)
		f.link(t, one, "one", "new")
		wantAddresses(t, a, "single", "*single@example.test")
		f.unlink(t, one)
		none := f.user(t, "none", "", false)
		f.link(t, none, "one", "new")
		wantAddresses(t, a, "none", "*new@example.test provider:one")
	})
}

func TestLinkingTakesAnAddressOnlyFromWhoDidNotProveIt(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "tang@example.test", true)
		f.user(t, "holder", "new@example.test", true)
		f.link(t, c, "one", "new") // the link is made, and nothing is said of the holder
		wantAddresses(t, a, "tang", "*tang@example.test")
		wantAddresses(t, a, "holder", "*new@example.test")
		if m := lastTo(t, f.srv, "tang@example.test"); strings.Contains(m.Text, "new@example.test") {
			t.Fatal(m.Text)
		}
		f.user(t, "squat", "another@example.test", false)
		f.link(t, c, "two", "another")
		wantAddresses(t, a, "tang", "*tang@example.test, another@example.test provider:two")
		wantAddresses(t, a, "squat", "")
		if n := len(f.root.audit(t, "email_released")); n != 1 {
			t.Fatalf("email_released: %d", n)
		}
	})
}

// The person's own address, not proved yet, is verified by the sign-in.
func TestLinkingVerifiesTheAccountsOwnAddress(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "New@example.test", false)
		f.link(t, c, "one", "new")
		wantAddresses(t, a, "tang", "*New@example.test provider:one")
		if n := len(f.root.audit(t, "email_added")); n != 0 {
			t.Fatalf("email_added: %d", n)
		}
	})
}

// A link that connects repositories adds nothing until the person makes it sign them in.
func TestARepositoryLinkRecordsItsAddressOnlyAsASignIn(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "", false)
		if err := store.InsertLink(context.Background(), a.st.Q(), store.Link{ID: "REPOS00001", ProviderID: "one", UserID: mustUserID(t, a, "tang"), Subject: "s-new",
			Email: "new@example.test", EmailTrusted: true, Created: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		if loc := idp.signIn2(t, a.newClient(""), "one", "new", nil); loc != "/login?sso_error=not_for_signin" {
			t.Fatal(loc)
		}
		wantAddresses(t, a, "tang", "")
		f.link(t, c, "one", "new")
		wantAddresses(t, a, "tang", "*new@example.test provider:one")
	})
}

// An organisation's provider vouches for the domains it verified alone, and a
// link its rule made records the address once the person makes it theirs.
func TestAnOrganisationsProviderRecordsOnlyAddressesOnItsDomains(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		link := func(c *client, who string) {
			t.Helper()
			if loc := idp.signIn2(t, c, "acme-sso", who, map[string]any{"intent": "link", "return": "/settings"}); loc != "/settings" {
				t.Fatal(loc)
			}
		}
		link(f.member(t, f.admB, "out"), "stranger")
		wantAddresses(t, a, "out", "")
		link(f.member(t, f.admB, "in"), "newbie")
		wantAddresses(t, a, "in", "*newbie@acme.example provider:acme-sso")

		// Scoped: the sign-in adds nothing after the person removed the address.
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		scoped := a.newClient("")
		if loc := idp.signIn2(t, scoped, "acme-sso", "vera", nil); loc != "/" {
			t.Fatal(loc)
		}
		if err := store.SetEmail(context.Background(), a.st.Q(), vera, "vera@home.example", true, ""); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(vera)
		idp.signIn2(t, a.newClient(""), "acme-sso", "vera", nil)
		wantAddresses(t, a, "vera", "*vera@home.example")
		link(f.signInAs(t, "vera"), "vera")
		wantAddresses(t, a, "vera", "*vera@home.example, vera@acme.example provider:acme-sso")
	})
}

func TestASAMLLinkRecordsItsAddressOnlyWithTheOptIn(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := samlFixture(t, a, idp, nil)
		link := func(user string) {
			t.Helper()
			c := a.addUser(user, pw, "member")
			idp.reset()
			idp.setSession(func(x *crewjamsaml.Session) {
				x.NameID = "saml-" + user
				x.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", user+"@example.test")}
			})
			at := idp.begin(t, c, samlSlug, map[string]any{"intent": "link", "return": "/settings"})
			if r := c.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/settings" {
				t.Fatalf("%d %s", r.code, r.resp.Header.Get("Location"))
			}
		}
		link("plain")
		wantAddresses(t, a, "plain", "")
		admin.do("PATCH", "/api/admin/providers/"+samlSlug, map[string]any{"mergeVerifiedEmail": true}).want(t, 200, "")
		link("trusted")
		wantAddresses(t, a, "trusted", "*trusted@example.test provider:"+samlSlug)
	})
}

// The SAML answer comes without the session's cookie: an attempt whose session
// ended meanwhile links nothing and records no address, whichever route began it.
func TestASAMLLinkEndsWithTheSessionThatStartedIt(t *testing.T) {
	t.Parallel()
	idp := newFakeSAML(t, false)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := samlFixture(t, a, idp, nil)
		admin.do("PATCH", "/api/admin/providers/"+samlSlug, map[string]any{"mergeVerifiedEmail": true}).want(t, 200, "")
		for user, start := range map[string]struct {
			path string
			body map[string]any
		}{
			"vic": {"/api/auth/saml/" + samlSlug + "/start", map[string]any{"intent": "link", "return": "/settings"}},
			"val": {"/api/account/links/" + samlSlug + "/start", map[string]any{"purpose": "signin", "return": "/settings"}},
		} {
			c := a.addUser(user, pw, "member")
			idp.reset()
			idp.setSession(func(x *crewjamsaml.Session) {
				x.NameID = "saml-" + user
				x.CustomAttributes = []crewjamsaml.Attribute{samlAttr("mail", user+"@example.test")}
			})
			at := idp.beginVia(t, c, samlSlug, start.path, start.body)
			// Another session of the person changes the password: this one ends.
			other := a.newClient("")
			other.do("POST", "/api/login", good(user)).want(t, 200, "")
			other.do("POST", "/api/account/password", map[string]any{"current": pw, "new": pw + "-2"}).want(t, 204, "")
			c.do("GET", "/api/account", nil).want(t, 401, "")
			if r := c.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/settings?sso_error=expired" {
				t.Fatalf("%s: %d %s", user, r.code, r.resp.Header.Get("Location"))
			}
			wantAddresses(t, a, user, "")
			if links := other.do("GET", "/api/account/links", nil).want(t, 200, "").body["links"].([]any); len(links) != 0 {
				t.Fatalf("%s: %v", user, links)
			}
			// A session that lives goes on to the end.
			at = idp.beginVia(t, other, samlSlug, start.path, start.body)
			if r := other.postACS(samlSlug, at.response, at.relay, at.cookie); r.resp.Header.Get("Location") != "/settings" {
				t.Fatalf("%s: %d %s", user, r.code, r.resp.Header.Get("Location"))
			}
			wantAddresses(t, a, user, "*"+user+"@example.test provider:"+samlSlug)
		}
	})
}

// An address the person asked for and that waited for its link waits no more
// once linking recorded it: neither as the new primary nor as a further one.
func TestLinkingSettlesAClaimOfTheSameAddress(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		f.user(t, "squat", "new@example.test", false)
		f.user(t, "squat2", "another@example.test", false)
		c := f.user(t, "tang", "tang@example.test", true)
		if r := c.do("PATCH", "/api/account", map[string]any{"email": "New@example.test"}).want(t, 200, ""); r.body["emailPending"] != "New@example.test" {
			t.Fatal(r.raw)
		}
		c.do("POST", "/api/account/emails", map[string]any{"email": "Another@example.test"}).want(t, 202, "")

		// Linking one address leaves the claim of the other.
		f.link(t, c, "two", "another")
		r := c.do("GET", "/api/account", nil).want(t, 200, "")
		if r.body["emailPending"] != "New@example.test" || strings.Contains(r.raw, "Another@example.test") {
			t.Fatal(r.raw)
		}
		f.link(t, c, "one", "new")
		r = c.do("GET", "/api/account", nil).want(t, 200, "")
		if r.body["emailPending"] != nil || r.user()["email"] != "tang@example.test" {
			t.Fatal(r.raw)
		}
		wantAddresses(t, a, "tang", "*tang@example.test, another@example.test provider:two, new@example.test provider:one")
	})
}

// Two links at once: one address goes to one account, and both links are made;
// one account that links two providers has one primary and loses neither address.
func TestLinksAtOnceKeepEachAddressOnce(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		both := func(c1, c2 *client, who1, who2 string) {
			t.Helper()
			body := map[string]any{"intent": "link", "return": "/settings"}
			at1 := idp.beginAt(t, c1, "/api/auth/oidc/one/start", "/api/auth/oidc/one/callback", who1, body)
			at2 := idp.beginAt(t, c2, "/api/auth/oidc/two/start", "/api/auth/oidc/two/callback", who2, body)
			var wg sync.WaitGroup
			locs := make([]string, 2)
			wg.Go(func() { locs[0], _ = finish(t, c1, at1.cb) })
			wg.Go(func() { locs[1], _ = finish(t, c2, at2.cb) })
			wg.Wait()
			if locs[0] != "/settings" || locs[1] != "/settings" {
				t.Fatal(locs)
			}
		}
		both(f.user(t, "ann", "", false), f.user(t, "bob", "", false), "new", "twin")
		if ann, bob := addresses(t, a, "ann"), addresses(t, a, "bob"); (ann == "") == (bob == "") {
			t.Fatalf("ann %q, bob %q", ann, bob)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM linked_accounts WHERE signin = 1`); n != 2 {
			t.Fatalf("%d links", n)
		}
		// One person, two providers, two sessions.
		a.exec(t, `DELETE FROM linked_accounts`)
		a.exec(t, `DELETE FROM user_emails`)
		c1 := f.user(t, "cid", "", false)
		c2 := a.newClient("")
		c2.do("POST", "/api/login", good("cid")).want(t, 200, "")
		both(c1, c2, "new", "another")
		if got := addresses(t, a, "cid"); strings.Count(got, "*") != 1 || !contains(got, "new@example.test", "another@example.test") {
			t.Fatal(got)
		}
	})
}

// Every way to start a link asks for a fresh session.
func TestEveryStartOfALinkAsksForAFreshSession(t *testing.T) {
	t.Parallel()
	idp := linkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newLinkFx(t, a, idp)
		c := f.user(t, "tang", "", false)
		a.clock.Advance(11 * time.Minute)
		wantReverify(t, c.do("POST", "/api/auth/oidc/one/start", map[string]any{"intent": "link"}))
		c.do("POST", "/api/auth/oidc/one/start", map[string]any{"intent": "login"}).want(t, 200, "")
		c.reverify(t)
		c.do("POST", "/api/auth/oidc/one/start", map[string]any{"intent": "link"}).want(t, 200, "")
	})
}
