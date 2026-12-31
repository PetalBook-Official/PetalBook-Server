package spaces

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Another repository for a space whose copy on the server lacks old versions:
// with the repository it follows there, everything goes along; with it gone, the
// space can begin again from its current version, when that is asked for.

func (f *rm) again(next string) ConnectRequest {
	req := fileTokenReq(next)
	req.UserID, req.StartAgain = f.user.ID, true
	return req
}

func takeAway(t *testing.T, dir string) {
	t.Helper()
	if err := os.Rename(dir, dir+".gone"); err != nil {
		t.Fatal(err)
	}
}

// begunAgain checks that the repository holds a new history of one author's
// first commit, with everything the space has now.
func begunAgain(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	runGit(t, dir, "fsck", "--full")
	if roots := strings.Fields(runGit(t, dir, "rev-list", "--max-parents=0", "main")); len(roots) != 1 {
		t.Fatalf("%d first commits", len(roots))
	}
	for p, want := range files {
		if got := runGit(t, dir, "show", "main:"+p); !strings.Contains(got, want) {
			t.Fatalf("%s: %q, want %q", p, got, want)
		}
	}
}

func incomplete(t *testing.T, err error, again bool) {
	t.Helper()
	var he *HistoryIncompleteError
	if !errors.As(err, &he) || he.StartAgain != again {
		t.Fatalf("%+v: %v", he, err)
	}
}

func TestASpaceWhoseRepositoryIsGoneBeginsAgainInAnother(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		tree := runGit(t, f.root(in.ID), "rev-parse", "HEAD^{tree}")
		takeAway(t, old)
		next := filterBare(t)
		_, err := f.m.Connect(ctx, h, fileTokenReq(next))
		incomplete(t, err, true)
		emptyRepo(t, next)
		if _, err := f.m.Connect(ctx, h, f.again(next)); err != nil {
			t.Fatal(err)
		}
		begunAgain(t, next, map[string]string{"Tang/Snow.md": "version 3"})
		if got := runGit(t, next, "rev-parse", "main^{tree}"); got != tree {
			t.Fatalf("the version that went there is %s, the space had %s", got, tree)
		}
		if who := runGit(t, next, "log", "-1", "--format=%an", "main"); !strings.Contains(who, "kazuha") {
			t.Fatalf("by %q", who)
		}
		followsURL(t, f, in.ID, next)
		if got, err := h.Space.Get("SNAP000001"); err != nil || got.Body != "version 3\n" {
			t.Fatalf("%v %v", got, err)
		}
		mustWrite(t, h.Space, "After")
		rows := auditRows(t, st, "remote_connected")
		if len(rows) != 1 || rows[0]["startedAgain"] != true || rows[0]["space"] != in.ID {
			t.Fatalf("%+v", rows)
		}
		// The new repository has everything: a third gets its whole history.
		third := filterBare(t)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(third)); err != nil {
			t.Fatal(err)
		}
		begunAgain(t, third, map[string]string{"Tang/Snow.md": "version 3"})
	})
}

func TestBeginningAgainIsRefusedWhileTheOldRepositoryAnswers(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		next := filterBare(t)
		if _, err := f.m.Connect(ctx, h, f.again(next)); !errors.Is(err, ErrConnectConflict) {
			t.Fatalf("%v", err)
		}
		emptyRepo(t, next)
		followsURL(t, f, in.ID, old)
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		wholeRepo(t, next)
	})
}

// A repository that cannot be reached may be there: nothing is given up for it.
func TestARepositoryThatCannotBeReachedIsNotGone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var away atomic.Bool
		old := ""
		var f *rm
		f = remoteManager(t, st, func(o *Options) {
			next := o.RemoteRunner
			o.RemoteRunner = runnerFunc(func(c context.Context, cmd gitstore.Cmd) (string, string, error) {
				if sub, _ := gitstore.Subcommand(cmd.Args); away.Load() && sub == "fetch" {
					return "", "fatal: unable to access 'https://x.test/': Could not resolve host: x.test", errors.New("exit status 128")
				}
				return next.Run(c, cmd)
			})
		})
		in, h, dir := f.partialSpace(t)
		defer h.Release()
		old = dir
		away.Store(true)
		next := filterBare(t)
		for _, req := range []ConnectRequest{fileTokenReq(next), f.again(next)} {
			_, err := f.m.Connect(ctx, h, req)
			var he *HistoryIncompleteError
			if err == nil || errors.As(err, &he) {
				t.Fatalf("%v", err)
			}
		}
		emptyRepo(t, next)
		followsURL(t, f, in.ID, old)
	})
}

func TestBeginningAgainNeedsAnEmptyRepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		takeAway(t, old)
		next := filterBare(t)
		seedRemote(t, next, 1)
		tip := runGit(t, next, "rev-parse", "main")
		if _, err := f.m.Connect(ctx, h, f.again(next)); !errors.Is(err, ErrConnectConflict) {
			t.Fatalf("%v", err)
		}
		if runGit(t, next, "rev-parse", "main") != tip {
			t.Fatal("something was pushed")
		}
		followsURL(t, f, in.ID, old)
	})
}

// A repository deleted and made anew under the same address has nothing of the
// space any more.
func TestARepositoryMadeAnewIsGoneToo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		takeAway(t, old)
		if err := os.Rename(filterBare(t), old); err != nil {
			t.Fatal(err)
		}
		_, err := f.m.Connect(ctx, h, fileTokenReq(old))
		incomplete(t, err, true)
		if _, err := f.m.Connect(ctx, h, f.again(old)); err != nil {
			t.Fatal(err)
		}
		begunAgain(t, old, map[string]string{"Tang/Snow.md": "version 3"})
		followsURL(t, f, in.ID, old)
		mustWrite(t, h.Space, "After")
	})
}

