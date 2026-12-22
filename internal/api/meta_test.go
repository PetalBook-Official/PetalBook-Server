package api_test

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
)

// GET /api/meta tells the build version to a site administrator only: a visitor
// and every other account get no `version` field at all (it is not sent empty),
// and still get the limits and their spaces.
func TestMetaVersionIsForSiteAdmins(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		member := a.addUser("tang", pw, "member")
		viewer := a.addUser("wen", pw, "viewer")
		visitor := a.newClient("")

		r := admin.do("GET", "/api/meta", nil).want(t, 200, "")
		if r.body["version"] != "test-1" {
			t.Fatalf("a site administrator is told the version: %s", r.raw)
		}
		// Whatever else the answer carries is the same for all: only `version` differs.
		keys := func(m map[string]any) []string {
			var ks []string
			for k := range m {
				if k != "version" {
					ks = append(ks, k)
				}
			}
			sort.Strings(ks)
			return ks
		}
		want := keys(r.body)
		for name, c := range map[string]*client{"visitor": visitor, "member": member, "viewer": viewer} {
			r := c.do("GET", "/api/meta", nil).want(t, 200, "")
			if _, has := r.body["version"]; has || strings.Contains(r.raw, "test-1") || strings.Contains(r.raw, "version") {
				t.Errorf("%s is told the version: %s", name, r.raw)
			}
			if got := keys(r.body); !slices.Equal(got, want) {
				t.Errorf("%s: keys %v, an administrator has %v", name, got, want)
			}
		}
	})
}

// GET /api/meta says where people reach the server, the same to every caller,
// with no slash at the end: --public-url, or the organisation's address for a
// request on its host, whatever the host of the person's memberships. A server
// without --public-url says nothing.
func TestMetaSaysTheServersPublicAddress(t *testing.T) {
	t.Parallel()
	publicURL := func(t *testing.T, c *client) any {
		t.Helper()
		return c.do("GET", "/api/meta", nil).want(t, 200, "").body["publicUrl"]
	}
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for name, c := range map[string]*client{"a site administrator": f.root, "a member of organisations": f.dual, "a visitor": a.newClient("")} {
			if got := publicURL(t, c); got != a.public {
				t.Errorf("%s on the app's host: %v, want %s", name, got, a.public)
			}
		}
		if got, want := publicURL(t, a.signedInOn(t, acmeHost, "dual")), "https://"+acmeHost; got != want {
			t.Errorf("signed in on an organisation's host: %v, want %s", got, want)
		}
		if got, want := publicURL(t, a.on(globexHost)), "https://"+globexHost; got != want {
			t.Errorf("a visitor of an organisation's host: %v, want %s", got, want)
		}
		// A host the server does not serve, or a header that names one, is never repeated: links are made from the answer.
		for _, host := range []string{"evil.example", "evil." + acmeHost, "x@" + acmeHost, acmeHost + ":9999"} {
			if got := publicURL(t, a.on(host)); got != a.public {
				t.Errorf("Host %q: %v, want %s", host, got, a.public)
			}
		}
		r := a.newClient("").do("GET", "/api/meta", nil, "X-Forwarded-Host", "evil.example", "X-Forwarded-Proto", "http", "Forwarded", "host=evil.example;proto=http").want(t, 200, "")
		if got := r.body["publicUrl"]; got != a.public {
			t.Errorf("forwarded headers: %v, want %s", got, a.public)
		}
	})
	slash := accOpts{api: func(o *api.Options) { o.PublicURL += "/" }}
	eachAccounts(t, slash, func(t *testing.T, a *acc) {
		if got := publicURL(t, a.newClient("")); got != a.public {
			t.Errorf("a trailing slash: %v", got)
		}
	})
	none := accOpts{api: func(o *api.Options) { o.PublicURL = "" }}
	eachAccounts(t, none, func(t *testing.T, a *acc) {
		r := a.on("evil.example").do("GET", "/api/meta", nil).want(t, 200, "")
		if _, has := r.body["publicUrl"]; has {
			t.Errorf("no --public-url: %s", r.raw)
		}
	})
}
