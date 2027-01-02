package api_test

import (
	"context"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// The SSO auto-link rule (3.7, owner 2026-11-29): an organisation's own single
// sign-on signs in to an existing personal account only when the identity
// provider's address is marked verified, is on a verified domain of that
// organisation, and is a verified address of that account; never for a site
// administrator. The session so made is for that organisation only. These tests
// are the refusals first: every one of them must leave the account as it was
// (no link, no membership, nobody signed in to it).

type autoLinkFx struct {
	*ssoFx
	idp *fakeIDP
}

func newAutoLinkFx(t *testing.T, a *acc, idp *fakeIDP) *autoLinkFx {
	t.Helper()
	f := &autoLinkFx{ssoFx: newSSOFx(t, a, idp), idp: idp}
	// Acme's registration is open, so that its sign-ins make memberships; Beta's own provider is there to prove another organisation's cannot reach Acme.
	f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true})
	f.orgProvider(t, f.admC, f.tenC, "beta-sso", map[string]any{"_open": true})
	return f
}

// autoLinkIDP is the identity provider with the people of the tests.
func autoLinkIDP(t *testing.T) *fakeIDP {
	idp := newIDPFor(t, "acme-sso")
	idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/beta-sso/callback")
	for _, p := range []struct {
		key, email string
		verified   bool
	}{
		{"vera", "vera@acme.example", true},
		{"vera-unmarked", "vera@acme.example", false},
		{"vera-elsewhere", "vera@beta.example", true},
		{"unv", "unv@acme.example", true},
		{"boss", "boss@acme.example", true},
		{"dis", "dis@acme.example", true},
		{"vera-twin", "vera@acme.example", true},
		{"stranger", "vera@elsewhere.example", true},
		{"newbie", "newbie@acme.example", true},
	} {
		sub := "s-" + p.key
		if p.key == "vera-twin" {
			sub = "s-twin"
		}
		idp.addUser(p.key, testidp.Claims{"sub": sub, "preferred_username": p.key, "email": p.email, "email_verified": p.verified, "name": p.key})
	}
	return idp
}