func TestBeginningAgainIsTakenUpAfterARestart(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"connect:beginning", "connect:pushed", "connect:confirm", "connect:switched", "connect:stored"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				reached := make(chan struct{})
				var once sync.Once
				var armed atomic.Bool
				f := remoteManager(t, st, func(o *Options) {
					o.MoveHook = func(c context.Context, _, s string) error {
						if s != step || !armed.Load() {
							return nil
						}
						once.Do(func() { close(reached) })
						<-c.Done()
						return ErrMoveCrash
					}
				})
				in, h, old := f.partialSpace(t)
				takeAway(t, old)
				next := filterBare(t)
				armed.Store(true)
				job, _, err := f.m.StartConnect(ctx, h, f.again(next))
				if err != nil {
					t.Fatal(err)
				}
				h.Release()
				<-reached
				f.reopen(nil)
				j := f.connectJob(in.ID, ended)
				if j.ID != job.ID || j.State != store.JobDone {
					t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
				}
				begunAgain(t, next, map[string]string{"Tang/Snow.md": "version 3"})
				followsURL(t, f, in.ID, next)
				if rows := auditRows(t, st, "remote_connected"); len(rows) != 1 {
					t.Fatalf("%+v", rows)
				}
			})
		})
	}
}

// Somebody else's commit in the new repository, made while the space begins
// again there, stays, and the space stays where it was.
func TestAWriteToTheNewRepositoryMeanwhileStopsTheBeginning(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		next := filterBare(t)
		var armed atomic.Bool
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(_ context.Context, _, s string) error {
				if s == "connect:confirm" && armed.CompareAndSwap(true, false) {
					push(t, next, "Other.md", pageFile("THER000001", "Other", "theirs\n"))
				}
				return nil
			}
		})
		in, h, old := f.partialSpace(t)
		defer h.Release()
		takeAway(t, old)
		armed.Store(true)
		if _, err := f.m.Connect(ctx, h, f.again(next)); !errors.Is(err, ErrConnectConflict) {
			t.Fatalf("%v", err)
		}
		if got := runGit(t, next, "show", "main:Other.md"); !strings.Contains(got, "theirs") {
			t.Fatal(got)
		}
		followsURL(t, f, in.ID, old)
		if got, err := h.Space.Get("SNAP000001"); err != nil || got.Body != "version 3\n" {
			t.Fatalf("%v %v", got, err)
		}
	})
}

// Asked for and answered as a job: the failure says that the space can begin again,
// and trying it again with that word goes on with the same token.
func TestAFailedConnectionIsTriedAgainFromTheCurrentVersion(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h, old := f.partialSpace(t)
		defer h.Release()
		takeAway(t, old)
		next := filterBare(t)
		req := fileTokenReq(next)
		req.UserID = f.user.ID
		_, done, err := f.m.StartConnect(ctx, h, req)
		if err != nil {
			t.Fatal(err)
		}
		incomplete(t, (<-done).Err, true)
		j := f.connectJob(in.ID, ended)
		if n := len(j.Failed); n == 0 || !j.Failed[n-1].StartAgain {
			t.Fatalf("%+v", j.Failed)
		}
		if _, done, err = f.m.RetryConnect(ctx, h, f.user.ID, false); err != nil {
			t.Fatal(err)
		}
		incomplete(t, (<-done).Err, true)
		if _, done, err = f.m.RetryConnect(ctx, h, f.user.ID, true); err != nil {
			t.Fatal(err)
		}
		if res := <-done; res.Err != nil {
			t.Fatal(res.Err)
		}
		begunAgain(t, next, map[string]string{"Tang/Snow.md": "version 3"})
		followsURL(t, f, in.ID, next)
	})
}

// A beginning whose job failed after its first commit had arrived is tried again.
func TestAFailedBeginningIsTriedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var armed atomic.Bool
		f := remoteManager(t, st, func(o *Options) {
			o.MoveHook = func(_ context.Context, _, s string) error {
				if s == "connect:confirm" && armed.CompareAndSwap(true, false) {
					return errors.New("a database hiccup")
				}
				return nil
			}
		})
		_, h, old := f.partialSpace(t)
		defer h.Release()
		takeAway(t, old)
		next := filterBare(t)
		armed.Store(true)
		if _, err := f.m.Connect(ctx, h, f.again(next)); err == nil {
			t.Fatal("it did not fail")
		}
		_, done, err := f.m.RetryConnect(ctx, h, f.user.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if res := <-done; res.Err != nil {
			t.Fatal(errors.Unwrap(res.Err))
		}
		begunAgain(t, next, nil)
	})
}

// The new repository has what the space has, and the old one got versions of a page
// since: they are fetched whole and go along.
func TestOldVersionsThatCameLastGoAlong(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		_, h, old := f.partialSpace(t)
		defer h.Release()
		next := filterBare(t)
		gitCmd(t, old, "push", "-q", next, "main:main")
		push(t, old, "V.md", pageFile("THER000009", "V", "one\n"))
		push(t, old, "V.md", pageFile("THER000009", "V", "two\n"))
		if _, err := f.m.Connect(ctx, h, fileTokenReq(next)); err != nil {
			t.Fatal(err)
		}
		runGit(t, next, "fsck", "--full")
		if got := runGit(t, next, "show", "main~1:V.md"); !strings.Contains(got, "one") {
			t.Fatal(got)
		}
	})
}
