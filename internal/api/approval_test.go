package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// Approving new members (5.14, part 2, Core's docs/api.md "Approving new
// members"): with registration.approval on, every membership a person starts
// themselves is a join request its administrators decide: a registration, a
// single sign-on that would join, a domain's automatic join, and an account
// joining by domain. An invitation is not held.

func approvalOn(t *testing.T, c *client, tenant string) {
	t.Helper()
	c.do("PUT", "/api/admin/tenants/"+tenant+"/settings/registration.approval", map[string]any{"value": true}).want(t, 200, "")
}

func openOrgRegistration(t *testing.T, c *client, tenant string) {
	t.Helper()
	c.do("PUT", "/api/admin/tenants/"+tenant+"/settings/registration.mode", map[string]any{"value": "open"}).want(t, 200, "")
}

// held registers username in the organisation the page names and follows the
// link: the answer is the request, and nobody is made or signed in.
func (f *joinFx) held(t *testing.T, c *client, username, email string, extra map[string]any) (token string) {
	t.Helper()
	body := map[string]any{"username": username, "name": username, "email": email}
	for k, v := range extra {
		body[k] = v
	}
	tok := f.mailed(t, email, func() { reg(c, body).want(t, 202, "") }).Token(t)
	r := c.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 202, "")
	req, _ := r.body["request"].(map[string]any)
	if req == nil || req["state"] != "pending" || req["tenant"].(map[string]any)["slug"] != "acme" || req["username"] != username {
		t.Fatalf("the confirmation answers the request: %s", r.raw)
	}
	if _, ok := r.body["user"]; ok {
		t.Fatalf("a held registration signs nobody in: %s", r.raw)
	}
	if !mustNoUser(f.a, username) {
		t.Fatal("a held registration made an account before it was approved")
	}
	return tok
}

// A registration the page names an organisation for is held while approval is
// on (no account, no personal space), and approving makes the account; an
// invitation into the same organisation is not held; denying and expiry leave
// nothing behind and free the username.
func TestAHeldRegistrationMakesNoAccountUntilApproved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		openOrgRegistration(t, f.admB, f.tenB)
		anon := a.newClient("")

		// Off (the default): the registration makes the account as before.
		off := f.mailed(t, "off@elsewhere.example", func() {
			reg(anon, map[string]any{"tenant": "acme", "username": "offa", "email": "off@elsewhere.example"}).want(t, 202, "")
		}).Token(t)
		anon.do("POST", "/api/register/confirm", map[string]any{"token": off}).want(t, 201, "")

		approvalOn(t, f.admB, f.tenB)
		tok := f.held(t, anon, "rita", "rita@elsewhere.example", map[string]any{"tenant": "acme"})
		if rowCount(t, a, `SELECT COUNT(*) FROM registrations`) != 0 || rowCount(t, a, `SELECT COUNT(*) FROM join_requests WHERE state = 'pending'`) != 1 {
			t.Fatal("the registration did not become a request")
		}
		// It holds the username, and the waiting page shows it.
		reg(anon, map[string]any{"tenant": "acme", "username": "rita", "email": "rita2@elsewhere.example"}).want(t, 409, "exists")
		if s := joinStatus(anon, tok).want(t, 200, ""); s.body["state"] != "pending" {
			t.Fatal(s.raw)
		}
		// The administrators are told, through the same notification.
		if n := f.admB.do("GET", "/api/notifications", nil).want(t, 200, "").raw; !strings.Contains(n, "join_requested") || !strings.Contains(n, "rita") {
			t.Fatalf("B's administrator is not told: %s", n)
		}

		// Approved: the account, its personal space, and the mail.
		id := pendingID(t, f.admB, f.tenB)
		m := f.mailed(t, "rita@elsewhere.example", func() {
			f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		})
		if !strings.Contains(m.Subject+m.Text, "Acme") {
			t.Fatalf("the approval mail: %+v", m)
		}
		u := userTenant(t, a, "rita")
		if u.TenantID != f.tenB || u.Role != "member" || !u.EmailVerified {
			t.Fatalf("%+v", u)
		}
		c := a.newClient("")
		c.do("POST", "/api/login", map[string]any{"identifier": "rita", "password": pw}).want(t, 200, "")
		c.personalSpace()

		// An invitation is already an administrator's approval: not held.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv, "username": "ines", "name": "Ines", "password": pw}).want(t, 201, "")
		if userTenant(t, a, "ines").TenantID != f.tenB {
			t.Fatal("the invited person is not in the organisation")
		}

		// Denied: no account, the username is free again.
		tok2 := f.held(t, anon, "carl", "carl@elsewhere.example", map[string]any{"tenant": "acme"})
		id2 := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id2+"/deny", nil).want(t, 200, "")
		if !mustNoUser(a, "carl") {
			t.Fatal("a denied registration made an account")
		}
		if s := joinStatus(anon, tok2).want(t, 200, ""); s.body["state"] != "denied" {
			t.Fatal(s.raw)
		}

		// Expired after 30 days: no account, and it cannot be approved any more.
		f.held(t, anon, "erin", "erin@elsewhere.example", map[string]any{"tenant": "acme"})
		a.clock.Advance(31 * 24 * time.Hour)
		f.admB = a.newClient("") // the administrator's session ended with the month
		f.admB.do("POST", "/api/login", good("adm-b")).want(t, 200, "")
		items := f.admB.do("GET", joinPath(f.tenB)+"?state=all", nil).want(t, 200, "").body["items"].([]any)
		var erin string
		for _, it := range items {
			if m := it.(map[string]any); m["username"] == "erin" {
				erin = m["id"].(string)
				if m["state"] != "expired" {
					t.Fatalf("after 30 days: %v", m)
				}
			}
		}
		f.admB.do("POST", joinPath(f.tenB)+"/"+erin+"/approve", map[string]any{}).want(t, 409, "join_decided")
		if !mustNoUser(a, "erin") {
			t.Fatal("an expired registration made an account")
		}
	})
}

