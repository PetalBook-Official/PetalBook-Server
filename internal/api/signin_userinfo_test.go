package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/auth/testidp"
)

// withUserinfo serves a userinfo endpoint that answers the user's full claims.
func withUserinfo(f *fakeIDP) {
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) {
		out := map[string]any{}
		for k, v := range u {
			out[k] = v
		}
		return http.StatusOK, out
	}
}

// bare makes the ID token carry the subject and nothing else.
func bare(f *fakeIDP, keep ...string) {
	f.idp.Mutate = func(c map[string]any) {
		for k := range c {
			switch k {
			case "iss", "sub", "aud", "iat", "exp", "nonce":
				continue
			}
			if !slices.Contains(keep, k) {
				delete(c, k)
			}
		}
	}
}

func TestOIDCUserinfoFillsWhatTheTokenLacks(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	withUserinfo(f)
	bare(f)
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true,
		"name": "Ann Example", "groups": []string{"eng", "other"}})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		eng := admin.mkGroup(t, "Engineering", "synced")
		admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"mergeVerifiedEmail": true, "groups": map[string]any{"enabled": true, "map": gmap("eng", eng)}})).want(t, 201, "")
		before := f.idp.UserinfoCalls()
		ann := a.newClient("")
		if loc := f.signIn2(t, ann, "one", "ann", nil); loc != "/" {
			t.Fatal(loc)
		}
		if n := f.idp.UserinfoCalls() - before; n != 1 {
			t.Fatalf("%d userinfo requests, want 1", n)
		}
		u := ann.do("GET", "/api/session", nil).user()
		if u["email"] != "ann@example.test" || u["name"] != "Ann Example" {
			t.Fatal(u)
		}
		if got := groupNames(t, ann); got != "Engineering" {
			t.Fatalf("groups %q", got)
		}
	})
}

func TestOIDCUserinfoIsNotAskedWhenTheTokenHasEverything(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	withUserinfo(f)
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true, "name": "Ann"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		before := f.idp.UserinfoCalls()
		if loc := f.signIn2(t, a.newClient(""), "one", "ann", nil); loc != "/" {
			t.Fatal(loc)
		}
		if n := f.idp.UserinfoCalls() - before; n != 0 {
			t.Fatalf("%d userinfo requests, want none", n)
		}
	})
}

func TestOIDCUserinfoSubjectMustMatch(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) {
		return 200, map[string]any{"sub": "someone-else", "email": "victim@example.test", "email_verified": true, "name": "Victim"}
	}
	bare(f)
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		c := a.newClient("")
		if loc := f.signIn2(t, c, "one", "ann", nil); loc != "/login?sso_error=idp_error" {
			t.Fatal(loc)
		}
		if signedInAs(t, c) != "" {
			t.Fatal("signed in on a userinfo of another subject")
		}
		// A userinfo with no sub is no better.
		f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) {
			return 200, map[string]any{"email": "ann@example.test", "email_verified": true}
		}
		if loc := f.signIn2(t, a.newClient(""), "one", "ann", nil); loc != "/login?sso_error=idp_error" {
			t.Fatal(loc)
		}
	})
}

func TestOIDCUserinfoBadAnswersAreNotUsed(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	bare(f, "email", "email_verified", "name")
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true, "name": "Ann", "groups": []string{"eng"}})
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) { return 500, nil }
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		eng := admin.mkGroup(t, "Engineering", "synced")
		admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"groups": map[string]any{"enabled": true, "map": gmap("eng", eng)}})).want(t, 201, "")
		// The provider's userinfo fails: the sign-in goes on with what the token has, and the
		// missing groups claim is read as missing (keep), not as an empty list.
		c := a.newClient("")
		if loc := f.signIn2(t, c, "one", "ann", nil); loc != "/" {
			t.Fatal(loc)
		}
		if got := groupNames(t, c); got != "" {
			t.Fatalf("groups %q", got)
		}
	})
}

func TestOIDCUserinfoDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	hit := make(chan struct{}, 4)
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit <- struct{}{}
		w.Write([]byte(`{"sub":"sub-ann","email":"ann@example.test","email_verified":true}`))
	}))
	t.Cleanup(target.Close)
	mux := http.NewServeMux()
	mux.Handle("/", f.idp.Handler())
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/userinfo" {
			http.Redirect(w, r, target.URL, http.StatusFound)
			return
		}
		mux.ServeHTTP(w, r)
	})
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) { return 200, map[string]any{} }
	bare(f)
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		c := a.newClient("")
		f.signIn2(t, c, "one", "ann", nil)
		if len(hit) != 0 {
			t.Fatal("the redirect of the userinfo address was followed")
		}
		if u := c.do("GET", "/api/session", nil).user(); u != nil && u["email"] == "ann@example.test" {
			t.Fatal("what a redirect target said was used")
		}
	})
}

func TestOIDCUserinfoAnswerIsBounded(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	bare(f)
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) {
		return 200, map[string]any{"sub": "sub-ann", "email": "ann@example.test", "email_verified": true, "padding": strings.Repeat("x", 2<<20)}
	}
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("one", nil)).want(t, 201, "")
		c := a.newClient("")
		f.signIn2(t, c, "one", "ann", nil)
		if u := c.do("GET", "/api/session", nil).user(); u != nil && u["email"] == "ann@example.test" {
			t.Fatal("an answer over the limit was used")
		}
	})
}

// --- Entra ID groups overage -------------------------------------------------------------

type fakeGraph struct {
	srv *httptest.Server
	idp *testidp.IdP
	mu  sync.Mutex
	// pages are the answers, one per request in a chain; status, when not 0, is the answer instead.
	pages  [][]string
	status int
	// evilNext makes the first page name a next link on another host.
	evilNext string
	calls    []string
	bodies   []string
}

func newFakeGraph(t *testing.T, idp *testidp.IdP) *fakeGraph {
	t.Helper()
	g := &fakeGraph{idp: idp}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		access, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if _, ok := idp.UserOf(access); !ok {
			w.WriteHeader(401)
			return
		}
		var body strings.Builder
		buf := make([]byte, 512)
		for {
			n, err := r.Body.Read(buf)
			body.Write(buf[:n])
			if err != nil {
				break
			}
		}
		g.calls = append(g.calls, r.Method+" "+r.URL.RequestURI())
		g.bodies = append(g.bodies, body.String())
		if g.status != 0 {
			w.WriteHeader(g.status)
			return
		}
		if r.URL.Path != "/v1.0/me/getMemberObjects" || r.Method != "POST" {
			w.WriteHeader(404)
			return
		}
		page := 0
		fmt.Sscan(r.URL.Query().Get("page"), &page)
		out := map[string]any{"value": g.pages[page]}
		switch {
		case g.evilNext != "" && page == 0:
			out["@odata.nextLink"] = g.evilNext
		case page+1 < len(g.pages):
			out["@odata.nextLink"] = g.srv.URL + "/v1.0/me/getMemberObjects?page=" + fmt.Sprint(page+1)
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGraph) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

func guids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
	}
	return out
}

// entraOpts makes the identity provider's host an Entra ID host whose Graph is g.
func entraOpts(f *fakeIDP, g *fakeGraph) accOpts {
	u, _ := url.Parse(f.srv.URL)
	o := providersOpts()
	o.mod = func(c *auth.Config) {
		c.GraphBase = func(host string) string {
			if host == u.Host {
				return g.srv.URL
			}
			return ""
		}
	}
	return o
}

// overage makes the token say, as Entra ID does, that the groups are too many to send.
func overage(f *fakeIDP, evil string, how string) {
	f.idp.Mutate = func(c map[string]any) {
		delete(c, "groups")
		switch how {
		case "hasgroups":
			c["hasgroups"] = true
		default:
			c["_claim_names"] = map[string]string{"groups": "src1"}
			c["_claim_sources"] = map[string]any{"src1": map[string]string{"endpoint": evil}}
		}
	}
}

