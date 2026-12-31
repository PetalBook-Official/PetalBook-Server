package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

func providersOpts() accOpts { return accOpts{httpc: anyTLSClient()} }

func TestProviderCRUDAndRefusals(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		member := a.addUser("tang", pw, "member")
		member.do("GET", "/api/admin/providers", nil).want(t, 403, "forbidden")
		member.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 403, "forbidden")
		a.newClient("").do("GET", "/api/admin/security", nil).want(t, 401, "unauthenticated")

		r := admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"icon": "preset:microsoft", "order": 2})).want(t, 201, "")
		if strings.Contains(r.raw, idpSecret) {
			t.Fatal("the secret is in the answer")
		}
		o := r.body["oidc"].(map[string]any)
		if r.body["slug"] != "one" || r.body["enabled"] != true || r.body["icon"] != "preset:microsoft" || r.body["order"] != float64(2) || o["hasSecret"] != true ||
			o["redirectUrl"] != testPublic+"/api/auth/oidc/one/callback" || r.body["status"].(map[string]any)["ok"] != true ||
			r.body["people"] != float64(0) || r.body["saml"] != nil || r.body["github"] != nil {
			t.Fatalf("%s", r.raw)
		}
		if scopes := o["scopes"].([]any); len(scopes) != 2 || scopes[0] != "profile" {
			t.Fatalf("%v", scopes)
		}
		// The secret is sealed in the database, and not the plain text.
		var enc string
		if err := a.st.Q().QueryRow(context.Background(), `SELECT secret_enc FROM providers WHERE id = 'one'`).Scan(&enc); err != nil || enc == "" || strings.Contains(enc, idpSecret) {
			t.Fatalf("%q %v", enc, err)
		}
		if g := admin.do("GET", "/api/admin/providers/one", nil).want(t, 200, ""); g.body["name"] != "Provider one" || strings.Contains(g.raw, idpSecret) {
			t.Fatal(g.raw)
		}
		l := admin.do("GET", "/api/admin/providers", nil).want(t, 200, "")
		if n := len(l.body["providers"].([]any)); n != 1 {
			t.Fatal(l.raw)
		}
		admin.do("GET", "/api/admin/providers/nope", nil).want(t, 404, "not_found")

		// Refusals.
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 409, "exists")
		// The same issuer twice is allowed (no account is found by it); this is the same provider under another slug.
		admin.do("POST", "/api/admin/providers", f.providerBody("two", nil)).want(t, 201, "")
		admin.do("DELETE", "/api/admin/providers/two", nil).want(t, 204, "")
		for _, slug := range []string{"", "Bad", "-x", "has space", strings.Repeat("a", 33)} {
			admin.do("POST", "/api/admin/providers", f.providerBody(slug, nil)).want(t, 400, "invalid")
		}
		other := newIDPFor(t, "other")
		for _, extra := range []map[string]any{{"icon": "https://evil.example/x.png"}, {"icon": "preset:nothing"}, {"name": ""}, {"name": strings.Repeat("n", 61)}, {"kind": "ldap"}} {
			admin.do("POST", "/api/admin/providers", other.providerBody("other", extra)).want(t, 400, "invalid")
		}
		bad := other.providerBody("other", nil)
		bad["oidc"].(map[string]any)["issuer"] = "http://insecure.example.test"
		admin.do("POST", "/api/admin/providers", bad).want(t, 400, "oidc_issuer_invalid")
		bad["oidc"].(map[string]any)["issuer"] = other.srv.URL
		bad["github"] = map[string]any{"clientId": "x"}
		admin.do("POST", "/api/admin/providers", bad).want(t, 400, "invalid") // the settings of another kind
		// A change: only what is sent, the secret kept unless sent.
		p := admin.do("PATCH", "/api/admin/providers/one", map[string]any{"name": "Renamed", "mergeVerifiedEmail": true}).want(t, 200, "")
		if p.body["name"] != "Renamed" || p.body["mergeVerifiedEmail"] != true || p.body["oidc"].(map[string]any)["hasSecret"] != true {
			t.Fatal(p.raw)
		}
		p = admin.do("PATCH", "/api/admin/providers/one", map[string]any{"oidc": map[string]any{"clientSecret": ""}}).want(t, 200, "")
		if p.body["oidc"].(map[string]any)["hasSecret"] != false {
			t.Fatal(p.raw)
		}
		admin.do("PATCH", "/api/admin/providers/one", map[string]any{"slug": "other"}).want(t, 400, "invalid")
		admin.do("PATCH", "/api/admin/providers/one", map[string]any{"kind": "saml"}).want(t, 400, "invalid")
		admin.do("PATCH", "/api/admin/providers/nope", map[string]any{"name": "x"}).want(t, 404, "not_found")

		// A provider that cannot be reached is stored, disabled, and says why.
		down := newIDPFor(t, "down")
		down.srv.Close()
		d := admin.do("POST", "/api/admin/providers", down.providerBody("down", nil)).want(t, 201, "")
		if d.body["enabled"] != false || d.body["status"].(map[string]any)["ok"] != false {
			t.Fatal(d.raw)
		}
		gh := newFakeGitHub(t)
		admin.do("POST", "/api/admin/providers", gh.body("gh", map[string]any{"github": map[string]any{"baseUrl": gh.srv.URL, "clientId": "gh-client", "clientSecret": "gh-secret"}})).want(t, 201, "")
		// Refresh on a reachable provider records the fetch.
		rf := admin.do("POST", "/api/admin/providers/gh/check", nil).want(t, 200, "")
		if rf.body["status"].(map[string]any)["ok"] != true || rf.body["status"].(map[string]any)["checked"] == "" {
			t.Fatal(rf.raw)
		}
		admin.do("POST", "/api/admin/providers/nope/check", nil).want(t, 404, "not_found")

		// Deleting.
		admin.do("DELETE", "/api/admin/providers/down?force=2", nil).want(t, 400, "invalid")
		admin.do("DELETE", "/api/admin/providers/down", nil).want(t, 204, "")
		admin.do("DELETE", "/api/admin/providers/down", nil).want(t, 404, "not_found")
		rows := admin.audit(t, "")
		kinds := map[string]bool{}
		for _, row := range rows {
			kinds[row["kind"].(string)] = true
			if strings.Contains(fmt.Sprint(row["detail"]), idpSecret) || strings.Contains(fmt.Sprint(row["detail"]), "gh-secret") {
				t.Fatalf("a secret in the audit log: %v", row)
			}
		}
		for _, k := range []string{"provider_created", "provider_changed", "provider_deleted"} {
			if !kinds[k] {
				t.Errorf("no %s row", k)
			}
		}
	})
}

