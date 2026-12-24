package github_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// slowTokens is a GitHub that takes its time over each new pair of tokens.
type slowTokens struct{ d time.Duration }

func (s slowTokens) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if strings.HasSuffix(r.URL.Path, "access_token") {
		time.Sleep(s.d)
	}
	return res, err
}

func (w *world) target(repo string) []store.PagesCopy {
	w.t.Helper()
	owner, name, _ := strings.Cut(repo, "/")
	w.f.AddRepo(owner, name, false)
	if err := store.PutPagesTarget(ctx, w.st.Q(), store.PagesTarget{Repo: repo, Branch: "gh-pages", Users: []string{"U1"}}); err != nil {
		w.t.Fatal(err)
	}
	return []store.PagesCopy{{Repo: repo, Branch: "gh-pages"}}
}

func (w *world) alive(login string) bool { return w.f.RefreshTokenOf(login) != "" }

func TestACopyWaitsForTheRenewalUnderWay(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		at := w.target("tang/a")
		c, err := githubapp.New(githubapp.Config{API: w.f.URL, Web: w.f.URL, Now: w.clk.Now, HTTP: &http.Client{Transport: slowTokens{7 * time.Second}}})
		if err != nil {
			t.Fatal(err)
		}
		reg := connections.NewRegistry()
		tok := connections.NewTokens(connections.TokenOptions{Store: st, Secrets: w.box, Registry: reg, Now: w.clk.Now})
		slow, err := github.New(github.Options{Store: st, Secrets: w.box, Client: c, PublicURL: publicURL, Now: w.clk.Now, Tokens: tok, SettingsTTL: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		reg.Add(slow)
		w.clk.Advance(9 * time.Hour)
		before := w.refreshes()
		done := make(chan struct{})
		go func() { defer close(done); _, _ = slow.UserToken(ctx, "U1") }()
		for w.refreshes() == before {
			time.Sleep(10 * time.Millisecond)
		}
		if err := w.svc.SealCredential(ctx, "U1", at); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		<-done
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.EndSealed(ctx, "tang/a", "gh-pages", true); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.alive("tang") {
			t.Fatalf("%d revocations", w.revokes())
		}
		w.mustNotLeak()
	})
}

// A deletion that stopped before the connection was removed is asked for again:
// a copy renewed meanwhile holds the pair that lives.
func TestSealingAgainKeepsTheNewerPair(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		at := w.target("tang/a")
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.SealCredential(ctx, "U1", at); err != nil {
			t.Fatal(err)
		}
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.SealCredential(ctx, "U1", append(w.target("tang/b"), at...)); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		for _, repo := range []string{"tang/a", "tang/b"} {
			if _, err := w.svc.SealedPushToken(ctx, repo, "gh-pages"); err != nil {
				t.Fatal(repo, err)
			}
		}
	})
}

// The other way about: the link was renewed after the first sealing.
func TestSealingAgainTakesANewerPairOfTheLink(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		at := w.target("tang/a")
		if err := w.svc.SealCredential(ctx, "U1", at); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if _, err := w.svc.UserToken(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.SealCredential(ctx, "U1", at); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil {
			t.Fatal(err)
		}
	})
}

// A copy is of the first provider's App: it holds no grant of another.
func TestACopyDoesNotKeepTheGrantOfAnotherProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		m, reg := newManager(t, w.harness, true)
		second := githubapptest.New(t, w.clk)
		if _, _, err := m.CreateProvider(ctx, "A1", body(t, second, "corp")); err != nil {
			t.Fatal(err)
		}
		p, _ := reg.Get("corp")
		corp := p.(*github.Service)
		id := w.f.Account("tang").ID
		second.AddUser("tang")
		second.SetAccount("tang", func(a *githubapptest.Account) { a.ID = id })
		u, b, err := corp.StartAuthorization(ctx, "U1", "/x")
		if err != nil {
			t.Fatal(err)
		}
		back, err := http.NewRequest("GET", second.Authorize(u, "tang"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if to, ok := corp.CompleteAuthorization(ctx, b, "U1", back.URL.Query()); !ok || second.AccessTokenOf("tang") == "" {
			t.Fatal("not connected", to)
		}
		w.sealedAt("U1", "tang", "a")
		if err := corp.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if second.AccessTokenOf("tang") != "" {
			t.Fatal("the other provider's grant is alive")
		}
		if w.revokes() != 0 {
			t.Fatal("the grant of the copy was revoked")
		}
	})
}