// personal makes a personal account with an address (verified or not).
func (f *autoLinkFx) personal(t *testing.T, username, email string, verified, siteAdmin bool) string {
	t.Helper()
	role := "member"
	if siteAdmin {
		role = "admin"
	}
	u, err := f.a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Name: username, Email: email, EmailVerified: verified, Role: role, Password: pw, SiteAdmin: siteAdmin})
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// untouched checks that the account has no link, no membership, and no session
// was made for it.
func (f *autoLinkFx) untouched(t *testing.T, user string) {
	t.Helper()
	if n := rowCount(t, f.a, `SELECT COUNT(*) FROM linked_accounts WHERE user_id = ?`, user); n != 0 {
		t.Errorf("%d links were made", n)
	}
	if n := rowCount(t, f.a, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ?`, user); n != 0 {
		t.Errorf("%d memberships were made", n)
	}
	if n := rowCount(t, f.a, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, user); n != 0 {
		t.Errorf("%d sessions were made", n)
	}
}

func (f *autoLinkFx) refused(t *testing.T, slug, who, user, wantLoc string) {
	t.Helper()
	c := f.a.newClient("")
	loc := f.idp.signIn2(t, c, slug, who, nil)
	as := signedInAs(t, c)
	name := mustUsername(t, f.a, user)
	switch {
	case as == name:
		t.Errorf("%s as %s: signed in to the account", slug, who)
	case wantLoc != "" && (loc != wantLoc || as != ""):
		t.Errorf("%s as %s: %q signed in as %q", slug, who, loc, as)
	}
	f.untouched(t, user)
}

func mustUsername(t *testing.T, a *acc, id string) string {
	t.Helper()
	u, err := store.GetUser(context.Background(), a.st.Q(), store.AllTenants(), id)
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}

func TestSSOAutoLinkRefusals(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		const inUse = "/login?sso_error=email_in_use"

		// The address is verified, on the domain, the account's... but the provider does not mark it verified.
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		f.refused(t, "acme-sso", "vera-unmarked", vera, inUse)

		// The account holds the address, but not verified: not a link (the address is the
		// sign-in's to take, as for every address, and the account stays as it was).
		unv := f.personal(t, "unv", "unv@acme.example", false, false)
		c := a.newClient("")
		f.idp.signIn2(t, c, "acme-sso", "unv", nil)
		if signedInAs(t, c) == "unv" {
			t.Error("signed in to an account that holds the address unverified")
		}
		f.untouched(t, unv)

		// A site administrator, never: not by the address, not by anything.
		boss := f.personal(t, "boss", "boss@acme.example", true, true)
		f.refused(t, "acme-sso", "boss", boss, inUse)

		// An address of another domain is not Acme's to vouch for.
		elsewhere := f.personal(t, "stranger", "vera@elsewhere.example", true, false)
		f.refused(t, "acme-sso", "stranger", elsewhere, "")

		// Another organisation's provider cannot reach an Acme address, nor an address of its own domain
		// that this account does not hold.
		f.refused(t, "beta-sso", "vera", vera, "")
		f.untouched(t, vera)

		// The provider asserts an address of Beta's domain at Acme's provider: not Acme's to vouch for,
		// whoever holds it.
		other := f.personal(t, "veb", "vera@beta.example", true, false)
		f.refused(t, "acme-sso", "vera-elsewhere", other, "")

		// A disabled account, and a disabled organisation.
		dis := f.personal(t, "dis", "dis@acme.example", true, false)
		f.root.do("PATCH", "/api/users/"+dis, map[string]any{"disabled": true}).want(t, 200, "")
		f.refused(t, "acme-sso", "dis", dis, inUse)
		f.root.do("PATCH", "/api/users/"+dis, map[string]any{"disabled": false}).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": true}).want(t, 200, "")
		f.refused(t, "acme-sso", "dis", dis, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"disabled": false}).want(t, 200, "")

		// An organisation that takes nobody by its single sign-on (invitation only, or closed) makes no
		// membership, so no link either.
		for _, mode := range []string{"invite", "closed"} {
			setMode(t, f.admB, f.tenB, mode)
			f.refused(t, "acme-sso", "dis", dis, map[string]string{"invite": "/login?sso_error=invite_required", "closed": "/login?sso_error=registration_closed"}[mode])
		}
		setMode(t, f.admB, f.tenB, "open")

		// An account that already has an identity linked at this provider is not given a second one.
		f.link(t, f.providerID(t, "acme-sso"), "dis", "s-other-identity")
		f.refused2(t, "acme-sso", "dis", inUse)
	})
}

// providerID is the id of the provider with the slug.
func (f *autoLinkFx) providerID(t *testing.T, slug string) string {
	t.Helper()
	var id string
	if err := f.a.st.Q().QueryRow(context.Background(), `SELECT id FROM providers WHERE slug = ?`, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// refused2 is refused for an account that already has a link (so untouched does not apply): nobody is signed in.
func (f *autoLinkFx) refused2(t *testing.T, slug, who, wantLoc string) {
	t.Helper()
	c := f.a.newClient("")
	if loc := f.idp.signIn2(t, c, slug, who, nil); loc != wantLoc || signedInAs(t, c) != "" {
		t.Errorf("%s as %s: %q signed in as %q", slug, who, loc, signedInAs(t, c))
	}
}

// A site provider (an SSO routed to the organisation) never links by the address: only the organisation's own does.
func TestASiteProviderNeverAutoLinks(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	site := newIDPFor(t, "m")
	site.addUser("vera", testidp.Claims{"sub": "s-site-vera", "preferred_username": "vera", "email": "vera@acme.example", "email_verified": true, "name": "Vera"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		setMode(t, f.root, "", "open")
		f.root.do("POST", "/api/admin/providers", site.providerBody("m", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		c := a.newClient("")
		if loc := site.signIn2(t, c, "m", "vera", nil); loc != "/login?sso_error=email_in_use" || signedInAs(t, c) != "" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		f.untouched(t, vera)
	})
}

// The rule met: the person is in by the organisation's single sign-on, with a
// membership by "sso", a link made by the rule, and a session for Acme alone.
func TestSSOAutoLinkSignsInForTheOrganisationOnly(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		// A personal space of theirs, which the session must not reach.
		own := f.signInAs(t, "vera")
		homeSpace := own.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		_ = homeSpace

		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" || signedInAs(t, c) != "vera" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, vera)
		if err != nil || m.Via != store.ViaSSO || m.Role != "member" || m.State != store.MemberActive {
			t.Fatalf("%+v %v", m, err)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM linked_accounts WHERE user_id = ? AND scoped = 1`, vera); n != 1 {
			t.Fatalf("%d scoped links", n)
		}
		// In Acme: its spaces and pages.
		c.do("GET", "/api/spaces", nil).want(t, 200, "")
		// Not the account, not the home, not another organisation: no organisation made under the
		// account, no request to join another, no preference of the person's.
		for _, req := range [][2]string{{"GET", "/api/account"}, {"POST", "/api/account/password"}, {"POST", "/api/account/tokens"}, {"PATCH", "/api/account"}, {"POST", "/api/account/passkeys/begin"}, {"POST", "/api/account/export"},
			{"DELETE", "/api/account/tenants/" + f.tenB}, {"PATCH", "/api/users/" + vera}, {"POST", "/api/oauth/consent"},
			{"POST", "/api/tenants"}, {"POST", "/api/join-requests"}, {"PATCH", "/api/prefs"}, {"GET", "/api/prefs"}} {
			c.do(req[0], req[1], map[string]any{}).want(t, 403, "session_scoped")
		}
		// Nor does it link the account to a provider, or start anything but a sign-in or a verification:
		// a link made from it would sign in to the whole account afterwards.
		for _, intent := range []string{"link", "setup", "invite"} {
			c.do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": intent}).want(t, 403, "session_scoped")
		}
		c.do("POST", "/api/auth/oidc/acme-sso/start", map[string]any{"intent": "login"}).want(t, 200, "")
		c.headers[tenantHeader] = store.DefaultTenantID
		c.do("GET", "/api/spaces", nil).want(t, 403, "session_scoped")
		c.do("GET", "/api/spaces/"+homeSpace+"/pages", nil).want(t, 403, "session_scoped")
		c.headers[tenantHeader] = f.tenC
		c.do("GET", "/api/spaces", nil).want(t, 404, "not_found") // an organisation they are not in is one that does not exist
		delete(c.headers, tenantHeader)
		// The session of a second sign-in through the link is scoped as well.
		c2 := a.newClient("")
		if idp.signIn2(t, c2, "acme-sso", "vera", nil) != "/" {
			t.Fatal("the link does not sign in")
		}
		c2.do("POST", "/api/account/password", map[string]any{}).want(t, 403, "session_scoped")
		// Their own way in is the whole account, and the membership stays.
		full := f.signInAs(t, "vera")
		full.do("GET", "/api/spaces/"+homeSpace+"/pages", nil).want(t, 200, "")
		// Another identity of the same address at the provider is not the same person: refused.
		c3 := a.newClient("")
		if loc := idp.signIn2(t, c3, "acme-sso", "vera-twin", nil); loc != "/login?sso_error=email_in_use" || signedInAs(t, c3) != "" {
			t.Fatalf("a second identity: %q %q", loc, signedInAs(t, c3))
		}
		// Linking the identity themself, signed in as the account, makes the link theirs: whole sessions.
		own2 := f.signInAs(t, "vera")
		idp.signIn2(t, own2, "acme-sso", "vera", map[string]any{"intent": "link"})
		if n := rowCount(t, a, `SELECT COUNT(*) FROM linked_accounts WHERE user_id = ? AND scoped = 1`, vera); n != 0 {
			t.Fatalf("the link is still scoped: %d", n)
		}
		c4 := a.newClient("")
		idp.signIn2(t, c4, "acme-sso", "vera", nil)
		c4.do("GET", "/api/account/tokens", nil).want(t, 200, "")
	})
}

