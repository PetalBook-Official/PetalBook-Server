package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

// A tenant's administrators choose its provider's addresses, but the server
// connects: a tenant's provider reaches public addresses only (a loopback
// server here), while the site's own may reach any.
func TestATenantsProviderReachesPublicAddressesOnly(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	s := &Service{}
	if _, err := s.httpClientFor("TENANTB001").Get(srv.URL); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("a tenant's provider reached a loopback address: %v", err)
	}
	resp, err := s.httpClientFor(store.ProviderSite).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

// A GitHub Enterprise Server's address is the administrator's choice, so the
// sign-in's calls to it (the code exchange, /user, the organisations and
// teams) reach public addresses only, follow no redirect and use no proxy,
// like the GitHub App's; --remote-unsafe lifts the first.
func TestAGitHubSignInReachesAnEnterpriseServerOnPublicAddressesOnly(t *testing.T) {
	t.Parallel()
	hit := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit++
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	ghes := &providerRT{cfg: provCfg{BaseURL: srv.URL}}
	s := &Service{}
	if _, err := s.githubHTTPClient(ghes).Get(srv.URL); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Fatalf("the sign-in reached a loopback Enterprise Server: %v", err)
	}
	if hit != 0 {
		t.Fatalf("%d requests arrived", hit)
	}
	// Allowed by --remote-unsafe, it still follows no redirect.
	u := &Service{cfg: Config{RemoteUnsafe: true}}
	resp, err := u.githubHTTPClient(ghes).Get(srv.URL + "/redirect")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hit != 1 {
		t.Fatalf("%d, %d requests: a redirect was followed", resp.StatusCode, hit)
	}
}
