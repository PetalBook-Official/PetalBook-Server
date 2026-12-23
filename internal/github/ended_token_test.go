package github_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// GitHub ends no grant for an access token that has ended (eight hours after it
// was made): it is renewed first.

func TestDisconnectingEndsTheGrantWhenTheTokenHasEnded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.alive("tang") {
			t.Fatalf("%d revocations", w.revokes())
		}
		w.mustNotLeak()
	})
}

func TestDisconnectingWhileGitHubFailsStillRemovesTheTokens(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.clk.Advance(9 * time.Hour)
		w.f.Set(func() { w.f.FailRefresh = true })
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if w.mine() == nil || w.revokes() != 0 {
			t.Fatalf("%v, %d revocations", w.mine(), w.revokes())
		}
		w.mustNotLeak()
	})
}

// afterTokens runs f once, after GitHub gave a new pair and before the server has it.
type afterTokens struct{ f func() }

func (a *afterTokens) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if f := a.f; f != nil && strings.HasSuffix(r.URL.Path, "access_token") {
		a.f = nil
		f()
	}
	return res, err
}

func TestAConnectionMadeDuringADisconnectKeepsItsGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.user("U2", "again")
		c, err := githubapp.New(githubapp.Config{API: w.f.URL, Web: w.f.URL, Now: w.clk.Now, HTTP: &http.Client{Transport: &afterTokens{f: func() { w.connect("U2", "tang") }}}})
		if err != nil {
			t.Fatal(err)
		}
		reg := connections.NewRegistry()
		tok := connections.NewTokens(connections.TokenOptions{Store: st, Secrets: w.box, Registry: reg, Now: w.clk.Now})
		svc, err := github.New(github.Options{Store: st, Secrets: w.box, Client: c, PublicURL: publicURL, Now: w.clk.Now, Tokens: tok, SettingsTTL: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		reg.Add(svc)
		w.clk.Advance(9 * time.Hour)
		if err := svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if _, err := w.svc.UserToken(ctx, "U2"); err != nil || w.revokes() != 0 || !w.alive("tang") {
			t.Fatalf("%v, %d revocations", err, w.revokes())
		}
	})
}

func TestRemovingTheAppEndsTheGrantOfALinkWhoseTokenHasEnded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.clk.Advance(9 * time.Hour)
		// The caller may still refuse the removal: the connection goes on.
		if _, err := w.svc.PrepareDelete(ctx); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if err := w.mine(); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.alive("tang") {
			t.Fatalf("%d revocations", w.revokes())
		}
		w.mustNotLeak()
	})
}

// A link that gives no token any more leaves the grant to a copy that does.
func TestRemovingTheAppTakesTheCopyWhereTheLinkGivesNoToken(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.sealedAt("U1", "tang", "a")
		w.user("U2", "again")
		w.connect("U2", "tang")
		if _, err := st.Q().Exec(ctx, `UPDATE linked_accounts SET refresh_enc = '' WHERE user_id = 'U2'`); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.alive("tang") {
			t.Fatalf("%d revocations", w.revokes())
		}
	})
}