func TestProviderLimitAndSAMLNeedsHTTPS(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		for i := range 50 {
			admin.do("POST", "/api/admin/providers", map[string]any{"slug": fmt.Sprintf("g%d", i), "kind": "github", "name": "G",
				"github": map[string]any{"baseUrl": fmt.Sprintf("https://ghe%d.example.test", i), "clientId": "c", "clientSecret": "s"}}).want(t, 201, "")
		}
		admin.do("POST", "/api/admin/providers", map[string]any{"slug": "g50", "kind": "github", "name": "G",
			"github": map[string]any{"baseUrl": "https://ghe50.example.test", "clientId": "c", "clientSecret": "s"}}).want(t, 409, "provider_limit")
	})
	idp := newFakeSAML(t, false)
	o := providersOpts()
	o.public = "http://notes.example.test"
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", idp.body("campus", nil)).want(t, 400, "saml_needs_https")
	})
}

func TestTwoOpenIDConnectProvidersSignIn(t *testing.T) {
	t.Parallel()
	one, two := newIDPFor(t, "one"), newIDPFor(t, "two")
	one.addUser("alice", testidp.Claims{"sub": "sub-alice", "preferred_username": "alice", "email": "alice@example.test", "name": "Alice A"})
	two.addUser("alice", testidp.Claims{"sub": "other-sub", "preferred_username": "alice", "email": "alice@example.test", "name": "Alice A"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", one.providerBody("one", map[string]any{"order": 1})).want(t, 201, "")
		admin.do("POST", "/api/admin/providers", two.providerBody("two", map[string]any{"order": 0})).want(t, 201, "")

		pub := a.newClient("").do("GET", "/api/auth/providers", nil).want(t, 200, "")
		list := pub.body["providers"].([]any)
		if len(list) != 2 || list[0].(map[string]any)["slug"] != "two" || list[1].(map[string]any)["slug"] != "one" || pub.body["loginMode"] != "dual" ||
			pub.body["local"] != true || pub.body["sso"] != true || pub.body["passkey"] != true || strings.Contains(strings.ToLower(pub.raw), "ssoonly") {
			t.Fatal(pub.raw)
		}
		if strings.Contains(pub.raw, "issuer") || strings.Contains(pub.raw, one.srv.URL) {
			t.Fatal("the public list says more than it should: " + pub.raw)
		}

		// A navigation from the page starts the sign-in and redirects.
		c := a.newClient("")
		r := c.do("GET", "/api/auth/oidc/one/start?return=/s/x", nil)
		if r.code != 303 || !strings.HasPrefix(r.resp.Header.Get("Location"), one.srv.URL+"/authorize?") {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		if q := r.resp.Header.Get("Location"); !strings.Contains(q, url.QueryEscape(testPublic+"/api/auth/oidc/one/callback")) {
			t.Fatalf("redirect uri: %s", q)
		}
		// The page of someone coming back passes the address as login_hint; a hint that is not one line is dropped.
		r = c.do("GET", "/api/auth/oidc/one/start?login_hint="+url.QueryEscape("a+b@example.test"), nil)
		if loc, err := url.Parse(r.resp.Header.Get("Location")); err != nil || r.code != 303 || loc.Query().Get("login_hint") != "a+b@example.test" {
			t.Fatalf("%d %s", r.code, r.resp.Header.Get("Location"))
		}
		r = c.do("GET", "/api/auth/oidc/one/start?login_hint="+url.QueryEscape("a\nb"), nil)
		if loc, err := url.Parse(r.resp.Header.Get("Location")); err != nil || r.code != 303 || loc.Query().Has("login_hint") {
			t.Fatalf("%d %s", r.code, r.resp.Header.Get("Location"))
		}
		// Unknown and disabled providers go back to the sign-in page.
		for _, p := range []string{"/api/auth/oidc/nope/start", "/api/auth/saml/one/start"} {
			r := c.do("GET", p, nil)
			if r.code != 303 || r.resp.Header.Get("Location") != "/login?sso_error=provider_unavailable" {
				t.Fatalf("%s: %d %s", p, r.code, r.resp.Header.Get("Location"))
			}
		}
		c.do("GET", "/api/auth/ldap/one/start", nil).want(t, 404, "not_found")
		// Another site cannot start one.
		c.do("GET", "/api/auth/oidc/one/start", nil, "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")

		// Signing in through the first creates the account; the same person at the second provider is another identity.
		at := one.beginAt(t, c, "/api/auth/oidc/one/start", "/api/auth/oidc/one/callback", "alice", map[string]any{"return": "/s/here"})
		loc, _ := finish(t, c, at.cb)
		if loc != "/s/here" || signedInAs(t, c) != "alice" {
			t.Fatalf("%s %s", loc, signedInAs(t, c))
		}
		acct := c.do("GET", "/api/account/links", nil).want(t, 200, "")
		ids := acct.body["links"].([]any)
		if len(ids) != 1 || ids[0].(map[string]any)["slug"] != "one" || ids[0].(map[string]any)["kind"] != "oidc" || ids[0].(map[string]any)["provider"] != "Provider one" || ids[0].(map[string]any)["label"] != "alice@example.test" {
			t.Fatal(acct.raw)
		}
		// With sign-up by invitation only no provider makes an account, and an address alone never merges.
		admin.putSetting("registration.mode", "invite").want(t, 200, "")
		d := a.newClient("")
		if loc := two.signIn2(t, d, "two", "alice", map[string]any{}); loc != "/login?sso_error=invite_required" {
			t.Fatal(loc)
		}
		// Linking from the account page; a callback of the other provider does not fit this attempt.
		if loc := two.signIn2(t, c, "two", "alice", map[string]any{"intent": "link", "return": "/settings"}); loc != "/settings" {
			t.Fatal(loc)
		}
		acct = c.do("GET", "/api/account/links", nil).want(t, 200, "")
		if len(acct.body["links"].([]any)) != 2 {
			t.Fatal(acct.raw)
		}
		e := a.newClient("")
		if loc := two.signIn2(t, e, "two", "alice", map[string]any{}); loc != "/" || signedInAs(t, e) != "alice" {
			t.Fatal(loc)
		}
		pl := admin.do("GET", "/api/admin/providers", nil).want(t, 200, "")
		for _, p := range pl.body["providers"].([]any) {
			if p.(map[string]any)["people"] != float64(1) {
				t.Fatalf("people: %s", pl.raw)
			}
		}
		// A person who can sign in only through a provider keeps it from being deleted, unless forced.
		admin.putSetting("registration.mode", "open").want(t, 200, "")
		f := a.newClient("")
		two.addUser("zed", testidp.Claims{"sub": "sub-zed", "preferred_username": "zed"})
		one.addUser("zed", testidp.Claims{"sub": "sub-zed-1", "preferred_username": "zed"})
		if loc := one.signIn2(t, f, "one", "zed", map[string]any{}); loc != "/" {
			t.Fatal(loc)
		}
		r = admin.do("DELETE", "/api/admin/providers/one", nil).want(t, 409, "provider_in_use")
		if r.body["accounts"] != float64(1) {
			t.Fatal(r.raw)
		}
		admin.do("DELETE", "/api/admin/providers/one?force=1", nil).want(t, 204, "")
		// The linked accounts go with the provider: a provider added again with
		// the same issuer is another provider, and brings none of them back.
		if _, err := store.FindLink(context.Background(), a.st.Q(), "one", "sub-alice"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		// The sessions that started through it end with it.
		c.do("GET", "/api/account/links", nil).want(t, 401, "unauthenticated")
		f.do("GET", "/api/account/links", nil).want(t, 401, "unauthenticated")
		c = e
		admin.do("POST", "/api/admin/providers", one.providerBody("again", map[string]any{"order": 3})).want(t, 201, "")
		pl = admin.do("GET", "/api/admin/providers/again", nil).want(t, 200, "")
		if pl.body["people"] != float64(0) {
			t.Fatal(pl.raw)
		}
		// The last linked account of a person with no other way in cannot be removed.
		acct = c.do("GET", "/api/account/links", nil).want(t, 200, "")
		ids = acct.body["links"].([]any)
		if len(ids) != 1 || ids[0].(map[string]any)["slug"] != "two" {
			t.Fatal(acct.raw)
		}
		c.do("DELETE", "/api/account/links/"+ids[0].(map[string]any)["id"].(string), nil).want(t, 409, "last_method")
	})
}

// signIn2 runs a whole sign-in at the provider with the slug and returns where it ended.
func (f *fakeIDP) signIn2(t *testing.T, c *client, slug, who string, body map[string]any) string {
	t.Helper()
	at := f.beginAt(t, c, "/api/auth/oidc/"+slug+"/start", "/api/auth/oidc/"+slug+"/callback", who, body)
	loc, _ := finish(t, c, at.cb)
	return loc
}

// A sign-in never attaches itself to an account by its address (3.6). An
// address it vouches for (a configured provider: its "trust" switch and the
// email_verified claim) that another account holds verified sends the person
// to link the provider from that account (email_in_use); one held unverified
// moves to the new account. An address it does not vouch for is never taken:
// the new account is made without it.
func TestASignInNeverAttachesToAnAccountByItsAddress(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "m")
	set := func(key, sub, email string, verified bool) {
		f.addUser(key, testidp.Claims{"sub": sub, "preferred_username": key, "email": email, "email_verified": verified, "name": key})
	}
	set("pat", "s-pat", "pat@example.test", true)
	set("victim", "s-victim", "victim@example.test", true)
	set("claimfalse", "s-cf", "cf@example.test", false)
	set("off", "s-off", "off@example.test", true)
	set("fresh", "s-fresh", "fresh@example.test", true)
	set("owner", "s-owner", "owner@example.test", true)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("m", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		ctx := context.Background()
		mk := func(username, email string, verified bool) string {
			u, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: username, Role: "member", Password: pw, Email: email, EmailVerified: verified})
			if err != nil {
				t.Fatal(err)
			}
			return u.ID
		}
		mk("pat-local", "Pat@Example.test", true)
		puppet := mk("puppet", "victim@example.test", false) // someone set the victim's address, unverified
		mk("cf-local", "cf@example.test", true)
		mk("off-local", "off@example.test", true)
		// A tenant administrator's mark alone: it never keeps the address
		// from the person a trusted sign-in vouches for.
		marked, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: "marked", Role: "member", Password: pw, Email: "owner@example.test", EmailVerified: true, VerifiedBy: store.VerifiedByTenantAdmin})
		if err != nil {
			t.Fatal(err)
		}
		try := func(key string) (string, *client) {
			c := a.newClient("")
			return f.signIn2(t, c, "m", key, map[string]any{}), c
		}
		// Held verified: never attached, the person links it from that account.
		loc, c := try("pat")
		if loc != "/login?sso_error=email_in_use" || signedInAs(t, c) != "" {
			t.Fatalf("%s %s", loc, signedInAs(t, c))
		}
		if rows := admin.audit(t, "identity_linked"); len(rows) != 0 {
			t.Fatalf("%v", rows)
		}
		// Held unverified: never attached to the holder; the address the
		// sign-in vouches for moves to the new account, and that is told.
		loc, c = try("victim")
		if who := signedInAs(t, c); loc != "/" || who == "puppet" || who == "" {
			t.Fatalf("%s %q", loc, who)
		}
		if u := c.do("GET", "/api/session", nil).user(); u["email"] != "victim@example.test" || u["emailVerified"] != true {
			t.Fatal(u)
		}
		if by, _ := store.EmailVerifiedBy(ctx, a.st.Q(), mustUserID(t, a, signedInAs(t, c))); by != "provider:m" {
			t.Fatalf("verified by %q", by)
		}
		if p, _ := store.GetUser(ctx, a.st.Q(), store.AllTenants(), puppet); p.Email != "" {
			t.Fatalf("the puppet kept %q", p.Email)
		}
		if rows := admin.audit(t, "email_released"); len(rows) != 1 || rows[0]["detail"].(map[string]any)["email"] != "victim@example.test" {
			t.Fatalf("%v", rows)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND kind = 'email_released'`, puppet); n != 1 {
			t.Fatalf("%d notices", n)
		}
		loc, c = try("owner")
		if who := signedInAs(t, c); loc != "/" || who == "marked" || who == "" {
			t.Fatalf("%s %q", loc, who)
		}
		if u := c.do("GET", "/api/session", nil).user(); u["email"] != "owner@example.test" || u["emailVerified"] != true {
			t.Fatal(u)
		}
		if p, _ := store.GetUser(ctx, a.st.Q(), store.AllTenants(), marked.ID); p.Email != "" {
			t.Fatalf("the marked account kept %q", p.Email)
		}
		// Not vouched for (the claim is false): a new account without it.
		loc, c = try("claimfalse")
		if who := signedInAs(t, c); loc != "/" || who == "cf-local" {
			t.Fatalf("%s %q", loc, who)
		} else if u := c.do("GET", "/api/session", nil).user(); u["email"] != "" {
			t.Fatal(u)
		}
		// The provider's trust is off: the same, whatever the claim says.
		admin.do("PATCH", "/api/admin/providers/m", map[string]any{"mergeVerifiedEmail": false}).want(t, 200, "")
		loc, c = try("off")
		if who := signedInAs(t, c); loc != "/" || who == "off-local" {
			t.Fatalf("%s %q", loc, who)
		} else if u := c.do("GET", "/api/session", nil).user(); u["email"] != "" {
			t.Fatal(u)
		}
		if _, c := try("fresh"); c.do("GET", "/api/session", nil).user()["emailVerified"] != false {
			t.Fatal("an untrusted provider made a verified address")
		}
		// A person changing their own address clears the mark; an administrator confirming it sets it.
		off := a.newClient("")
		off.do("POST", "/api/login", good("off-local")).want(t, 200, "")
		off.unproved("off2@example.test")
		u := off.do("GET", "/api/session", nil).user()
		if u["emailVerified"] != false || u["email"] != "off2@example.test" {
			t.Fatal(u)
		}
		id := mustUserID(t, a, "off-local")
		w := admin.do("PATCH", "/api/users/"+id, map[string]any{"email": "off3@example.test"}).want(t, 200, "").user()
		if w["emailVerified"] != false {
			t.Fatal(w)
		}
		w = admin.do("PATCH", "/api/users/"+id, map[string]any{"emailVerified": true}).want(t, 200, "").user()
		if w["emailVerified"] != true || w["email"] != "off3@example.test" {
			t.Fatal(w)
		}
	})
}

func ptr[T any](v T) *T { return &v }

// countingClient counts the requests that go to a path.
type countingTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	n    map[string]int
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.n[r.URL.Path]++
	c.mu.Unlock()
	return c.base.RoundTrip(r)
}

func (c *countingTransport) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[path]
}

func TestADiscoveryDocumentIsKeptAndASignInDoesNotFetchIt(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	f.addUser("alice", testidp.Claims{"sub": "sub-alice", "preferred_username": "alice"})
	o := providersOpts()
	counter := &countingTransport{base: anyTLSClient().Transport, n: map[string]int{}}
	o.httpc = &http.Client{Transport: counter, Timeout: 20 * time.Second}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		const doc = "/.well-known/openid-configuration"
		before := counter.count(doc)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		if counter.count(doc) != before+1 {
			t.Fatalf("%d fetches to make a provider", counter.count(doc)-before)
		}
		c := a.newClient("")
		if loc := f.signIn2(t, c, "one", "alice", map[string]any{}); loc != "/" {
			t.Fatal(loc)
		}
		if counter.count(doc) != before+1 {
			t.Fatalf("a sign-in fetched the discovery document: %d", counter.count(doc)-before)
		}
		// A restart reads it from the state database, with the identity provider unreachable for discovery.
		svc2, err := auth.New(context.Background(), auth.Config{Store: a.st, Spaces: a.mgr, PublicURL: testPublic, HTTPClient: o.httpc, Password: fastPasswords, Now: a.clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc2.SSOBegin(context.Background(), "oidc", "one", auth.BeginParams{}, "203.0.113.1"); err != nil {
			t.Fatal(err)
		}
		if counter.count(doc) != before+1 {
			t.Fatalf("the restarted server fetched the discovery document: %d", counter.count(doc)-before)
		}
		// Refresh fetches it, with the stored secret.
		r := admin.do("POST", "/api/admin/providers/one/check", nil).want(t, 200, "")
		if r.body["status"].(map[string]any)["ok"] != true || counter.count(doc) != before+2 {
			t.Fatalf("%s %d", r.raw, counter.count(doc)-before)
		}
	})
}

func TestASecretThatCannotBeOpenedMakesTheProviderUnavailableAndIsSaid(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		ctx := context.Background()
		// The key of this server changed, or the row was copied from another one.
		if _, err := a.st.Q().Exec(ctx, `UPDATE providers SET secret_enc = 'bm90IHNlYWxlZCBieSB0aGlzIHNlcnZlcg==' WHERE id = 'one'`); err != nil {
			t.Fatal(err)
		}
		svc2, err := auth.New(ctx, auth.Config{Store: a.st, Spaces: a.mgr, PublicURL: testPublic, HTTPClient: anyTLSClient(), Password: fastPasswords, Now: a.clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		v, err := svc2.SecurityView(ctx)
		if err != nil || len(v.Notices) != 1 || v.Notices[0].Code != "secret_unreadable" || v.Notices[0].Slug != "one" {
			t.Fatalf("%+v %v", v, err)
		}
		if _, err := svc2.SSOBegin(ctx, "oidc", "one", auth.BeginParams{}, "203.0.113.2"); err == nil {
			t.Fatal("a provider whose secret cannot be opened started a sign-in")
		}
	})
}
