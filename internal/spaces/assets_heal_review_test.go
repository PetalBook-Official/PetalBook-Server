package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A clone found damaged while the remote was down, on which a later refresh
// works, is looked at again.
func TestARefreshThatWorksLooksAtADamagedCloneAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, rel := restartWithAttachment(t, st, func(string) {}, nil)
		lookAgain(a, h)
		mark := markClone(t, a)
		a.r.setDown(true)
		// A ref to an object that was never written: git still fetches around it,
		// and a look finds it. (An empty pack is damage to some versions of Git
		// and nothing to others.)
		p := filepath.Join(a.m.assetsDir(a.in.ID), ".git", "refs", "tags", "cut")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.Repeat("1", 40)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		a.m.healAssets(a.in.ID)
		a.m.waitAssetHeal(a.in.ID)
		if !a.m.assetsDamaged(a.in.ID) {
			t.Fatal("not found damaged")
		}
		a.r.setDown(false)
		a.clk.Advance(2 * time.Hour)
		lookAgain(a, h)
		if a.m.assetsDamaged(a.in.ID) || exists(mark) {
			t.Fatal("still the damaged clone")
		}
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

// A rebuild that fails after the repository was connected anew says nothing of
// the new clone.
func TestAnOldRebuildDoesNotMarkTheNewCloneDamaged(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, _ := restartWithAttachment(t, st, func(dir string) {
			empty(t, dir, "refs/remotes/origin/main")
		}, func(b *assetFixture) {
			b.m.testHook = func(point string) {
				if point != "assets-heal" {
					return
				}
				b.m.testHook = nil
				h, err := b.m.Open(ctx, b.user, b.in.ID)
				if err != nil {
					t.Error(err)
					return
				}
				defer h.Release()
				if _, err := b.m.ConnectAssets(ctx, h, fileTokenReq(b.aRemote)); err != nil {
					t.Error(err)
				}
				b.r.setDown(true)
			}
		})
		lookAgain(a, h)
		if a.m.assetsDamaged(a.in.ID) {
			t.Fatal("the new clone is taken for damaged")
		}
	})
}

func TestACloneAMovePutsInPlaceIsNotTakenForDamaged(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		row, err := store.GetRemote(ctx, a.st.Q(), a.in.ID, store.RoleAssets)
		if err != nil {
			t.Fatal(err)
		}
		trial := a.m.assetsDir(a.in.ID) + ".trial"
		repo, err := a.m.openTrialAssets(ctx, a.in.ID, trial, row)
		if err != nil {
			t.Fatal(err)
		}
		a.m.setAssetsDamaged(a.in.ID, true)
		a.m.installAssets(ctx, a.in.ID, trial, a.h.Space, repo)
		if a.m.assetsDamaged(a.in.ID) {
			t.Fatal("still marked")
		}
	})
}

// gone restarts with the clone's packed refs emptied, so that the table is not
// known, after the test has done what it wants to the repository.
func gone(t *testing.T, st *store.Store, before, after func(a *assetFixture)) (*assetFixture, *Handle) {
	t.Helper()
	a := newAssetFixture(t, st)
	if before != nil {
		before(a)
	}
	a.connectAssets()
	dir := a.m.assetsDir(a.in.ID)
	a.h.Release()
	a.m.Close()
	if refs, _ := filepath.Glob(filepath.Join(dir, ".git", "refs", "remotes", "origin", "*")); len(refs) > 0 {
		runGit(t, dir, "pack-refs", "--all")
		empty(t, dir, "packed-refs")
	}
	after(a)
	b := reopen(t, a)
	h, err := b.m.Open(ctx, b.user, b.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	return b, h
}

func TestAnEmptyRepositoryWhoseCredentialIsGoneCanBeDisconnected(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h := gone(t, st, nil, func(a *assetFixture) {
			row, err := store.GetRemote(ctx, a.st.Q(), a.in.ID, store.RoleAssets)
			if err != nil {
				t.Fatal(err)
			}
			row.CredType = CredConnection
			if err := store.PutRemote(ctx, a.st.Q(), *row); err != nil {
				t.Fatal(err)
			}
		})
		if err := a.m.DisconnectAssets(ctx, h); err != nil {
			t.Fatal(err)
		}
	})
}

// A repository in which a refresh or the connect saw files is never let go on
// the word of a host that says it is not there.
func TestARepositoryThatHadFilesIsKeptWhenItIsNotFound(t *testing.T) {
	for _, when := range []string{"at the connect", "at a later refresh"} {
		t.Run(when, func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				var before func(*assetFixture)
				if when == "at the connect" {
					before = func(a *assetFixture) { push(t, a.aRemote, pageA+"/theirs.png", "THEIRS") }
				}
				a, h := gone(t, st, before, func(a *assetFixture) {
					if when != "at the connect" {
						// Seen by a server that runs, then the power cut.
						b := reopen(t, a)
						bh, err := b.m.Open(ctx, b.user, b.in.ID)
						if err != nil {
							t.Fatal(err)
						}
						push(t, a.aRemote, pageA+"/theirs.png", "THEIRS")
						lookAgain(b, bh)
						dir := b.m.assetsDir(b.in.ID)
						bh.Release()
						b.m.Close()
						runGit(t, dir, "pack-refs", "--all")
						empty(t, dir, "packed-refs")
					}
					os.RemoveAll(a.aRemote)
				})
				if err := a.m.DisconnectAssets(ctx, h); !isUnavailable(err) {
					t.Errorf("disconnect: %v", err)
				}
				if _, err := a.m.ConnectAssets(ctx, h, fileTokenReq(filterBare(t))); !isUnavailable(err) {
					t.Errorf("replace: %v", err)
				}
			})
		})
	}
}

