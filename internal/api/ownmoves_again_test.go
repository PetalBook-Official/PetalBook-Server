package api_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A move whose attachments' part failed after their repository was connected goes on with
// what is missing when it is asked for again.
func TestAMoveSentAgainGoesOnWithTheAttachments(t *testing.T) {
	t.Parallel()
	for how, what := range map[string][]string{"both": both, "attachments": {"assets"}} {
		t.Run(how, func(t *testing.T) {
			var fail atomic.Bool
			opts := func(t *testing.T) (struct{}, accOpts) {
				o := ghOpts
				o.spaces = func(s *spaces.Options) {
					s.MoveHook = func(_ context.Context, _, step string) error {
						if step == "own:attachments" && fail.Load() {
							return errors.New("it fails here")
						}
						return nil
					}
				}
				o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
				return struct{}{}, o
			}
			eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
				_, tang := ghSetup(t, a)
				rhine := newSpace(t, tang, "Rhine")
				attach(t, tang, rhine, "a.txt")
				fail.Store(true)
				tang.do("POST", movesPath, moveBody(what, rhine)).want(t, 202, "")
				if r := movesEnded(t, tang); moveOf(t, r, rhine)["state"] != "failed" {
					t.Fatalf("%s", r.raw)
				}
				fail.Store(false)
				made := a.fake.Count("POST", "/user/repos")
				a.clock.Advance(time.Hour)
				if got := tang.do("GET", "/api/account/storage/spaces", nil).want(t, 200, ""); moveListed(got, rhine) == nil {
					t.Fatalf("not listed as to be moved: %s", got.raw)
				}
				got := tang.do("POST", movesPath, moveBody(what, rhine)).want(t, 202, "")
				if got.body["started"] != float64(1) {
					t.Fatalf("%s", got.raw)
				}
				r := movesEnded(t, tang)
				if moveOf(t, r, rhine)["state"] != "done" || a.fake.Count("POST", "/user/repos") != made {
					t.Fatalf("%d repositories before, %d after: %s", made, a.fake.Count("POST", "/user/repos"), r.raw)
				}
				full := "tang-gh/petalbook-rhine-assets"
				if got := gitOut(t, a.fake.BareDir(full), "ls-tree", "-r", "--name-only", "main"); got == "" {
					t.Fatal("the attachment is not in its repository")
				}
			})
		})
	}
}

func moveListed(r result, id string) map[string]any {
	l, _ := r.body["items"].([]any)
	for _, it := range l {
		if m := it.(map[string]any); m["id"] == id || m["space"] != nil && m["space"].(map[string]any)["id"] == id {
			return m
		}
	}
	return nil
}

// An attachment the platform would not take is named before the repository a connection is
// to make for the space is made.
func TestAFileOverTheLimitIsNamedBeforeAConnectionMakesARepository(t *testing.T) {
	t.Parallel()
	opts := func(t *testing.T) (struct{}, accOpts) {
		o := ghOpts
		o.spaces = func(s *spaces.Options) { s.FileLimit = func(string, string) int64 { return 40 } }
		return struct{}{}, o
	}
	eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
		_, tang := ghSetup(t, a)
		rhine := newSpace(t, tang, "Rhine")
		attach(t, tang, rhine, strings.Repeat("n", 30)+".txt")
		body := map[string]any{"create": map[string]any{"owner": "tang-gh"}, "attachments": "repository",
			"credential": map[string]any{"type": "connection", "provider": "github", "via": "user"}}
		r := tang.do("PUT", "/api/spaces/"+rhine+"/remote", body).want(t, 409, "attachments_too_large")
		if files, _ := r.body["files"].([]any); len(files) != 1 {
			t.Fatalf("%s", r.raw)
		}
		if a.fake.Exists("tang-gh/petalbook-rhine") || a.fake.Exists("tang-gh/petalbook-rhine-assets") {
			t.Fatal("a repository was made")
		}
	})
}