// signInAs signs a personal account in by its password.
func (f *autoLinkFx) signInAs(t *testing.T, username string) *client {
	t.Helper()
	c := f.a.newClient("")
	c.do("POST", "/api/login", good(username)).want(t, 200, "")
	return c
}

// A person who left the organisation is not made a member again by its single
// sign-on at their next sign-in with their address: leaving is theirs, and only
// their own act (an invitation they accept, a request they make) puts them back.
func TestSSOAutoLinkNeverPutsBackAPersonWhoLeft(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" || signedInAs(t, c) != "vera" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		full := f.signInAs(t, "vera")
		full.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM join_declined WHERE user_id = ? AND tenant_id = ?`, vera, f.tenB); n != 1 {
			t.Fatalf("join_declined: %d", n)
		}
		c2 := a.newClient("")
		loc := idp.signIn2(t, c2, "acme-sso", "vera", nil)
		if as := signedInAs(t, c2); as != "" {
			t.Errorf("signed in as %q (%q)", as, loc)
		}
		if _, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, vera); err == nil {
			t.Error("the organisation's single sign-on put back a person who left")
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM join_declined WHERE user_id = ? AND tenant_id = ?`, vera, f.tenB); n != 1 {
			t.Errorf("join_declined went: %d", n)
		}
	})
}

