package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// An emptied pack of an earlier fetch passes fsck, as what it held counts as
// promised by the remote; the tree of the tip cannot be listed.
func TestAnEmptiedOlderPackIsFoundAndTheCloneMadeAgain(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.h.Space.PutAsset(space.Author{}, pageB, "second.png", []byte("SECOND")); err != nil {
			t.Fatal(err)
		}
		a.m.AssetCache().DropSpace(a.in.ID)
		dir := a.m.assetsDir(a.in.ID)
		a.h.Release()
		a.m.Close()
		packs, _ := filepath.Glob(filepath.Join(dir, ".git", "objects", "pack", "*.pack"))
		if len(packs) < 2 {
			t.Fatalf("%d packs", len(packs))
		}
		mtime := func(p string) time.Time {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			return fi.ModTime()
		}
		sort.Slice(packs, func(i, j int) bool { return mtime(packs[i]).Before(mtime(packs[j])) })
		empty(t, dir, "objects/pack/"+filepath.Base(packs[0]))
		b := reopen(t, a)
		h, err := b.m.Open(ctx, b.user, b.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		b.m.waitAssetHeal(b.in.ID)
		if body, _, err := readAsset(t, h.Space, first.Rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

// A look that its caller or the repository's closing cut short found nothing
// out, and is not recorded as if it had.
func TestALookCutShortIsNotNotedAsClean(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		noted := func() bool {
			a.m.as.mu.Lock()
			defer a.m.as.mu.Unlock()
			return !a.m.healOf(a.in.ID).cleanUntil.IsZero()
		}
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		a.m.testHook = func(point string) {
			if point == "assets-look" {
				cancel()
			}
		}
		a.m.assetOpenFailed(cctx, a.in.ID, errors.New("git ls-tree failed"))
		if noted() {
			t.Error("the caller left")
		}
		r, _, err := a.m.assetRepo(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		a.m.testHook = func(point string) {
			if point == "assets-look" {
				r.CloseWait()
			}
		}
		a.m.healAssets(a.in.ID)
		a.m.waitAssetHeal(a.in.ID)
		if noted() {
			t.Error("the repository was closed")
		}
	})
}

// A space whose repository cannot be opened for the moment keeps nothing in its
// own assets/ instead.
func TestARepositoryThatDoesNotOpenKeepsUploadsOutOfTheSpace(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		var config string
		a, h, rel := restartWithAttachment(t, st, func(dir string) {
			config = filepath.Join(dir, ".git", "config")
			if err := os.Chmod(config, 0); err != nil {
				t.Fatal(err)
			}
		}, nil)
		a.m.waitAssetHeal(a.in.ID)
		if _, err := h.Space.PutAsset(space.Author{}, pageA, "next.png", []byte("NEXT")); !isUnavailable(err) {
			t.Errorf("upload: %v", err)
		}
		if exists(filepath.Join(a.root(a.in.ID), "assets")) {
			t.Fatal("an upload stayed in the space")
		}
		os.Chmod(config, 0o644)
		a.clk.Advance(2 * time.Hour)
		// The first request starts the look that opens it again.
		readAsset(t, h.Space, rel)
		a.m.waitAssetHeal(a.in.ID)
		if body, _, err := readAsset(t, h.Space, rel); err != nil || body != "FIRST" {
			t.Fatalf("%q %v", body, err)
		}
	})
}

// A public reader does not open the space: the read that finds the table not
// known has it refreshed.
func TestAPublicReadOfAnUnknownTableRefreshesIt(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
		if err != nil {
			t.Fatal(err)
		}
		a.m.AssetCache().DropSpace(a.in.ID)
		dir := a.m.assetsDir(a.in.ID)
		a.h.Release()
		a.m.Close()
		empty(t, dir, "refs/remotes/origin/main")
		b := reopen(t, a)
		refreshed := make(chan struct{}, 8)
		b.m.testHook = func(point string) {
			if point == "assets-public-refreshed" {
				refreshed <- struct{}{}
			}
		}
		read := func() error {
			f, _, _, err := b.m.OpenPublicAsset(ctx, b.in.ID, first.Rel)
			if err == nil {
				f.Close()
			}
			return err
		}
		if err := read(); !isUnavailable(err) {
			t.Fatalf("first read: %v", err)
		}
		select {
		case <-refreshed:
		case <-time.After(20 * time.Second):
			t.Fatal("nothing refreshes it")
		}
		b.m.waitAssetHeal(b.in.ID)
		if err := read(); err != nil {
			t.Fatal(err)
		}
	})
}

// What nobody recognises is waited for, not left out.
func TestAnUnrecognisedTroubleIsWaitedFor(t *testing.T) {
	for _, text := range []string{"Too many open files", "Disk quota exceeded", "Out of memory, malloc failed", "something new"} {
		err := &space.NotCachedError{Err: &gitstore.GitError{Sub: "init", Stderr: "fatal: " + text, Err: errors.New("exit status 128")}}
		if got := AssetPushReason(err); got != "" {
			t.Errorf("%s: %q", text, got)
		}
	}
}
