package spaces

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A move is on the disk before what it replaces is removed: when a folder
// cannot be flushed, the old copy stays.

// folders is the flush of folders, which fails for those named in broken.
type folders struct {
	mu     sync.Mutex
	broken map[string]bool
	synced []string
}

func (f *folders) on(o *Options) { o.SyncDir = f.sync }

func (f *folders) sync(dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken[dir] {
		return &os.PathError{Op: "sync", Path: dir, Err: syscall.EIO}
	}
	f.synced = append(f.synced, dir)
	return syncDir(dir)
}

func (f *folders) fail(dirs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = map[string]bool{}
	for _, d := range dirs {
		f.broken[d] = true
	}
}

func (f *folders) has(dir string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.synced {
		if d == dir {
			return true
		}
	}
	return false
}

func entries(dir string) int {
	ents, _ := os.ReadDir(dir)
	return len(ents)
}

func TestAnEvictedCloneStaysUntilItsMoveIsOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var disk folders
		f := remoteManager(t, st, disk.on)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		disk.fail(filepath.Dir(root))
		if err := f.m.Evict(ctx, in.ID, EvictOptions{AdminRequest: true}); err != nil {
			t.Fatal(err)
		}
		if exists(root) || cacheOf(t, st, in.ID) != store.CacheEvicted || entries(f.m.evictDir()) != 1 {
			t.Fatalf("in place: %v, cache %q, %d clones set aside", exists(root), cacheOf(t, st, in.ID), entries(f.m.evictDir()))
		}
		// A start that cannot flush it either leaves it; one that can removes it.
		f.m.Close()
		f.m = f.open(serving, disk.on)
		if entries(f.m.evictDir()) != 1 {
			t.Fatal("a start removed the clone, and its move is not on the disk")
		}
		f.m.Close()
		disk.fail()
		f.m = f.open(serving, disk.on)
		if entries(f.m.evictDir()) != 0 {
			t.Fatal("the clone set aside is still there")
		}
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
	})
}

func TestALostTreeIsOnTheDiskAsideBeforeTheSpaceIsFetchedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var disk folders
		f := remoteManager(t, st, disk.on)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, disk.on)
		again := func() error {
			f.m.allowRestores(in.ID) // no wait after the failure before
			h, err := f.m.Open(ctx, f.user, in.ID)
			if err == nil {
				h.Release()
			}
			return err
		}
		// The folder it goes to has no place on the disk: it is not moved.
		disk.fail(f.m.opt.DataDir)
		if again() == nil || !exists(filepath.Join(root, "Mine.md")) {
			t.Fatal("moved to a folder that is not on the disk")
		}
		// The move is not on the disk: no clone takes its place, also when tried again.
		disk.fail(filepath.Dir(root))
		for range 2 {
			if again() == nil || exists(root) || len(f.asides(in.ID)) != 1 {
				t.Fatalf("in place: %v, set aside: %v", exists(root), f.asides(in.ID))
			}
		}
		disk.fail()
		if err := again(); err != nil {
			t.Fatal(err)
		}
		if len(f.asides(in.ID)) != 0 || len(keptRefs(t, root)) != 1 {
			t.Fatalf("set aside: %v, refs %v", f.asides(in.ID), keptRefs(t, root))
		}
	})
}

