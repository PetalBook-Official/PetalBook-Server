package spaces

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A clone of an attachment repository that a power cut left unreadable is made
// again from the remote.

// restartWithAttachment stores one attachment, stops the server, lets the test
// change the clone while nothing has it open, and starts again. The cache is
// emptied, so that a read needs the repository.
func restartWithAttachment(t *testing.T, st *store.Store, damage func(dir string), before func(*assetFixture)) (*assetFixture, *Handle, string) {
	t.Helper()
	a := newAssetFixture(t, st)
	a.connectAssets()
	first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.m.AssetCache().DropSpace(a.in.ID); err != nil {
		t.Fatal(err)
	}
	dir := a.m.assetsDir(a.in.ID)
	a.h.Release()
	a.m.Close()
	damage(dir)
	b := reopen(t, a)
	if before != nil {
		before(b)
	}
	h, err := b.m.Open(ctx, b.user, b.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Release)
	return b, h, first.Rel
}

// empty truncates every file of dir that matches the pattern, and there must be
// one.
func empty(t *testing.T, dir, pattern string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, ".git", pattern))
	if len(files) == 0 {
		t.Fatalf("no file %s to empty", pattern)
	}
	for _, p := range files {
		os.Chmod(p, 0o644)
		if err := os.Truncate(p, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// waitAssetHeal waits for the look under way, if there is one.
func (m *Manager) waitAssetHeal(id string) {
	m.as.mu.Lock()
	var running chan struct{}
	if h := m.as.heals[id]; h != nil {
		running = h.running
	}
	m.as.mu.Unlock()
	if running != nil {
		<-running
	}
}

// lookAgain refreshes the table, as a pull does, and waits for a rebuild that
// this or an earlier look started.
func lookAgain(a *assetFixture, h *Handle) {
	a.m.refreshAssets(a.in.ID, h.Space)
	a.m.waitAssetHeal(a.in.ID)
}

func markClone(t *testing.T, a *assetFixture) string {
	t.Helper()
	mark := filepath.Join(a.m.assetsDir(a.in.ID), ".git", "the-same-one")
	if err := os.WriteFile(mark, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return mark
}

func TestADamagedAttachmentCloneIsMadeAgain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, pattern string }{
		{"HEAD", "HEAD"},
		{"the branch's ref", "refs/remotes/origin/main"},
		{"a pack index", "objects/pack/*.idx"},
		{"a pack", "objects/pack/*.pack"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				a, h, rel := restartWithAttachment(t, st, func(dir string) {
					empty(t, dir, c.pattern)
					os.WriteFile(filepath.Join(dir, ".git", "the-same-one"), nil, 0o644)
				}, nil)
				lookAgain(a, h)
				if exists(filepath.Join(a.m.assetsDir(a.in.ID), ".git", "the-same-one")) {
					t.Fatal("the clone was not replaced")
				}
				if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
					t.Fatalf("%q %v", body, err)
				}
				next, err := h.Space.PutAsset(space.Author{}, pageA, "next.png", []byte("NEXT"))
				if err != nil || !hasFile(t, a.aRemote, pageA+"/"+next.Name) {
					t.Fatalf("upload: %v", err)
				}
			})
		})
	}
}

func TestANetworkFailureNeverReplacesAHealthyAttachmentClone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, h, _ := restartWithAttachment(t, st, func(string) {}, nil)
		lookAgain(a, h)
		mark := markClone(t, a)
		a.r.setDown(true)
		for range 2 {
			lookAgain(a, h)
			a.clk.Advance(2 * time.Hour)
		}
		if !exists(mark) {
			t.Fatal("the clone was replaced")
		}
	})
}

func TestADamagedAttachmentCloneStaysUntilTheRemoteCanBeReached(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mark string
		a, h, rel := restartWithAttachment(t, st, func(dir string) {
			empty(t, dir, "HEAD")
			mark = filepath.Join(dir, ".git", "the-same-one")
			os.WriteFile(mark, nil, 0o644)
		}, func(b *assetFixture) { b.r.setDown(true) })
		lookAgain(a, h)
		if !exists(mark) {
			t.Fatal("the damaged clone is gone and there is no other")
		}
		var ue *space.UnavailableError
		if _, _, err := readAsset(t, h.Space, rel); !errors.As(err, &ue) {
			t.Fatalf("read: %v", err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, pageA, "next.png", []byte("NEXT")); !errors.As(err, &ue) {
			t.Fatalf("upload: %v", err)
		}
		if exists(filepath.Join(a.root(a.in.ID), "assets")) {
			t.Fatal("an upload stayed in the space")
		}
		a.r.setDown(false)
		a.clk.Advance(2 * time.Minute)
		lookAgain(a, h)
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" || exists(mark) {
			t.Fatalf("%q %v", body, err)
		}
	})
}

func TestAnAttachmentCloneIsNotMadeAgainTwiceWithinTheHour(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, h, rel := restartWithAttachment(t, st, func(dir string) { empty(t, dir, "HEAD") }, nil)
		lookAgain(a, h)
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
		empty(t, a.m.assetsDir(a.in.ID), "HEAD")
		mark := markClone(t, a)
		a.clk.Advance(30 * time.Minute)
		lookAgain(a, h)
		if !exists(mark) {
			t.Fatal("made again within the hour")
		}
		a.clk.Advance(31 * time.Minute)
		lookAgain(a, h)
		if exists(mark) {
			t.Fatal("not made again after the hour")
		}
		a.m.AssetCache().DropSpace(a.in.ID)
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

func TestRequestsShareOneRebuildAndDoNotWaitForIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var mu sync.Mutex
		builds := 0
		hold := make(chan struct{})
		release := sync.OnceFunc(func() { close(hold) })
		defer release()
		a, h, rel := restartWithAttachment(t, st, func(dir string) { empty(t, dir, "HEAD") }, func(b *assetFixture) {
			b.m.testHook = func(point string) {
				if point == "assets-heal" {
					mu.Lock()
					builds++
					mu.Unlock()
					<-hold
				}
			}
		})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, errs[i] = readAsset(t, h.Space, rel)
			}()
		}
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a.m.healAssets(a.in.ID)
				a.m.assetRepo(ctx, a.in.ID)
			}()
		}
		wg.Wait() // while the rebuild is held
		for _, err := range errs {
			var ue *space.UnavailableError
			if !errors.As(err, &ue) {
				t.Errorf("read during the rebuild: %v", err)
			}
		}
		release()
		a.m.waitAssetHeal(a.in.ID)
		mu.Lock()
		defer mu.Unlock()
		if builds != 1 {
			t.Fatalf("%d rebuilds", builds)
		}
	})
}
