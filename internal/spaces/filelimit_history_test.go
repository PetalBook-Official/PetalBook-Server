package spaces

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Where the whole history of a space is to be pushed, files that are only in old versions
// are looked at too (Core's docs/api.md, "Files that are too large").

// smallFileLimit makes every platform take no file over n bytes.
func smallFileLimit(t *testing.T, n int64) {
	t.Helper()
	old := platformFileLimit
	platformFileLimit = func(string, string) int64 { return n }
	t.Cleanup(func() { platformFileLimit = old })
}

// removedBigFile commits a file of 6000 bytes in the space's assets/ and removes it again.
func removedBigFile(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "assets", "AAAA000001")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "film.mp4"), []byte(strings.Repeat("f", 6000)), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "-f", "assets/AAAA000001/film.mp4")
	runGit(t, root, "commit", "-q", "-m", "add")
	runGit(t, root, "rm", "-q", "assets/AAAA000001/film.mp4")
	runGit(t, root, "commit", "-q", "-m", "remove")
}

func wantInHistory(t *testing.T, err error) {
	t.Helper()
	var big *AttachmentsTooLargeError
	if !errors.As(err, &big) || big.Count != 1 || len(big.Files) != 1 || big.Files[0] != (TooLargeFile{Path: "assets/AAAA000001/film.mp4", Bytes: 6000, InHistory: true}) {
		t.Fatalf("%v %+v", err, big)
	}
}

func TestAFileInOldVersionsIsNamedBeforeAConnection(t *testing.T) {
	smallFileLimit(t, 4000)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.space("Notes")
		removedBigFile(t, f.root(in.ID))
		remote := bare(t)
		_, err := f.m.Connect(ctx, h, fileTokenReq(remote))
		wantInHistory(t, err)
		emptyRepo(t, remote)
		if r, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent); err == nil && r.Connected() {
			t.Fatalf("connected: %+v", r)
		}
	})
}

func TestAFileInOldVersionsIsNamedBeforeAMove(t *testing.T) {
	smallFileLimit(t, 4000)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newMoveEnv(t, st, "")
		runJobs(e.m, st)
		noCooldown(t, st)
		in, err := e.m.Create(ctx, e.user.ID, "Bare")
		if err != nil {
			t.Fatal(err)
		}
		root, _ := e.m.paths(in.ID)
		removedBigFile(t, root)
		_, err = e.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeTenant, By: e.user.ID})
		wantInHistory(t, err)
		// A move made as part of another job finds it too, before a repository is made.
		wantInHistory(t, e.m.RunMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeTenant, By: e.user.ID}, "J1", nil))
		if _, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a repository was made: %v", err)
		}
	})
}

func TestAFileInTheSpaceIsNamedBeforeItGoesToTheRepository(t *testing.T) {
	smallFileLimit(t, 100_000)
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in, h := f.connected("Notes", bare(t))
		if _, err := f.m.ConnectAssets(ctx, h, fileTokenReq(bare(t))); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(f.root(in.ID), "assets", "AAAA000001")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "film.mp4"), []byte(strings.Repeat("f", 6000)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, f.root(in.ID), "add", "-f", "assets/AAAA000001/film.mp4")
		runGit(t, f.root(in.ID), "commit", "-q", "-m", "add")
		platformFileLimit = func(string, string) int64 { return 4000 }
		_, _, err := f.m.StartMove(ctx, h, f.user.ID, "kazuha")
		var big *AttachmentsTooLargeError
		if !errors.As(err, &big) || big.Count != 1 || big.Files[0].Path != "assets/AAAA000001/film.mp4" || big.Files[0].InHistory {
			t.Fatalf("%v %+v", err, big)
		}
		platformFileLimit = func(string, string) int64 { return 100_000 }
	})
}