// The address is the account's verified one when the link is made, not only when
// it was read: an address the account loses between the read and the link (here,
// taken off the account when the rule reads the organisation's domains, which
// comes after the read of the address) makes no link and no membership.
func TestSSOAutoLinkChecksTheAddressAgainWhereItLinks(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	var armed atomic.Pointer[func()]
	opts := providersOpts()
	opts.mod = func(cfg *auth.Config) {
		domainsOf := cfg.OrgDomains
		cfg.OrgDomains = func(ctx context.Context, tenant string) []string {
			if armed.Load() != nil && calledFrom(".autoLink") {
				if fn := armed.Swap(nil); fn != nil {
					(*fn)()
				}
			}
			return domainsOf(ctx, tenant)
		}
	}
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		lose := func() {
			if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM user_emails WHERE user_id = ?`, vera); err != nil {
				t.Error(err)
			}
		}
		armed.Store(&lose)
		c := a.newClient("")
		loc := idp.signIn2(t, c, "acme-sso", "vera", nil)
		if armed.Load() != nil {
			t.Fatal("the rule did not read the domains")
		}
		if as := signedInAs(t, c); as == "vera" {
			t.Errorf("signed in to the account by an address it no longer has (%q)", loc)
		}
		f.untouched(t, vera)
	})
}

// calledFrom says whether a function whose name ends with suffix is on the stack.
func calledFrom(suffix string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, suffix) {
			return true
		}
		if !more {
			return false
		}
	}
}

// scopedAllowed are the routes outside a space and outside an organisation's
// administration that a session for one organisation only (made by its single
// sign-on by the domain rule) may use: what entering and working in that
// organisation needs, signing out, reading the session, and starting a sign-in
// or a verification. Every other one answers 403 session_scoped, a new one too.
var scopedAllowed = map[string]bool{
	// A page by its link: the session is nobody's outside its organisation (TestASessionOfOneOrganisationIsAGuestElsewhere).
	"POST /api/links/{link}/open": true, "GET /api/shared/{space}/{id}": true, "GET /api/shared/{space}/{id}/state": true, "GET /api/shared/{space}/{id}/files/{path...}": true,
	// The same for a save there: it is refused as nobody's where the reading is.
	"PUT /api/shared/{space}/{id}/lock": true, "PUT /api/shared/{space}/{id}": true, "PUT /api/shared/{space}/{id}/draft": true, "DELETE /api/shared/{space}/{id}/draft": true, "POST /api/shared/{space}/{id}/commit": true, "POST /api/shared/{space}/{id}/assets": true, "POST /api/shared/{space}/{id}/guest": true,
	// What is read in the organisation is reported from there.
	"POST /api/reports": true,

	"GET /api/meta": true, "GET /api/session": true, "POST /api/login": true, "POST /api/logout": true,
	"PUT /api/session/tenant": true, "GET /api/spaces": true, "GET /api/search": true, "POST /api/account/terms": true,
	"GET /api/groups": true, "GET /api/people": true, "GET /api/settings": true,
	"GET /api/todos": true, "GET /api/todos/due": true, "PATCH /api/todos/{id}": true, "DELETE /api/todos/{id}": true,
	"GET /api/notifications": true, "GET /api/notifications/unread": true, "POST /api/notifications/read": true,
	"GET /api/auth/providers": true, "POST /api/auth/discover": true, "GET /api/captcha": true,
	"GET /api/auth/{kind}/{slug}/start": true, "POST /api/auth/{kind}/{slug}/start": true,
	"GET /api/auth/oidc/{slug}/callback": true, "POST /api/auth/oidc/{slug}/callback": true,
	"GET /api/auth/github/{slug}/callback": true, "GET /api/auth/oauth2/{slug}/callback": true,
	"POST /api/auth/saml/{slug}/acs": true, "GET /api/auth/saml/{slug}/metadata": true,
	"POST /api/auth/passkey/begin": true, "POST /api/auth/passkey/finish": true,
	"POST /api/session/verify/passkey/begin": true, "POST /api/session/verify/passkey/finish": true,
	// An app signs in with it, and is for that organisation too (appproofs_test.go).
	"POST /api/app/signin": true, "POST /api/app/signin/finish": true,
	"GET /api/announcements/{id}": true, "POST /api/announcements/{id}/close": true,
	// A browser registers for, and opens, the organisation's notices (push_test.go); the choice of groups is the account's.
	"GET /api/notifications/push": true, "PUT /api/notifications/push": true, "DELETE /api/notifications/push": true, "GET /api/notifications/{id}": true,
}

// scopedMayUse is whether a scoped session may use the route: the space routes
// (each is entered by its space's organisation, which must be that one), an
// organisation's administration (a tenant key, through the same gate; never a
// write to an account by its id), and scopedAllowed.
func scopedMayUse(rt api.RouteInfo) bool {
	key := rt.Method + " " + rt.Pattern
	switch {
	case scopedAllowed[key], rt.Space:
		return true
	case strings.HasPrefix(rt.Pattern, "/api/users/") && rt.Method != "GET":
		return false
	}
	return rt.Key != "" && !rt.SiteAdmin && strings.HasPrefix(rt.Key, "tenant.")
}

// A session made by an organisation's single sign-on by the domain rule reaches
// that organisation and nothing of the person beyond it: every route outside
// the allowed ones is 403 session_scoped (an allow-list: a route added later is
// refused until it is let in), the session lists that organisation alone and
// says it is scoped, and the account's own page is refused.
func TestAScopedSessionIsRefusedOnEveryRouteButItsOrganisations(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		// Vera is in Beta too: the Acme session tells nothing of it.
		if _, err := store.AddMembership(context.Background(), a.st.Q(), store.NewMembership{Tenant: f.tenC, User: vera, Role: "admin", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(vera)
		home := ""
		for _, sp := range f.signInAs(t, "vera").do("GET", "/api/spaces", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any) {
			if m := sp.(map[string]any); m["personal"] == true {
				home = m["id"].(string)
			}
		}
		if home == "" {
			t.Fatal("no personal space")
		}
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "vera", nil); loc != "/" || signedInAs(t, c) != "vera" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		// What lists spaces lists none of the home's.
		for _, p := range []string{"/api/meta", "/api/spaces"} {
			if r := c.do("GET", p, nil).want(t, 200, ""); strings.Contains(r.raw, home) {
				t.Errorf("%s names the home's space: %s", p, r.raw)
			}
		}

		// The session: Acme alone, said to be scoped, and no address of the account.
		s := c.do("GET", "/api/session", nil).want(t, 200, "")
		u := s.user()
		if u["scoped"] != f.tenB || u["current"] != f.tenB || u["email"] != "" {
			t.Errorf("the session: %s", s.raw)
		}
		if l := u["tenants"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != f.tenB {
			t.Errorf("the session lists %v", l)
		}
		if strings.Contains(s.raw, f.tenC) || strings.Contains(s.raw, "Beta") {
			t.Errorf("the session names Beta: %s", s.raw)
		}
		// Not another organisation as the current one, nor the home.
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenC}).want(t, 403, "session_scoped")
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": store.DefaultTenantID}).want(t, 403, "session_scoped")
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}).want(t, 200, "")
		// A whole session of the same person does not say it is scoped.
		if u := f.signInAs(t, "vera").do("GET", "/api/session", nil).want(t, 200, "").user(); u["scoped"] != nil {
			t.Errorf("a whole session says scoped: %v", u["scoped"])
		}

		allowed, refused := 0, 0
		for _, rt := range api.Routes() {
			key := rt.Method + " " + rt.Pattern
			if key == "POST /api/logout" {
				continue // checked last: it ends the session
			}
			if !rt.Session {
				continue // it reads no session: it acts for nobody
			}
			// The organisation's own routes name Acme (another is its gate's to refuse).
			path := strings.ReplaceAll(rt.Pattern, "{tenant}", f.tenB)
			path = strings.ReplaceAll(path, "{path...}", "x.md")
			for strings.Contains(path, "{") {
				i := strings.Index(path, "{")
				j := strings.Index(path[i:], "}")
				path = path[:i] + fakeID + path[i+j+1:]
			}
			var body any
			if rt.Method != "GET" {
				body = map[string]any{}
			}
			var extra []string
			if rt.Upload {
				extra = []string{"Content-Type", "application/octet-stream"}
			}
			r := c.do(rt.Method, path, body, extra...)
			if scopedMayUse(rt) {
				allowed++
				if shape(r) == "403 session_scoped" {
					t.Errorf("%s: refused, and it is one the organisation's work needs", key)
				}
				continue
			}
			refused++
			if shape(r) != "403 session_scoped" {
				t.Errorf("%s: want 403 session_scoped, got %d %s", key, r.code, r.raw)
			}
		}
		if allowed < 150 || refused < 50 {
			t.Fatalf("%d allowed and %d refused", allowed, refused)
		}
		if signedInAs(t, c) != "vera" {
			t.Fatal("the walk ended the session")
		}
		c.do("POST", "/api/logout", map[string]any{}).want(t, 204, "")
	})
}

// The plan of leaving says when the organisation's single sign-on is the only
// way the person signs in: after leaving, its link stays but no longer signs
// them in, so they set a password or a passkey first.
func TestTheLeavePlanSaysWhenTheOrganisationsSignInIsTheOnlyWayIn(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		// Made by Acme's single sign-on (its registration is open): no password, no passkey.
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "newbie", nil); loc != "/" || signedInAs(t, c) == "" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		if p := c.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, ""); p.body["onlyWayIn"] != true {
			t.Fatalf("the plan: %s", p.raw)
		}
		// The same when the link is one of the domain rule's, which signs in to Acme alone.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE linked_accounts SET scoped = 1`); err != nil {
			t.Fatal(err)
		}
		if only, err := a.auth.OnlyWayInIs(context.Background(), userOf(c, t), f.tenB); err != nil || !only {
			t.Errorf("a link for the organisation only: %v %v", only, err)
		}
		// A person with a password signs in after leaving as before.
		f.personal(t, "pat", "pat@elsewhere.example", true, false)
		pat := f.signInAs(t, "pat")
		tok := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "").body["token"].(string)
		pat.do("POST", "/api/account/invites/accept", map[string]any{"token": tok}).want(t, 201, "")
		if p := pat.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, ""); p.body["onlyWayIn"] != false {
			t.Fatalf("the plan of a person with a password: %s", p.raw)
		}
	})
}