// The person ended the App's access on GitHub while a copy waited: the copy is
// dead, and a grant given since is not kept for its sake.
func TestADeadCopyDoesNotKeepAGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, wait := range []time.Duration{0, 9 * time.Hour} {
			w := newWorldAgain(t, st, int(wait))
			w.sealedAt("U1", "tang", "a")
			w.f.RevokeUser("tang")
			if wait == 0 {
				w.user("U2", "again")
			}
			w.connect("U2", "tang")
			w.clk.Advance(wait)
			if err := w.svc.Disconnect(ctx, "U2"); err != nil {
				t.Fatal(err)
			}
			if w.revokes() != 1 || w.alive("tang") {
				t.Fatalf("after %v: %d revocations", wait, w.revokes())
			}
			// It is known to be dead now: nothing is asked with it any more.
			before := w.refreshes()
			if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err == nil || w.refreshes() != before {
				t.Fatalf("%v, %d renewals", err, w.refreshes()-before)
			}
			if err := store.DeletePagesTarget(ctx, st.Q(), "tang/a", "gh-pages"); err != nil {
				t.Fatal(err)
			}
			w.mustNotLeak()
		}
	})
}

// GitHub fails when it is asked about the copy: it may be alive, and it stays.
func TestACopyThatCannotBeAskedAboutKeepsTheGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.sealedAt("U1", "tang", "a")
		w.user("U2", "again")
		w.connect("U2", "tang")
		w.clk.Advance(9 * time.Hour)
		w.f.Set(func() { w.f.FailRefresh = true })
		if err := w.svc.Disconnect(ctx, "U2"); err != nil {
			t.Fatal(err)
		}
		w.f.Set(func() { w.f.FailRefresh = false })
		if w.revokes() != 0 {
			t.Fatal("the grant was revoked")
		}
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestACopyPutInThePlaceOfAnotherAccountsEndsItsGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.sealedAt("U1", "tang", "a", "b")
		w.f.AddUser("tang2")
		w.connect("U1", "tang2")
		seal := func(repo string) {
			t.Helper()
			if err := w.svc.SealCredential(ctx, "U1", []store.PagesCopy{{Repo: repo, Branch: "gh-pages"}}); err != nil {
				t.Fatal(err)
			}
		}
		seal("tang/a")
		if w.revokes() != 0 || !w.alive("tang") {
			t.Fatal("the first account's grant went while a copy of it is left")
		}
		seal("tang/b")
		if w.revokes() != 1 || w.alive("tang") || !w.alive("tang2") {
			t.Fatalf("%d revocations, tang %v, tang2 %v", w.revokes(), w.alive("tang"), w.alive("tang2"))
		}
	})
}

func TestRemovingTheAppEndsTheGrantsOfTheCopies(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, ended := range []bool{false, true} {
			w := newWorldAgain(t, st, map[bool]int{false: 0, true: 1}[ended])
			w.sealedAt("U1", "tang", "a", "b")
			if ended {
				w.clk.Advance(9 * time.Hour)
			}
			if err := w.svc.Delete(ctx); err != nil {
				t.Fatal(err)
			}
			if w.sealedOf("tang/a") != "" || w.sealedOf("tang/b") != "" {
				t.Fatal("a copy is left")
			}
			if w.revokes() != 1 || w.f.AccessTokenOf("tang") != "" {
				t.Fatalf("token ended %v: %d revocations", ended, w.revokes())
			}
			for _, n := range []string{"tang/a", "tang/b"} {
				if err := store.DeletePagesTarget(ctx, st.Q(), n, "gh-pages"); err != nil {
					t.Fatal(err)
				}
			}
			w.mustNotLeak()
		}
	})
}

// Removing the connection that was just copied asks GitHub nothing.
func TestRemovingACopiedConnectionAsksNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		at := w.target("tang/a")
		w.clk.Advance(9 * time.Hour)
		if err := w.svc.SealCredential(ctx, "U1", at); err != nil {
			t.Fatal(err)
		}
		renewals, users := w.refreshes(), w.f.Count("GET", "/user")
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if w.refreshes() != renewals || w.f.Count("GET", "/user") != users || w.revokes() != 0 {
			t.Fatal("GitHub was asked")
		}
	})
}

// The link was renewed after it was copied: the copy holds a spent pair and no
// grant, which ends with the link.
func TestAnOlderCopyOfTheConnectionDoesNotKeepTheGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		if err := w.svc.SealCredential(ctx, "U1", w.target("tang/a")); err != nil {
			t.Fatal(err)
		}
		w.clk.Advance(9 * time.Hour)
		if _, err := w.svc.UserToken(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.alive("tang") {
			t.Fatalf("%d revocations", w.revokes())
		}
		w.mustNotLeak()
	})
}