func TestEntraGroupsOverageIsReadFromGraph(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"claim_names", "hasgroups"} {
		t.Run(how, func(t *testing.T) {
			f := newIDPFor(t, "one")
			g := newFakeGraph(t, f.idp)
			evilHit := make(chan struct{}, 4)
			evil := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { evilHit <- struct{}{} }))
			t.Cleanup(evil.Close)
			overage(f, evil.URL+"/steal", how)
			f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true, "name": "Ann"})
			g.pages = [][]string{append(guids(600), "aaaa-eng"), guids(900)[600:]}
			eachAccounts(t, entraOpts(f, g), func(t *testing.T, a *acc) {
				a.setSetting(t, "registration.mode", "open")
				admin := a.setup("kazuha", pw)
				eng := admin.mkGroup(t, "Engineering", "synced")
				admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"groups": map[string]any{"enabled": true, "overage": "graph", "map": gmap("aaaa-eng", eng)}})).want(t, 201, "")
				g.mu.Lock()
				g.calls, g.bodies = nil, nil
				g.mu.Unlock()
				c := a.newClient("")
				if loc := f.signIn2(t, c, "one", "ann", nil); loc != "/" {
					t.Fatal(loc)
				}
				if got := groupNames(t, c); got != "Engineering" {
					t.Fatalf("groups %q", got)
				}
				if g.callCount() != 2 || !strings.Contains(g.bodies[0], `"securityEnabledOnly":true`) {
					t.Fatalf("%v %v", g.calls, g.bodies)
				}
				if len(evilHit) != 0 {
					t.Fatal("an address from the token was called")
				}
			})
		})
	}
}

func TestEntraGroupsOverageLimitsAndFailures(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	g := newFakeGraph(t, f.idp)
	overage(f, "https://example.invalid/x", "claim_names")
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true, "name": "Ann"})
	eachAccounts(t, entraOpts(f, g), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		eng := admin.mkGroup(t, "Engineering", "synced")
		admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"groups": map[string]any{"enabled": true, "overage": "graph", "missing": "clear", "map": gmap(guids(1)[0], eng)}})).want(t, 201, "")
		try := func() (string, *client) {
			c := a.newClient("")
			return f.signIn2(t, c, "one", "ann", nil), c
		}
		// Exactly the limit is read.
		g.pages = [][]string{guids(1000)}
		if loc, c := try(); loc != "/" || groupNames(t, c) != "Engineering" {
			t.Fatal(loc)
		}
		// One more is too many: the sign-in is refused, not mapped from a part.
		g.pages = [][]string{guids(1001)}
		if loc, c := try(); loc != "/login?sso_error=groups_too_many" || signedInAs(t, c) != "" {
			t.Fatal(loc)
		}
		g.pages = [][]string{guids(600), guids(1200)[600:]}
		if loc, _ := try(); loc != "/login?sso_error=groups_too_many" {
			t.Fatal(loc)
		}
		// A next link on another host is never followed.
		evilHit := make(chan struct{}, 2)
		evil := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { evilHit <- struct{}{} }))
		defer evil.Close()
		g.pages, g.evilNext = [][]string{guids(3)}, evil.URL+"/v1.0/me/getMemberObjects"
		if loc, _ := try(); loc != "/login?sso_error=groups_unavailable" || len(evilHit) != 0 {
			t.Fatal(loc)
		}
		g.evilNext = ""
		// Graph refusing the token (the application has no consent) fails the sign-in: the groups were asked for.
		g.status = 403
		if loc, _ := try(); loc != "/login?sso_error=groups_unavailable" {
			t.Fatal(loc)
		}
		g.status = 0
	})
}