// The site's own registration (the personal home) is held the same way when
// the site turns approval on; the site's administrators decide.
func TestTheSitesRegistrationIsHeldToo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		root.putSetting("registration.approval", true).want(t, 200, "")
		root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		root.putSetting("legal.version", "s1").want(t, 200, "")
		agree(root, "site", "s1").want(t, 200, "")
		anon := a.newClient("")
		reg(anon, map[string]any{"username": "dina", "email": "dina@example.test", "acceptTerms": true}).want(t, 202, "")
		tok := srv.Wait(1)[0].Token(t)
		r := anon.do("POST", "/api/register/confirm", map[string]any{"token": tok}).want(t, 202, "")
		if r.body["request"] == nil || !mustNoUser(a, "dina") {
			t.Fatal(r.raw)
		}
		id := pendingID(t, root, store.DefaultTenantID)
		root.do("POST", joinPath(store.DefaultTenantID)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		// What she agreed to when she registered is recorded with the account, so she is not asked again at once.
		dina := a.newClient("")
		dina.do("POST", "/api/login", map[string]any{"identifier": "dina", "password": pw}).want(t, 200, "")
		dina.do("GET", "/api/spaces", nil).want(t, 200, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM terms_acceptances WHERE user_id = ? AND layer = 'site' AND version = 's1'`, mustUserID(t, a, "dina")); n != 1 {
			t.Fatalf("%d agreements recorded", n)
		}
	})
}

// A domain's automatic join is held while approval is on, at sign-up and for
// an account that exists (when it asks, and at its sign-in); approving adds the
// membership and denying leaves the account as it was.
func TestADomainsAutoJoinIsHeld(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		approvalOn(t, f.admB, f.tenB)
		anon := a.newClient("")

		// At sign-up: a request, no account.
		f.request(t, anon, "bob", "bob@acme.example")
		id := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		if u := userTenant(t, a, "bob"); u.TenantID != f.tenB || u.Role != "member" {
			t.Fatalf("%+v", u)
		}

		// An account's own sign-in is where the automatic join is held: a request, no membership.
		ann := personalAccount(t, a, "ann", "ann@acme.example", true)
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("joined at sign-in with approval on")
		}
		id = pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/deny", nil).want(t, 200, "")
		// Asking is hers to do: 202 and a request, no membership until approved.
		r := ann.do("POST", "/api/join-requests", map[string]any{"tenant": "acme"}).want(t, 202, "")
		if r.body["request"] == nil || r.body["joined"] != nil {
			t.Fatalf("an account's request is held: %s", r.raw)
		}
		if j := ann.do("GET", "/api/account/joinable", nil).want(t, 200, "").body["organizations"].([]any); len(j) != 1 || j[0].(map[string]any)["join"] != "request" || j[0].(map[string]any)["request"] == nil {
			t.Fatalf("the organization is one to ask, with the request waiting: %v", j)
		}
		if _, in := memberOf(t, a, f.tenB, "ann"); in {
			t.Fatal("a member before approval")
		}
		id = pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		if m, in := memberOf(t, a, f.tenB, "ann"); !in || m.Role != "member" {
			t.Fatalf("%+v", m)
		}

		// Another person's sign-in: the same.
		ben := personalAccount(t, a, "ben", "ben@acme.example", true)
		if _, in := memberOf(t, a, f.tenB, "ben"); in {
			t.Fatal("joined at sign-in with approval on")
		}
		id = pendingID(t, f.admB, f.tenB)
		// Signing in again asks nothing new while it waits.
		a.newClient("").do("POST", "/api/login", good("ben")).want(t, 200, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM join_requests WHERE state = 'pending'`); n != 1 {
			t.Fatalf("%d pending requests", n)
		}
		// Denied: the account is as it was, and signing in does not ask again.
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/deny", nil).want(t, 200, "")
		a.newClient("").do("POST", "/api/login", good("ben")).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "ben"); in {
			t.Fatal("a denied account joined")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM join_requests WHERE state = 'pending'`); n != 0 {
			t.Fatalf("a denied person was asked again: %d pending", n)
		}
		ben.do("GET", "/api/account", nil).want(t, 200, "")

		// Approval off again: the domain joins at once, as before.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/registration.approval", map[string]any{"value": false}).want(t, 200, "")
		cy := personalAccount(t, a, "cy", "cy@acme.example", true)
		if _, in := memberOf(t, a, f.tenB, "cy"); !in {
			t.Fatal("approval off: the domain does not join")
		}
		cy.do("GET", "/api/account", nil).want(t, 200, "")
	})
}

// A site social provider's sign-in on a domain that joins automatically is held.
func TestASocialSignInOnAnAutoDomainIsHeld(t *testing.T) {
	t.Parallel()
	idp := newIDPFor(t, "soc")
	idp.addUser("alice", testidp.Claims{"sub": "sub-alice", "preferred_username": "alice", "email": "alice@acme.example", "email_verified": true, "name": "alice"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newJoinFx(t, a)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social", "mergeVerifiedEmail": true})).want(t, 201, "")
		setJoin(f.admB, f.tenB, "acme.example", "auto").want(t, 200, "")
		approvalOn(t, f.admB, f.tenB)
		c := a.newClient("")
		loc := idp.signIn2(t, c, "soc", "alice", nil)
		tok, ok := strings.CutPrefix(loc, "/register/waiting#")
		if !ok || signedInAs(t, c) != "" || !mustNoUser(a, "alice") {
			t.Fatalf("held: %s", loc)
		}
		if s := joinStatus(a.newClient(""), tok).want(t, 200, ""); s.body["state"] != "pending" {
			t.Fatal(s.raw)
		}
		id := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		if loc, c := func() (string, *client) { c := a.newClient(""); return idp.signIn2(t, c, "soc", "alice", nil), c }(); loc != "/" || signedInAs(t, c) != "alice" {
			t.Fatalf("after approval: %s", loc)
		}
	})
}

// An organisation's own single sign-on that would make an account (just in
// time), or put an existing account in by its domain rule, holds the person
// for approval instead.
func TestASingleSignOnThatWouldJoinIsHeld(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		approvalOn(t, f.admB, f.tenB)

		// Just in time: no account, the waiting page.
		c := a.newClient("")
		loc := idp.signIn2(t, c, "acme-sso", "newbie", nil)
		tok, ok := strings.CutPrefix(loc, "/register/waiting#")
		if !ok || signedInAs(t, c) != "" || !mustNoUser(a, "newbie") {
			t.Fatalf("just in time: %s", loc)
		}
		if s := joinStatus(a.newClient(""), tok).want(t, 200, ""); s.body["state"] != "pending" || s.body["username"] != "newbie" {
			t.Fatal(s.raw)
		}
		id := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		c = a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "newbie", nil); loc != "/" || signedInAs(t, c) != "newbie" || userTenant(t, a, "newbie").TenantID != f.tenB {
			t.Fatalf("after approval: %s", loc)
		}

		// An existing account by the domain rule: no membership, no link, no session.
		f.personal(t, "vera", "vera@acme.example", true, false)
		c = a.newClient("")
		loc = idp.signIn2(t, c, "acme-sso", "vera", nil)
		if _, ok := strings.CutPrefix(loc, "/register/waiting#"); !ok || signedInAs(t, c) != "" {
			t.Fatalf("auto-link: %s", loc)
		}
		if _, in := memberOf(t, a, f.tenB, "vera"); in || rowCount(t, a, `SELECT COUNT(*) FROM linked_accounts WHERE user_id = ?`, mustUserID(t, a, "vera")) != 0 {
			t.Fatal("the account was joined or linked before approval")
		}
		// Again while it waits: no second request.
		if loc2 := idp.signIn2(t, a.newClient(""), "acme-sso", "vera", nil); !strings.Contains(loc2, "sso_error=join_pending") {
			t.Fatalf("a second request: %s", loc2)
		}
		id = pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		if _, in := memberOf(t, a, f.tenB, "vera"); !in {
			t.Fatal("not a member after approval")
		}
		c = a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" || signedInAs(t, c) != "vera" {
			t.Fatalf("after approval: %s", loc)
		}
	})
}
