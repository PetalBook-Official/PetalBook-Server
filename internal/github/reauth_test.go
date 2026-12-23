package github_test

// A 401 does not by itself end a person's connection: the token is renewed once
// and the call made again.

import (
	"errors"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func (w *world) refreshes() int { return w.f.Count("POST", "/login/oauth/access_token") }

func (w *world) link(userID string) *store.RepoLink {
	w.t.Helper()
	l, err := store.GetRepoLink(ctx, w.st.Q(), "github", userID)
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

func (w *world) mine() error {
	_, _, err := w.svc.Repos(ctx, "U1", connections.RepoQuery{Mine: true})
	return err
}

func TestARefusedAccessTokenIsRenewedAndTheCallMadeAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		for name, call := range map[string]func() error{
			"repositories": w.mine,
			"owners":       func() error { _, _, err := w.svc.Owners(ctx, "U1", ""); return err },
			"plan":         func() error { _, err := w.svc.PlanCreate(ctx, "U1", "kazuhahub"); return err },
			"existing": func() error {
				w.f.AddRepo("tang", "old", true)
				_, _, err := w.svc.ResolveExisting(ctx, "U1", "tang", "old", "user")
				return err
			},
			"create": func() error { _, _, err := create(t, w, "U1", "tang", "made"); return err },
		} {
			before := w.refreshes()
			w.f.DropAccess(w.f.AccessTokenOf("tang"))
			if err := call(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if n := w.refreshes() - before; n != 1 || w.link("U1").State != store.LinkOK {
				t.Fatalf("%s: %d renewals, link %s", name, n, w.link("U1").State)
			}
		}
		// A Pages push with the person's live connection: the same.
		w.f.AddRepo("tang", "site", false)
		w.spaceIn(store.DefaultTenantID, "S1", "U1", store.Remote{Via: "user", CredUserID: "U1"})
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		tok, err := w.svc.PushToken(ctx, "S1", true, store.InstallOwner{}, []string{"U1"}, "tang", "site")
		if err != nil || tok != w.f.AccessTokenOf("tang") {
			t.Fatalf("pages: %v", err)
		}
		// The creation that was refused with 401 made nothing: once is what is there.
		if !w.f.Exists("tang/made") {
			t.Fatal("not made")
		}
	})
}

func TestRequestsRefusedTogetherRenewOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		before := w.refreshes()
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		var wg sync.WaitGroup
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := w.mine(); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if n := w.refreshes() - before; n != 1 || w.link("U1").State != store.LinkOK {
			t.Fatalf("%d renewals, link %s", n, w.link("U1").State)
		}
	})
}

func TestATokenRenewedByAnotherProcessIsUsedAndNothingSpent(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		if err := w.mine(); err != nil { // the token is cached here
			t.Fatal(err)
		}
		old := w.f.AccessTokenOf("tang")
		c, _ := githubapp.New(githubapp.Config{API: w.f.URL, Web: w.f.URL, Now: w.clk.Now})
		other, err := github.New(github.Options{Store: st, Secrets: w.box, Client: c, PublicURL: publicURL, Now: w.clk.Now, SettingsTTL: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Tokens().Renew(ctx, "github", "U1"); err != nil {
			t.Fatal(err)
		}
		w.f.DropAccess(old)
		before := w.refreshes()
		if err := w.mine(); err != nil {
			t.Fatal(err)
		}
		if w.refreshes() != before || w.link("U1").State != store.LinkOK {
			t.Fatalf("%d renewals, link %s", w.refreshes()-before, w.link("U1").State)
		}
	})
}

func TestARefusedTokenEndsTheConnectionOnlyWhenItCannotBeRenewed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)

		// The renewal cannot be asked for: the connection stays.
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		w.f.Set(func() { w.f.FailRefresh = true })
		if err := w.mine(); code(err) != "unavailable" || w.link("U1").State != store.LinkOK {
			t.Fatalf("passing failure: %v, link %s", err, w.link("U1").State)
		}
		w.f.Set(func() { w.f.FailRefresh = false })

		// The new token is refused too: told to connect, the connection stays.
		w.f.RejectUsers = true
		before := w.refreshes()
		if err := w.mine(); code(err) != "not_connected" || w.link("U1").State != store.LinkOK {
			t.Fatalf("second 401: %v, link %s", err, w.link("U1").State)
		}
		if n := w.refreshes() - before; n != 1 {
			t.Fatalf("second 401: %d renewals", n)
		}
		w.f.RejectUsers = false

		// A rate limit is not a refusal of the token.
		w.f.LimitUntil(w.clk.Now().Add(time.Minute))
		if err := w.mine(); code(err) != "rate_limited" || w.link("U1").State != store.LinkOK {
			t.Fatalf("limit: %v, link %s", err, w.link("U1").State)
		}
		w.clk.Advance(2 * time.Minute)

		// Revoked: the renewal is refused and the connection ends.
		w.f.RevokeUser("tang")
		if err := w.mine(); code(err) != "not_connected" || w.link("U1").State != store.LinkExpired {
			t.Fatalf("revoked: %v, link %s", err, w.link("U1").State)
		}
	})
}

