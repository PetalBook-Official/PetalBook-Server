package github_test

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// another is a second server process on the same database.
func (h *harness) another() *github.Service {
	h.t.Helper()
	c, err := githubapp.New(githubapp.Config{API: h.f.URL, Web: h.f.URL, Now: h.clk.Now})
	if err != nil {
		h.t.Fatal(err)
	}
	reg := connections.NewRegistry()
	reg.SetRequire(func() string { return "any" })
	log := slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tok := connections.NewTokens(connections.TokenOptions{Store: h.st, Secrets: h.box, Registry: reg, Now: h.clk.Now, Logger: log})
	svc, err := github.New(github.Options{Store: h.st, Secrets: h.box, Client: c, PublicURL: publicURL, Now: h.clk.Now, Tokens: tok, Logger: log, SettingsTTL: time.Nanosecond})
	if err != nil {
		h.t.Fatal(err)
	}
	reg.Add(svc)
	return svc
}

// sealedAt makes targets of the person in their own account, each with a copy of
// their connection, and removes the connection.
func (w *world) sealedAt(userID, login string, names ...string) {
	w.t.Helper()
	var at []store.PagesCopy
	for _, n := range names {
		w.f.AddRepo(login, n, false)
		at = append(at, store.PagesCopy{Repo: login + "/" + n, Branch: "gh-pages"})
		if err := store.PutPagesTarget(ctx, w.st.Q(), store.PagesTarget{Repo: login + "/" + n, Branch: "gh-pages", Users: []string{userID}}); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.svc.SealCredential(ctx, userID, at); err != nil {
		w.t.Fatal(err)
	}
	if err := w.svc.Disconnect(ctx, userID); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) sealedOf(repo string) string {
	w.t.Helper()
	t, err := store.GetPagesTarget(ctx, w.st.Q(), repo, "gh-pages")
	if err != nil {
		w.t.Fatal(err)
	}
	return t.Sealed
}

func (w *world) revokes() int { return w.f.Count("DELETE", "/applications/"+w.f.ClientID+"/grant") }

func TestTwoServersSpendTheRefreshTokenOfTheCopiesOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.sealedAt("U1", "tang", "a", "b")
		other := w.another()
		w.clk.Advance(9 * time.Hour)
		before := w.refreshes()
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				svc, repo := w.svc, "tang/a"
				if i%2 == 1 {
					svc = other
				}
				if i%4 > 1 {
					repo = "tang/b"
				}
				for range 200 { // one that finds it being renewed is to try again
					if _, err := svc.SealedPushToken(ctx, repo, "gh-pages"); err == nil {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Error("no token was given")
			}()
		}
		wg.Wait()
		if n := w.refreshes() - before; n != 1 {
			t.Fatalf("%d renewals", n)
		}
		w.mustNotLeak()
	})
}

func TestOfRemovalsThatEndTogetherOneRevokesTheGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for round := range 8 {
			w := newWorldAgain(t, st, round)
			w.sealedAt("U1", "tang", "a", "b", "c")
			svcs := []*github.Service{w.svc, w.another(), w.another()}
			if w.revokes() != 0 {
				t.Fatal("revoked with the link")
			}
			var wg sync.WaitGroup
			for i, n := range []string{"a", "b", "c"} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := svcs[i].EndSealed(ctx, "tang/"+n, "gh-pages", i != 1); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if n := w.revokes(); n != 1 {
				t.Fatalf("round %d: %d revocations", round, n)
			}
			if err := store.DeletePagesTarget(ctx, st.Q(), "tang/b", "gh-pages"); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// newWorldAgain is a new world on a database that may hold the person already.
func newWorldAgain(t *testing.T, st *store.Store, round int) *world {
	if round == 0 {
		return newWorld(t, st)
	}
	h := newHarness(t, st)
	h.configure()
	h.f.AddUser("tang")
	w := &world{harness: h}
	h.connect("U1", "tang")
	return w
}

func TestTheCopyOfAnotherPersonIsNotTouched(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.user("U2", "bob")
		w.f.AddUser("bob")
		w.connect("U2", "bob")
		w.sealedAt("U1", "tang", "a")
		w.sealedAt("U2", "bob", "b")
		bobs := w.sealedOf("bob/b")
		// Neither a renewal ...
		w.clk.Advance(9 * time.Hour)
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil {
			t.Fatal(err)
		}
		// ... nor a new copy of the first person at the same target.
		w.connect("U1", "tang")
		if err := w.svc.SealCredential(ctx, "U1", []store.PagesCopy{{Repo: "bob/b", Branch: "gh-pages"}, {Repo: "tang/a", Branch: "gh-pages"}}); err != nil {
			t.Fatal(err)
		}
		if w.sealedOf("bob/b") != bobs || !strings.HasPrefix(w.sealedOf("tang/a"), "U1:") {
			t.Fatal("the other person's copy changed")
		}
		// Its grant is its own.
		if err := w.svc.EndSealed(ctx, "bob/b", "gh-pages", true); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 1 || w.f.AccessTokenOf("tang") == "" {
			t.Fatalf("%d revocations", w.revokes())
		}
	})
}

// The person is back, with the same account: the end of the old copy leaves
// their connection alone.
func TestTheSamePersonConnectedAgainKeepsTheirGrant(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.sealedAt("U1", "tang", "a")
		w.connect("U1", "tang")
		old := w.sealedOf("tang/a")
		w.clk.Advance(9 * time.Hour)
		if _, err := w.svc.SealedPushToken(ctx, "tang/a", "gh-pages"); err != nil || w.sealedOf("tang/a") == old {
			t.Fatal(err)
		}
		if err := w.svc.EndSealed(ctx, "tang/a", "gh-pages", true); err != nil {
			t.Fatal(err)
		}
		if w.revokes() != 0 || w.mine() != nil {
			t.Fatalf("%d revocations, %v", w.revokes(), w.mine())
		}
	})
}
