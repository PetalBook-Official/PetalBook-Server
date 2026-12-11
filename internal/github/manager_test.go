package github_test

import (
	"encoding/json"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func newManager(t *testing.T, h *harness, unsafe bool) (*github.Manager, *connections.Registry) {
	t.Helper()
	reg := connections.NewRegistry(h.svc)
	m, err := github.NewManager(ctx, github.ManagerOptions{Store: h.st, Secrets: h.box, Registry: reg, First: h.svc, PublicURL: publicURL,
		Now: h.clk.Now, Unsafe: unsafe})
	if err != nil {
		t.Fatal(err)
	}
	return m, reg
}

func body(t *testing.T, f *githubapptest.Fake, id string) []byte {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"id": id, "name": "Corp", "baseUrl": f.URL, "appId": "424242", "privateKey": f.KeyPEM(),
		"clientId": f.ClientID, "clientSecret": f.ClientSecret, "webhookSecret": f.WebhookSecret})
	return b
}

// Each provider keeps its own secrets, a provider that was made is there after a restart, and removing it takes
// its row, its secrets and its place in the registry.
func TestProvidersKeepTheirOwnSecretsAndComeBackAfterARestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		h.configure()
		m, reg := newManager(t, h, true)
		second := githubapptest.New(t, h.clk)
		second.ClientSecret = "the-second-apps-client-secret"
		if _, _, err := m.CreateProvider(ctx, "A1", body(t, second, "corp")); err != nil {
			t.Fatal(err)
		}
		if _, ok := reg.Get("corp"); !ok {
			t.Fatal("not in the registry")
		}
		for _, name := range []string{"github.appKey", "github.clientSecret", "github.webhookSecret", "github.appKey:corp", "github.clientSecret:corp", "github.webhookSecret:corp"} {
			if n := countRows(t, st, `SELECT COUNT(*) FROM secrets WHERE name = '`+name+`'`); n != 1 {
				t.Fatalf("%s: %d rows", name, n)
			}
		}
		// A new manager over the same database has it again, working.
		m2, reg2 := newManager(t, h, true)
		p, ok := reg2.Get("corp")
		if !ok || m2.Providers() != 1 {
			t.Fatalf("after a restart: %v %d", ok, m2.Providers())
		}
		if v, err := p.(connections.Administered).AdminView(ctx); err != nil || v == nil {
			t.Fatalf("%v %v", v, err)
		}
		if err := p.(connections.Administered).AdminDelete(ctx); err != nil {
			t.Fatal(err)
		}
		if _, ok := reg2.Get("corp"); ok {
			t.Fatal("still in the registry")
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM secrets WHERE name LIKE '%:corp'`); n != 0 {
			t.Fatalf("%d secrets left", n)
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM providers WHERE id = 'corp'`); n != 0 {
			t.Fatal("the row is left")
		}
		// The first provider's secrets are untouched.
		if n := countRows(t, st, `SELECT COUNT(*) FROM secrets WHERE name = 'github.appKey'`); n != 1 {
			t.Fatal("the first provider lost its key")
		}
	})
}

func TestAProviderAtAPrivateAddressIsRefusedWithoutRemoteUnsafe(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		m, _ := newManager(t, h, false)
		for _, base := range []string{"https://127.0.0.1", "https://10.0.0.1:8443", "https://[::1]", "https://localhost", "https://169.254.169.254", "http://github.example.com"} {
			b, _ := json.Marshal(map[string]any{"id": "x", "baseUrl": base})
			_, _, err := m.CreateProvider(ctx, "A1", b)
			if code(err) != "invalid" || status(err) != 400 {
				t.Fatalf("%s: %v", base, err)
			}
		}
		if n := countRows(t, st, `SELECT COUNT(*) FROM providers WHERE id = 'x'`); n != 0 {
			t.Fatal("a refused provider left a row")
		}
	})
}