func TestARefusedTokenWithNoRefreshTokenEndsTheConnection(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		h.configure()
		h.user("U1", "tang")
		h.f.AddUser("tang")
		h.f.NoRefresh = true
		h.connect("U1", "tang")
		w := &world{harness: h}
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		before := w.refreshes()
		if err := w.mine(); code(err) != "not_connected" || w.link("U1").State != store.LinkExpired {
			t.Fatalf("%v, link %s", err, w.link("U1").State)
		}
		if w.refreshes() != before {
			t.Fatal("asked to renew without a refresh token")
		}
	})
}

func TestAnEarlyRenewalThatFailsUsesTheTokenStillGood(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.clk.Advance(8*time.Hour - 3*time.Minute) // within five minutes of its end
		w.f.Set(func() { w.f.FailRefresh = true })
		if err := w.mine(); err != nil {
			t.Fatalf("the token is still good: %v", err)
		}
		w.clk.Advance(4 * time.Minute)
		if err := w.mine(); code(err) != "unavailable" || w.link("U1").State != store.LinkOK {
			t.Fatalf("ended token: %v, link %s", err, w.link("U1").State)
		}
	})
}

// Whatever status a renewal is answered with is about the renewal: it is never
// read as GitHub's answer about the repository the call was for.
func TestARefusedRenewalRequestIsNotAnAnswerAboutTheRepository(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AddRepo("tang", "site", false)
		w.spaceIn(store.DefaultTenantID, "S1", "U1", store.Remote{Via: "user", CredUserID: "U1"})
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		for _, answer := range []int{401, 403, 404, 422} {
			w.f.Set(func() { w.f.RefreshStatus = answer })
			_, err := w.svc.PushToken(ctx, "S1", true, store.InstallOwner{}, []string{"U1"}, "tang", "site")
			var ce *gitstore.CredentialError
			if !errors.As(err, &ce) || !ce.Offline {
				t.Fatalf("%d, push: %v", answer, err)
			}
			if _, _, err := w.svc.ResolveExisting(ctx, "U1", "tang", "site", "user"); code(err) != "unavailable" {
				t.Fatalf("%d, existing: %v", answer, err)
			}
			if _, _, err := create(t, w, "U1", "tang", "made"); code(err) != "unavailable" {
				t.Fatalf("%d, create: %v", answer, err)
			}
			if w.link("U1").State != store.LinkOK {
				t.Fatalf("%d: link %s", answer, w.link("U1").State)
			}
		}
	})
}

// The account a repository is planned for is the only one it is made in.
func TestARepositoryIsNotMadeInAnAccountConnectedMeanwhile(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AddUser("other")
		p, err := w.svc.PlanCreate(ctx, "U1", "tang")
		if err != nil {
			t.Fatal(err)
		}
		if err := w.svc.Disconnect(ctx, "U1"); err != nil {
			t.Fatal(err)
		}
		w.connect("U1", "other")
		r, err := w.svc.CreateRepo(ctx, p, connections.NewRepoSpec{Name: "notes", Private: true})
		if code(err) != "not_connected" || w.f.Exists("other/notes") || w.f.Exists("tang/notes") {
			t.Fatalf("%+v, %v", r, err)
		}
	})
}

// A host that renews but refuses every new token is not asked to renew again
// for each request.
func TestATokenRefusedRightAfterItsRenewalIsNotRenewedAgainAtOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.RejectUsers = true
		before := w.refreshes()
		for range 20 {
			if err := w.mine(); code(err) != "not_connected" {
				t.Fatal(err)
			}
		}
		if n := w.refreshes() - before; n != 1 || w.link("U1").State != store.LinkOK {
			t.Fatalf("%d renewals, link %s", n, w.link("U1").State)
		}
		w.clk.Advance(2 * time.Minute)
		w.mine()
		if n := w.refreshes() - before; n != 2 {
			t.Fatalf("later: %d renewals", n)
		}
		w.f.RejectUsers = false
		if err := w.mine(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTheTokenToCheckAPagesTargetIsOneGitHubAccepts(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AddRepo("tang", "site", false)
		w.spaceIn(store.DefaultTenantID, "S1", "U1", store.Remote{Via: "user", CredUserID: "U1"})
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		tok, err := w.svc.PagesToken(ctx, "S1", "U1", "tang", "site", "user")
		if err != nil || tok != w.f.AccessTokenOf("tang") {
			t.Fatalf("%v", err)
		}
	})
}

// The stored token somebody else renewed may be refused for its own age: that
// says nothing of new tokens, and the next call renews.
func TestAStoredTokenThatIsRefusedDoesNotKeepTheNextCallFromRenewing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		if err := w.mine(); err != nil {
			t.Fatal(err)
		}
		old := w.f.AccessTokenOf("tang")
		c, err := githubapp.New(githubapp.Config{API: w.f.URL, Web: w.f.URL, Now: w.clk.Now})
		if err != nil {
			t.Fatal(err)
		}
		other, err := github.New(github.Options{Store: st, Secrets: w.box, Client: c, PublicURL: publicURL, Now: w.clk.Now, SettingsTTL: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Tokens().Renew(ctx, "github", "U1"); err != nil {
			t.Fatal(err)
		}
		w.f.DropAccess(old)
		w.f.DropAccess(w.f.AccessTokenOf("tang"))
		before := w.refreshes()
		if err := w.mine(); code(err) != "not_connected" || w.refreshes() != before {
			t.Fatalf("the first call: %v, %d renewals", err, w.refreshes()-before)
		}
		if err := w.mine(); err != nil || w.refreshes()-before != 1 {
			t.Fatalf("the second call: %v, %d renewals", err, w.refreshes()-before)
		}
	})
}