// A move that finds a disk full says so and is tried again later.
func TestAMoveWithAFullDiskWaitsAndSaysSo(t *testing.T) {
	t.Parallel()
	for how, step := range map[string]string{"before": "own:run", "in the attachments": "own:attachments"} {
		t.Run(how, func(t *testing.T) {
			var full atomic.Int32
			opts := func(t *testing.T) (struct{}, accOpts) {
				o := ghOpts
				o.spaces = func(s *spaces.Options) {
					s.MoveHook = func(_ context.Context, _, at string) error {
						if at == step && full.Add(-1) >= 0 {
							return fmt.Errorf("writing: %w", syscall.ENOSPC)
						}
						return nil
					}
				}
				o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
				return struct{}{}, o
			}
			eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
				_, tang := ghSetup(t, a)
				rhine, elbe := newSpace(t, tang, "Rhine"), newSpace(t, tang, "Elbe")
				attach(t, tang, rhine, "a.txt")
				attach(t, tang, elbe, "a.txt")
				full.Store(1)
				tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
				if r := endedLater(t, a, tang); moveOf(t, r, rhine)["state"] != "done" {
					t.Fatalf("not tried again: %s", r.raw)
				}
				full.Store(1000)
				tang.do("POST", movesPath, moveBody(both, elbe)).want(t, 202, "")
				r := endedLater(t, a, tang)
				if it := moveOf(t, r, elbe); it["state"] != "failed" || it["code"] != "insufficient_storage" || it["retryable"] != true {
					t.Fatalf("%s", r.raw)
				}
			})
		})
	}
}

// A repository a move made is its space's while the move is asked for again and waits.
func TestTheRepositoryOfAMoveThatWaitsAgainIsNotAnothers(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	g := &moveGate{at: make(chan string, 100)}
	opts := func(t *testing.T) (struct{}, accOpts) {
		o := ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(ctx context.Context, id, step string) error {
				if step == "own:created" && fail.Load() {
					return errors.New("it fails here")
				}
				return g.hook(ctx, id, step)
			}
		}
		o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
		return struct{}{}, o
	}
	eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
		_, tang := ghSetup(t, a)
		rhine, b, c, d := newSpace(t, tang, "Rhine"), newSpace(t, tang, "B"), newSpace(t, tang, "C"), newSpace(t, tang, "D")
		fail.Store(true)
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		if r := movesEnded(t, tang); moveOf(t, r, rhine)["state"] != "failed" {
			t.Fatalf("%s", r.raw)
		}
		fail.Store(false)
		g.hold("own:run")
		defer g.release()
		tang.do("POST", movesPath, moveBody(both, b, c)).want(t, 202, "")
		<-g.at
		<-g.at
		a.clock.Advance(time.Hour)
		if r := tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, ""); r.body["started"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		tang.do("PUT", "/api/spaces/"+d+"/remote", map[string]any{"url": a.fake.URL + "/tang-gh/petalbook-rhine.git",
			"credential": map[string]any{"type": "connection", "provider": "github", "via": "user"}}).want(t, 409, "repo_in_use")
		g.release()
		movesEnded(t, tang)
	})
}