func TestACopyAcrossFilesystemsKeepsItsSourceUntilItIsOnTheDisk(t *testing.T) {
	t.Parallel()
	for _, broken := range []string{"bin/dst.partial/sub", "bin/dst.partial", "bin", "live"} {
		t.Run(broken, func(t *testing.T) {
			t.Parallel()
			var disk folders
			dir := t.TempDir()
			m := &Manager{opt: Options{SyncDir: disk.sync, Rename: func(o, n string) error {
				return &os.LinkError{Op: "rename", Old: o, New: n, Err: syscall.EXDEV}
			}}}
			src, dst := filepath.Join(dir, "live", "src"), filepath.Join(dir, "bin", "dst")
			for _, d := range []string{filepath.Join(src, "sub"), filepath.Dir(dst)} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(src, "sub", "f"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			disk.fail(filepath.Join(dir, broken))
			if err := m.moveDir(src, dst); err == nil {
				t.Fatal("the move was answered as done")
			}
			if !exists(filepath.Join(src, "sub", "f")) && !exists(filepath.Join(src+movedSuffix, "sub", "f")) {
				t.Fatal("the source is gone")
			}
			disk.fail()
			if exists(src) {
				if err := errors.Join(m.removeLeftovers(src, dst), os.RemoveAll(dst), m.moveDir(src, dst)); err != nil {
					t.Fatal(err)
				}
			}
			if !exists(filepath.Join(dst, "sub", "f")) {
				t.Fatal("the copy is not whole")
			}
		})
	}
}

// The new clone of an attachment repository is on the disk before it takes the
// place of the old one, which stays when that fails.
func TestAnAttachmentRepositoryIsOnTheDiskBeforeItReplacesTheOldOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
		if err != nil {
			t.Fatal(err)
		}
		dir := a.m.assetsDir(a.in.ID)
		var disk folders
		var files flushed
		disk.on(&a.m.opt)
		files.on(t, &a.m.opt, false)
		mark := filepath.Join(dir, ".git", "the-old-one")
		if err := os.WriteFile(mark, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for name, broken := range map[string]func(){
			"its files": func() { files.err = errors.New("the disk is broken") },
			"its place": func() { files.err = nil; disk.fail(filepath.Dir(dir)) },
		} {
			broken()
			if _, err := a.m.ConnectAssets(ctx, a.h, fileTokenReq(a.aRemote)); err == nil {
				t.Fatalf("%s could not be flushed, and it replaced the old one", name)
			}
			disk.fail()
			if body, _, err := readAsset(t, a.h.Space, first.Rel); err != nil || body != "FIRST" || !exists(mark) {
				t.Fatalf("%s: %q %v, the old one in place: %v", name, body, err, exists(mark))
			}
		}
		files.err = nil
		a.m.testHook = func(point string) {
			if point != "assets-swap-row" {
				return
			}
			if miss, n := files.missing(t, dir); len(miss) > 0 || n < 5 {
				t.Errorf("in place, and not on the disk (of %d files): %s", n, strings.Join(miss, ", "))
			}
			if !disk.has(filepath.Dir(dir)) {
				t.Error("in place, and its place is not on the disk")
			}
		}
		if _, err := a.m.ConnectAssets(ctx, a.h, fileTokenReq(a.aRemote)); err != nil {
			t.Fatal(err)
		}
		if exists(mark) {
			t.Fatal("the old one is still in place")
		}
	})
}

// The same for a space moved to another storage place, whose row names the new
// repository already: a clone that cannot be flushed is not put in place, and
// one is made again from the remote.
func TestTheAttachmentsOfAMovedSpaceAreOnTheDiskBeforeTheyAreInPlace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
		if err != nil {
			t.Fatal(err)
		}
		row, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets)
		if err != nil {
			t.Fatal(err)
		}
		dir := a.m.assetsDir(a.in.ID)
		trial, mark := dir+".move", filepath.Join(dir, ".git", "the-new-one")
		var disk folders
		var files flushed
		disk.on(&a.m.opt)
		files.on(t, &a.m.opt, false)
		for _, broken := range []error{errors.New("the disk is broken"), nil} {
			repo, err := a.m.openTrialAssets(ctx, a.in.ID, trial, row)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(trial, ".git", "the-new-one"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			files.err = broken
			a.m.installAssets(ctx, a.in.ID, trial, a.h.Space, repo)
			if exists(mark) != (broken == nil) {
				t.Fatalf("flush: %v, the new one in place: %v", broken, exists(mark))
			}
			if _, ok := files.held[".git/the-new-one"]; !ok || (broken == nil && !disk.has(filepath.Dir(dir))) {
				t.Fatal("in place, and not on the disk")
			}
			a.m.refreshAssets(a.in.ID, a.h.Space)
			if body, _, err := readAsset(t, a.h.Space, first.Rel); err != nil || body != "FIRST" {
				t.Fatalf("%q %v", body, err)
			}
			os.RemoveAll(trial)
		}
	})
}

// The recycle bin, on one filesystem and across two: whatever folder cannot be
// flushed, the space is whole in one of its places throughout, what a power cut
// would bring back is never a partial copy taken for a whole one, and the next
// look finishes the move once the disk works.
func TestTheRecycleBinLosesNothingWhenAFolderCannotBeFlushed(t *testing.T) {
	t.Parallel()
	for _, across := range []bool{false, true} {
		for _, restore := range []bool{false, true} {
			for _, broken := range []string{"live", "bin"} {
				name := map[bool]string{false: "rename", true: "copy"}[across] + map[bool]string{false: " to the bin, ", true: " back, "}[restore] + broken
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					storetest.Each(t, func(t *testing.T, st *store.Store) { recycleOnABrokenDisk(t, st, across, restore, broken) })
				})
			}
		}
	}
}

