package spaces

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

// A repository that does not open is soon tried again, however long the looks
// at the healthy clone had come to wait.
func TestARepositoryThatDoesNotOpenIsSoonTriedAgain(t *testing.T) {
	for _, after := range []bool{false, true} {
		t.Run(map[bool]string{false: "within the hour of the last look", true: "after it"}[after], func(t *testing.T) {
			eachStore(t, func(t *testing.T, st *store.Store) {
				a := newAssetFixture(t, st)
				a.connectAssets()
				look := func() {
					a.m.healAssets(a.in.ID)
					a.m.waitAssetHeal(a.in.ID)
				}
				for range 8 {
					look()
					a.clk.Advance(2 * time.Hour)
				}
				look() // the next waits an hour
				l := a.m.assetOpenLock(a.in.ID)
				l.Lock()
				a.m.forgetAssetRepo(a.in.ID)
				l.Unlock()
				config := filepath.Join(a.m.assetsDir(a.in.ID), ".git", "config")
				if err := os.Chmod(config, 0); err != nil {
					t.Fatal(err)
				}
				if after {
					a.clk.Advance(2 * time.Hour)
				}
				if _, _, err := a.m.assetRepo(ctx, a.in.ID); err == nil {
					t.Fatal("it opened")
				}
				if err := os.Chmod(config, 0o644); err != nil {
					t.Fatal(err)
				}
				a.clk.Advance(2 * healRetry)
				look() // what a request that finds none open starts
				a.m.as.mu.Lock()
				open := a.m.as.repos[a.in.ID] != nil
				a.m.as.mu.Unlock()
				if !open {
					t.Fatal("still waiting")
				}
			})
		})
	}
}

// In the hour after a rebuild, opens that keep failing do not put the next look
// for damage off again and again.
func TestFailedOpensDoNotPutTheNextLookOff(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		now := a.clk.Now()
		a.m.as.mu.Lock()
		h := a.m.healOf(a.in.ID)
		h.builtUntil, h.notBefore = now.Add(healAgain), now.Add(healAgain)
		a.m.as.mu.Unlock()
		looks := 0
		a.m.testHook = func(point string) {
			if point == "assets-look" {
				looks++
			}
		}
		for range 10 {
			a.m.assetOpenFailed(ctx, a.in.ID, errors.New("cannot open"))
			a.clk.Advance(30 * time.Second)
		}
		if looks < 3 {
			t.Fatalf("%d looks in five minutes", looks)
		}
	})
}

// The size of an attachment that is not at hand is said to be unknown, not zero.
func TestTheSizeOfAnAttachmentNotInTheCacheIsNotZero(t *testing.T) {
	eachStore(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		up, err := a.h.Space.PutAsset(space.Author{}, pageA, "one.txt", []byte("ONE"))
		if err != nil {
			t.Fatal(err)
		}
		a.m.AssetCache().DropSpace(a.in.ID)
		// A table read again from the repository has no sizes.
		a.h.Release()
		a.m.Close()
		b := reopen(t, a)
		h, err := b.m.Open(ctx, b.user, b.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		blob, size, ok := b.m.PublicAssetID(ctx, b.in.ID, up.Rel)
		if !ok || blob == "" || size != -1 {
			t.Fatal(blob, size, ok)
		}
	})
}