// A repository an earlier move made that is gone is said to be, and another is made
// when the move is asked for once more.
func TestARepositoryThatWasMadeAndIsGone(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	opts := func(t *testing.T) (struct{}, accOpts) {
		o := ghOpts
		o.spaces = func(s *spaces.Options) {
			s.MoveHook = func(_ context.Context, _, step string) error {
				if step == "own:created" && fail.Load() {
					return errors.New("it fails here")
				}
				return nil
			}
		}
		o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
		return struct{}{}, o
	}
	eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
		_, tang := ghSetup(t, a)
		rhine := newSpace(t, tang, "Rhine")
		attach(t, tang, rhine, "a.txt")
		fail.Store(true)
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		movesEnded(t, tang)
		fail.Store(false)
		for _, gone := range []string{"petalbook-rhine", "petalbook-rhine-assets"} {
			a.fake.DeleteRepo("tang-gh/" + gone)
			a.clock.Advance(time.Hour)
			tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
			r := movesEnded(t, tang)
			it := moveOf(t, r, rhine)
			if it["state"] != "failed" || it["code"] != "remote_unavailable" || it["retryable"] != true {
				t.Fatalf("%s: %s", gone, r.raw)
			}
			named, _ := it["repo"].(map[string]any)
			if gone == "petalbook-rhine-assets" {
				named, _ = it["assetsRepo"].(map[string]any)
			}
			if named["fullName"] != "tang-gh/"+gone {
				t.Fatalf("%s is not named: %s", gone, r.raw)
			}
			j, err := store.LastJobOf(context.Background(), a.st.Q(), store.JobStorageOwn, rhine)
			if err != nil || !strings.Contains(j.Error, "tang-gh/"+gone+" ") {
				t.Fatalf("%v %+v", err, j)
			}
		}
		a.clock.Advance(time.Hour)
		tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
		r := movesEnded(t, tang)
		if moveOf(t, r, rhine)["state"] != "done" || !a.fake.Exists("tang-gh/petalbook-rhine") || !a.fake.Exists("tang-gh/petalbook-rhine-assets") {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A repository of attachments that was deleted and made again is another one, though it
// is at the address of the one the space has. A move sent again while the attachments
// are still on the server gives the space the new one, by its id.
func TestAMoveSentAgainWhenTheAttachmentRepositoryWasMadeAgain(t *testing.T) {
	t.Parallel()
	for _, via := range []string{"user", "app"} {
		t.Run(via, func(t *testing.T) {
			var fail atomic.Bool
			opts := func(t *testing.T) (struct{}, accOpts) {
				o := ghOpts
				o.spaces = func(s *spaces.Options) {
					s.MoveHook = func(_ context.Context, _, step string) error {
						if step == "own:attachments" && fail.Load() {
							return errors.New("it fails here")
						}
						return nil
					}
				}
				o.api = func(o *api.Options) { o.ConnectAnswer = time.Millisecond }
				return struct{}{}, o
			}
			eachAccountsOwn(t, opts, func(t *testing.T, a *acc, _ struct{}) {
				_, tang := ghSetup(t, a)
				if via == "app" {
					a.fake.Install("tang-gh", "all")
					installGitHub(t, a, tang, "/api/account/github/install", map[string]any{}, "tang-gh", "tang-gh")
				}
				rhine := newSpace(t, tang, "Rhine")
				attach(t, tang, rhine, "a.txt")
				fail.Store(true)
				tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
				if r := movesEnded(t, tang); moveOf(t, r, rhine)["state"] != "failed" {
					t.Fatalf("%s", r.raw)
				}
				fail.Store(false)
				row := func() *store.Remote {
					r, err := store.GetRemote(context.Background(), a.st.Q(), rhine, store.RoleAssets)
					if err != nil {
						t.Fatal(err)
					}
					return r
				}
				if before := row(); before.Via != via || before.RepoID == 0 {
					t.Fatalf("%+v", before)
				}
				const full = "tang-gh/petalbook-rhine-assets"
				a.fake.DeleteRepo(full)
				again := a.fake.AddRepo("tang-gh", "petalbook-rhine-assets", true)
				a.clock.Advance(time.Hour)
				tang.do("POST", movesPath, moveBody(both, rhine)).want(t, 202, "")
				r := movesEnded(t, tang)
				if got := row(); moveOf(t, r, rhine)["state"] != "done" || got.RepoID != again.ID {
					t.Fatalf("repository %d, the new one %d: %s", got.RepoID, again.ID, r.raw)
				}
				if files := gitOut(t, a.fake.BareDir(full), "ls-tree", "-r", "--name-only", "main"); files == "" {
					t.Fatal("the attachment is not in the new repository")
				}
			})
		})
	}
}