func TestEntraGroupsOverageNeedsTheSetting(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "one")
	g := newFakeGraph(t, f.idp)
	overage(f, "https://example.invalid/x", "claim_names")
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "email_verified": true, "name": "Ann"})
	g.pages = [][]string{{"aaaa-eng"}}
	eachAccounts(t, entraOpts(f, g), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		eng := admin.mkGroup(t, "Engineering", "synced")
		admin.do("POST", "/api/admin/providers", f.providerBody("one", map[string]any{"groups": map[string]any{"enabled": true, "map": gmap("aaaa-eng", eng)}})).want(t, 201, "")
		// Without it the overage is a missing claim, as before, and Graph is not asked.
		c := a.newClient("")
		if loc := f.signIn2(t, c, "one", "ann", nil); loc != "/" || g.callCount() != 0 || groupNames(t, c) != "" {
			t.Fatal(loc, g.callCount())
		}
		// Only Entra ID providers may turn it on; the setting is validated.
		admin.do("PATCH", "/api/admin/providers/one", map[string]any{"groups": map[string]any{"overage": "ldap"}}).want(t, 400, "invalid")
		r := admin.do("PATCH", "/api/admin/providers/one", map[string]any{"groups": map[string]any{"overage": "graph"}}).want(t, 200, "")
		if r.body["groups"].(map[string]any)["overage"] != "graph" {
			t.Fatal(r.raw)
		}
		admin.do("PATCH", "/api/admin/providers/one", map[string]any{"groups": map[string]any{"overage": ""}}).want(t, 200, "")
	})
	// A provider that is not Entra ID (an issuer the server does not know as Microsoft's) refuses it.
	h := newIDPFor(t, "two")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", h.providerBody("two", map[string]any{"groups": map[string]any{"enabled": true, "overage": "graph"}})).want(t, 400, "invalid")
		gh := newFakeGitHub(t)
		admin.do("POST", "/api/admin/providers", gh.body("gh", map[string]any{"groups": map[string]any{"enabled": true, "overage": "graph"}})).want(t, 400, "invalid")
	})
}

// The userinfo's email_verified speaks for the userinfo's own email: when the
// token's address differs, the token's stays unverified and cannot merge into
// an account; when it is the same address (in any case), the answer counts.
func TestOIDCUserinfoVerifiedFlagBelongsToItsOwnEmail(t *testing.T) {
	t.Parallel()
	f := newIDPFor(t, "m")
	bare(f, "email")
	f.addUser("mal", testidp.Claims{"sub": "sub-mal", "preferred_username": "mal", "email": "victim@example.test"})
	f.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test"})
	f.addUser("bob", testidp.Claims{"sub": "sub-bob", "preferred_username": "bob"})
	f.idp.Userinfo = func(u testidp.Claims) (int, map[string]any) {
		if u["sub"] == "sub-bob" {
			return 200, map[string]any{"sub": "sub-bob", "email": "bob@example.test", "email_verified": true}
		}
		if u["sub"] == "sub-ann" {
			return 200, map[string]any{"sub": "sub-ann", "email": "ANN@example.test", "email_verified": true}
		}
		return 200, map[string]any{"sub": u["sub"], "email": "mine@evil.test", "email_verified": true}
	}
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		admin.do("POST", "/api/admin/providers", f.providerBody("m", map[string]any{"mergeVerifiedEmail": true})).want(t, 201, "")
		ctx := context.Background()
		for _, p := range [][2]string{{"victim", "victim@example.test"}, {"ann-local", "ann@example.test"}, {"bob-local", "bob@example.test"}} {
			if _, err := a.auth.CreateUser(ctx, auth.CreateParams{Username: p[0], Role: "member", Password: pw, Email: p[1], EmailVerified: true}); err != nil {
				t.Fatal(err)
			}
		}
		// An address a sign-in vouches for that another account holds verified sends the
		// person to that account (email_in_use); one it does not vouch for is just an
		// address nobody has proved.
		c := a.newClient("")
		if loc := f.signIn2(t, c, "m", "mal", map[string]any{}); loc == "/login?sso_error=email_in_use" || signedInAs(t, c) != "" {
			t.Fatalf("the userinfo's verified flag of another address vouched for the token's: %s (signed in as %q)", loc, signedInAs(t, c))
		}
		c = a.newClient("")
		if loc := f.signIn2(t, c, "m", "ann", map[string]any{}); loc != "/login?sso_error=email_in_use" {
			t.Fatalf("the same address (another case) verified by userinfo did not count: %s", loc)
		}
		// A token with no address at all takes the userinfo's address and its flag together.
		c = a.newClient("")
		if loc := f.signIn2(t, c, "m", "bob", map[string]any{}); loc != "/login?sso_error=email_in_use" {
			t.Fatalf("an address and its verified flag both from userinfo did not count: %s", loc)
		}
	})
}