func recycleOnABrokenDisk(t *testing.T, st *store.Store, across, restore bool, broken string) {
	f := newRbFix(t, st)
	info := f.fullSpace("olive", "edith", "mia")
	root, _ := f.m.paths(info.ID)
	want := entriesUnder(t, root)
	if across {
		f.mu.Lock()
		f.rename = func(o, n string) error {
			return &os.LinkError{Op: "rename", Old: o, New: n, Err: syscall.EXDEV}
		}
		f.mu.Unlock()
	}
	recycle := func() error {
		_, err := f.m.RecycleSpace(ctx, store.AllTenants(), info.ID, RecycleOptions{})
		return err
	}
	if restore {
		if err := recycle(); err != nil {
			t.Fatal(err)
		}
	}
	// The bin's folder of the item is known once the item is.
	at := filepath.Dir(root)
	fail := func() {
		if broken == "bin" {
			at = f.m.RecycleDir(f.itemOfSpace(info.ID).ID)
		}
		f.disk.fail(at)
	}
	if restore {
		fail()
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), f.itemOfSpace(info.ID).ID, ""); err == nil {
			t.Fatal("restored, and it is not on the disk")
		}
	} else {
		if broken == "bin" {
			f.mu.Lock()
			f.pause = func(step string) {
				if step == "recycle:rows" {
					fail()
				}
			}
			f.mu.Unlock()
		} else {
			fail()
		}
		recycle() // the item is made; its move is not finished
	}
	item := f.itemOfSpace(info.ID)
	bin := filepath.Join(f.m.RecycleDir(item.ID), "space")
	whole := func(when string) {
		t.Helper()
		// A source being deleted has its own name (.moved); under the two real
		// names there is a whole copy or none, and at least one.
		n := 0
		for _, p := range []string{root, bin} {
			if !exists(p) {
				continue
			}
			n++
			if got := entriesUnder(t, p); got != want {
				t.Fatalf("%s: %s has %d entries of %d", when, p, got, want)
			}
		}
		if n == 0 {
			t.Fatalf("%s: the space is gone", when)
		}
		// A copy whose folder is not on the disk is not the only one left.
		if across && f.item(item.ID).State != store.RecycleReady {
			other := map[string]string{"live": bin, "bin": root}[broken]
			if !exists(other) && !exists(other+movedSuffix) {
				t.Fatalf("%s: only the copy that is not on the disk is left", when)
			}
		}
	}
	whole("after the failure")
	f.m.FinishRecycle(ctx)
	whole("after a look with the disk still broken")
	// The source of a copy, set aside under a name that is not on the disk, is
	// not deleted: a power cut could bring a part of it back under the real one.
	if source := map[bool]string{false: root, true: bin}[restore]; across && restore == (broken == "bin") && !exists(source+movedSuffix) {
		t.Fatal("the source set aside is deleted, and its name is not on the disk")
	}
	if it := f.item(item.ID); it.State == store.RecycleReady {
		t.Fatal("the item is at rest, and its move is not on the disk")
	}
	f.disk.fail()
	f.mu.Lock()
	f.pause = nil
	f.mu.Unlock()
	if err := f.m.FinishRecycle(ctx); err != nil {
		t.Fatal(err)
	}
	it := f.item(item.ID)
	if it.State != store.RecycleReady || len(f.m.Problems(it)) != 0 || exists(root) {
		t.Fatalf("%+v %v, live: %v", it, f.m.Problems(it), exists(root))
	}
	if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := entriesUnder(t, root); got != want {
		t.Fatalf("restored with %d entries of %d", got, want)
	}
}

func entriesUnder(t *testing.T, dir string) (n int) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(string, fs.DirEntry, error) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

// A look that listed an item before somebody finished with it leaves alone the
// space that was restored meanwhile.
func TestALookDoesNotUndoARestoreMadeSinceItLooked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRbFix(t, st)
		info := f.fullSpace("olive", "edith", "mia")
		root, _ := f.m.paths(info.ID)
		made, err := f.m.RecycleSpace(ctx, store.AllTenants(), info.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f.disk.fail(f.m.RecycleDir(made.ID))
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), made.ID, ""); err == nil {
			t.Fatal("restored, and it is not on the disk")
		}
		seen := *f.item(made.ID)
		if seen.State != store.RecycleRestoring {
			t.Fatalf("the item is %q", seen.State)
		}
		f.disk.fail()
		if err := f.m.FinishRecycle(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), made.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.m.finishUndo(ctx, &seen)
		if !exists(root) || exists(f.m.RecycleDir(made.ID)) {
			t.Fatalf("live: %v, in the bin: %v", exists(root), exists(f.m.RecycleDir(made.ID)))
		}
	})
}

// A data directory that came back from a backup without its cache folder.
func TestARestoreFromTheBinWithoutTheCacheFolder(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newRbFix(t, st)
		info := f.fullSpace("olive", "edith", "mia")
		root, state := f.m.paths(info.ID)
		made, err := f.m.RecycleSpace(ctx, store.AllTenants(), info.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Dir(state)); err != nil {
			t.Fatal(err)
		}
		f.crashAt("restore:marked") // held, with nothing moved
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), made.ID, ""); err == nil {
			t.Fatal("no crash")
		}
		f.crashAt("")
		if err := f.m.FinishRecycle(ctx); err != nil {
			t.Fatal(err)
		}
		if it := f.item(made.ID); it.State != store.RecycleReady {
			t.Fatalf("the item stays %q", it.State)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), made.ID, ""); err != nil {
			t.Fatal(err)
		}
		if !exists(root) || !exists(state) {
			t.Fatalf("the space is there: %v, its index: %v", exists(root), exists(state))
		}
	})
}