func TestAMoveThatWaitsForARebuildEndsWithItsContext(t *testing.T) {
	for _, running := range []bool{true, false} {
		t.Run(map[bool]string{true: "one under way", false: "its own"}[running], func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				hold := make(chan struct{})
				held := make(chan struct{}, 4)
				a, _, _ := restartWithAttachment(t, st, func(dir string) { empty(t, dir, "HEAD") }, func(b *assetFixture) {
					if !running {
						b.r.setDown(true)
					}
				})
				defer close(hold)
				if !running {
					// The first rebuild failed; the move starts one of its own.
					a.m.waitAssetHeal(a.in.ID)
					a.r.setDown(false)
				} else {
					a.m.waitAssetHeal(a.in.ID)
					a.clk.Advance(2 * time.Hour)
					empty(t, a.m.assetsDir(a.in.ID), "HEAD")
				}
				mctx, cancel := context.WithCancel(ctx)
				defer cancel()
				a.m.testHook = func(point string) {
					switch point {
					case "assets-heal":
						held <- struct{}{}
						<-hold
					case "assets-move-wait":
						cancel()
					}
				}
				if running {
					a.m.healAssets(a.in.ID)
					<-held
				}
				done := make(chan error, 1)
				go func() {
					_, _, err := a.m.moveRepo(mctx, a.in.ID)
					done <- err
				}()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the move waits on")
				}
			})
		})
	}
}

func TestAMoveThatCannotMakeTheCloneAgainSaysToTryLater(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, _, _ := restartWithAttachment(t, st, func(dir string) { empty(t, dir, "HEAD") }, func(b *assetFixture) { b.r.setDown(true) })
		_, _, err := a.m.moveRepo(ctx, a.in.ID)
		if err == nil || !strings.Contains(err.Error(), "again later") {
			t.Fatal(err)
		}
	})
}

// A look that waits for the operation under way of its repository does not take
// one of the server's two places for looks.
func TestALookThatWaitsForItsRepositoryTakesNoPlace(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		r, _, err := a.m.assetRepo(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		entered := make(chan struct{}, 1)
		a.r.mu.Lock()
		a.r.hold, a.r.entered = hold, entered
		a.r.mu.Unlock()
		refreshed := make(chan struct{})
		go func() { r.Refresh(ctx, true); close(refreshed) }()
		<-entered
		asked, looked := make(chan struct{}), make(chan struct{})
		var once sync.Once
		a.m.testHook = func(point string) {
			if point == "assets-look" {
				once.Do(func() { close(asked) })
			}
		}
		go func() { a.m.lookAtClone(ctx, a.in.ID, r); close(looked) }()
		<-asked
		taken := len(a.m.as.looks)
		close(hold)
		<-refreshed
		<-looked
		if taken != 0 {
			t.Fatalf("%d places taken while it waits", taken)
		}
	})
}

// What keeps a published site waiting is told from what never gets better.
func TestWhatIsLeftOutOfASite(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a, h, rel := restartWithAttachment(t, st, func(string) {}, nil)
		lookAgain(a, h)
		read := func() error {
			f, _, _, err := a.m.OpenPublicAsset(ctx, a.in.ID, rel)
			if err == nil {
				f.Close()
				t.Fatal("read")
			}
			return err
		}
		a.r.setDown(true)
		if got := AssetPushReason(read()); got != "" {
			t.Errorf("network: %q", got)
		}
		a.r.setDown(false)
		// The contents are gone from the remote: it says "not our ref".
		id := runGit(t, a.aRemote, "rev-parse", "main:"+strings.TrimPrefix(rel, "assets/"))
		if err := os.Remove(filepath.Join(a.aRemote, "objects", id[:2], id[2:])); err != nil {
			t.Fatal(err)
		}
		err := read()
		var nc *space.NotCachedError
		if got := AssetPushReason(err); got != "missing" || !errors.As(err, &nc) {
			t.Errorf("gone: %q, %v", got, err)
		}
		for name, c := range map[string]struct {
			err  error
			want string
		}{
			"fetching": {&space.NotCachedError{Fetching: true}, ""},
			"unknown":  {errAssetsUnknown(), ""},
			"damaged":  {errAssetsRebuilding(), ""},
		} {
			if got := AssetPushReason(c.err); got != c.want {
				t.Errorf("%s: %q", name, got)
			}
		}
	})
}
