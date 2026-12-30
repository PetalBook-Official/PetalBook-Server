package spaces

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Moving the attachments back from the attachment repository to the server's disk (docs/api.md
// "POST …/remote/assets/move-back"), of a space that had them in its own files first. What a
// failure and a crash leave is in disk_back_test.go.

func (a *assetFixture) waitBack(state string) *MoveView {
	a.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		v, err := a.m.AssetsRemote(ctx, a.h)
		if err == nil && v.Move != nil && v.Move.Direction == MoveBack && v.Move.State == state {
			return v.Move
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("the move back did not reach %s: %+v %+v %v", state, v, v.Move, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// movedInFixture is a space whose attachments were moved into the attachment
// repository, still open.
func movedInFixture(t *testing.T, st *store.Store, mod ...func(*Options)) (*assetFixture, map[string]string) {
	t.Helper()
	a := newAssetFixture(t, st, mod...)
	want := a.uploadBeforeMove()
	a.connectAssets()
	if _, _, err := a.m.StartMove(ctx, a.h, "", ""); err != nil {
		t.Fatal(err)
	}
	a.waitMove(MoveDone)
	return a, want
}

// everyAttachmentIsOnTheDisk checks that each is read from the server's disk, and is in no
// file of the space.
func everyAttachmentIsOnTheDisk(t *testing.T, a *assetFixture, want map[string]string) {
	t.Helper()
	if a.assetsMode() != "disk" {
		t.Fatalf("the attachments are kept in %s", a.assetsMode())
	}
	for rel, data := range want {
		row, err := store.AttachmentAt(ctx, a.st.Q(), a.in.ID, below(rel))
		if err != nil || row.Bytes != int64(len(data)) || row.BlobID != gitstore.BlobID([]byte(data)) {
			t.Fatalf("%s: %+v %v", rel, row, err)
		}
		if body, etag, err := readAsset(t, a.h.Space, rel); err != nil || body != data || etag != row.BlobID {
			t.Fatalf("%s: %v etag %q", rel, err, etag)
		}
		if hasFile(t, a.remote, rel) || exists(filepath.Join(a.root(a.in.ID), filepath.FromSlash(rel))) {
			t.Fatalf("%s is in the space's own files", rel)
		}
	}
}

func TestMovingAttachmentsBackToTheServer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want := movedInFixture(t, st)
		defer a.h.Release()
		// After the move in a repository holding attachments cannot be taken away.
		if err := a.m.DisconnectAssets(ctx, a.h); !errors.Is(err, ErrAssetsConflict) || !strings.Contains(err.Error(), "move-back") {
			t.Fatalf("%v", err)
		}
		// Something uploaded after the move is in the repository too.
		late, err := a.h.Space.PutAsset(space.Author{}, pageB, "late.txt", []byte("LATE"))
		if err != nil {
			t.Fatal(err)
		}
		want[late.Rel] = "LATE"
		aTip := runGit(t, a.aRemote, "rev-parse", "main")
		// Read once so that the cache holds something to drop.
		readAsset(t, a.h.Space, late.Rel)
		if a.m.AssetBytes(a.in.ID) == 0 {
			t.Fatal("nothing is cached")
		}
		v, started, err := a.m.StartMoveBack(ctx, a.h, "", "")
		if err != nil || !started || v.Move == nil || v.Move.Direction != MoveBack || v.Move.Files != 4 {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); err == nil || !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("a second move back while one runs: %v", err)
		}
		mv := a.waitBack(MoveDone)
		if mv.Files != 4 || mv.FilesDone != 4 || mv.BytesDone != mv.Bytes || mv.Bytes == 0 {
			t.Fatalf("%+v", mv)
		}
		everyAttachmentIsOnTheDisk(t, a, want)
		// The repository is untouched.
		if got := runGit(t, a.aRemote, "rev-parse", "main"); got != aTip {
			t.Fatal("the attachment repository was changed")
		}
		if a.m.AssetBytes(a.in.ID) != 0 {
			t.Fatal("the attachment cache of the space was not dropped")
		}
		// New uploads go to the disk.
		as, err := a.h.Space.PutAsset(space.Author{}, pageA, "after.txt", []byte("AFTER"))
		if err != nil || hasFile(t, a.aRemote, pageA+"/"+as.Name) {
			t.Fatalf("%+v %v", as, err)
		}
		want[as.Rel] = "AFTER"
		everyAttachmentIsOnTheDisk(t, a, want)
		if p, err := a.h.Space.Get(pageA); err != nil || p.Body != "version 1\n" {
			t.Fatalf("%v %v", p, err)
		}
		// A second ask has nothing to do, and the repository can be let go now.
		if v, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || started || v.Move == nil || v.Move.State != MoveDone {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		// Still so after a restart: the space opens without the repository.
		a.h.Release()
		a.m.Close()
		m2 := a.open(serving)
		h, err := m2.Open(ctx, a.user, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		a.m, a.h = m2, h
		everyAttachmentIsOnTheDisk(t, a, want)
		if err := a.m.DisconnectAssets(ctx, a.h); err != nil {
			t.Fatalf("disconnecting after the move back: %v", err)
		}
		if _, err := a.m.AssetsRemote(ctx, a.h); !errors.Is(err, ErrNoAssets) {
			t.Fatalf("%v", err)
		}
		everyAttachmentIsOnTheDisk(t, a, want)
	})
}

func TestMovingBackNeedsAnAttachmentRepositoryAndHasNothingToDoWithoutAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); !errors.Is(err, ErrNoAssets) {
			t.Fatalf("%v", err)
		}
		a.connectAssets()
		if v, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || started || v == nil {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		// Nothing has gone to it: it can still be disconnected.
		if err := a.m.DisconnectAssets(ctx, a.h); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMovingBackIsRefusedWhereAdministratorsLockAttachmentsToARepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, want := movedInFixture(t, st)
		defer a.h.Release()
		a.m.SetAssetsPolicy(func(context.Context, string) (AssetsPolicy, error) {
			return AssetsPolicy{Default: "repository", Allowed: []string{"repository"}, Locked: true}, nil
		})
		if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); !errors.Is(err, ErrAssetsLocked) {
			t.Fatalf("%v", err)
		}
		row, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets)
		if err != nil || row.Used != store.AssetsMoved || a.m.moveRunning(a.in.ID) {
			t.Fatalf("the refused ask changed something: %+v %v", row, err)
		}
		// Where they may choose, it goes through.
		a.m.SetAssetsPolicy(func(context.Context, string) (AssetsPolicy, error) { return defaultAssetsPolicy, nil })
		if _, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitBack(MoveDone)
		everyAttachmentIsOnTheDisk(t, a, want)
	})
}

// A file larger than the memory a move may take is never held whole: it comes
// through the server's disk.
func TestAMoveBackOfALargeAttachmentIsNotHeldInMemory(t *testing.T) {
	// Not parallel: it counts the bytes the whole process allocates.
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		const size = 32 << 20
		as, err := a.h.Space.PutAssetFrom(space.Author{}, pageA, "big.bin", &patternBody{left: size}, 0, nil)
		if err != nil || !hasFile(t, a.aRemote, pageA+"/"+as.Name) {
			t.Fatalf("%+v %v", as, err)
		}
		want, _ := io.ReadAll(&patternBody{left: size})
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		if _, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitBack(MoveDone)
		runtime.ReadMemStats(&after)
		if grown := after.TotalAlloc - before.TotalAlloc; grown > size/2 {
			t.Errorf("moving back a %d MiB attachment allocated %d MiB", size>>20, grown>>20)
		}
		body, etag, err := readAsset(t, a.h.Space, as.Rel)
		if err != nil || !bytes.Equal([]byte(body), want) || etag == "" {
			t.Fatalf("%v etag %q", err, etag)
		}
	})
}
