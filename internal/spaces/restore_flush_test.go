package spaces

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What a restore wrote is on the disk before it is in place, and that it is in
// place is on the disk before the trees set aside go.

// flushed records what each file held when it was put on the disk.
type flushed struct {
	mu   sync.Mutex
	held map[string]string
	err  error // the answer to every flush
}

// syncFS is the flush of a whole file system, of which it looks at the
// directory it was given.
func (f *flushed) syncFS(d *os.File) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = map[string]string{}
	return errors.Join(f.err, filepath.WalkDir(d.Name(), func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return f.hold(d.Name(), p)
	}))
}

// watch is told of each file flushed by itself.
func (f *flushed) watch(t *testing.T, dir string) {
	f.held = map[string]string{}
	t.Cleanup(gitstore.WatchFlush(dir, func(name string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		return errors.Join(f.err, f.hold(dir, name))
	}))
}

func (f *flushed) hold(dir, name string) error {
	rel, err := filepath.Rel(dir, name)
	b, _ := os.ReadFile(name) // nothing for a folder
	f.held[rel] = string(b)
	return err
}

// on has a manager flush by way of f: the file system, or each file.
func (f *flushed) on(t *testing.T, o *Options, files bool) {
	o.SyncFS = f.syncFS
	if files {
		o.SyncFS = func(d *os.File) error {
			f.watch(t, d.Name())
			return errors.ErrUnsupported
		}
	}
}

func eachFlush(t *testing.T, fn func(t *testing.T, st *store.Store, files bool)) {
	for _, files := range []bool{false, true} {
		t.Run(map[bool]string{false: "filesystem", true: "files"}[files], func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) { fn(t, st, files) })
		})
	}
}

// missing lists the files under root, and the folders with a file in them, that
// are not on the disk as they are now.
func (f *flushed) missing(t *testing.T, root string) (out []string, files int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if held, ok := f.held[rel]; !ok || held != string(b) {
			out = append(out, rel)
		}
		for dir := filepath.Dir(rel); !seen[dir]; dir = filepath.Dir(dir) {
			seen[dir] = true
			if _, ok := f.held[dir]; !ok {
				out = append(out, dir+"/")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out, files
}

func TestARestoreIsOnTheDiskBeforeItIsInPlace(t *testing.T) {
	t.Parallel()
	for _, lost := range []bool{false, true} { // an evicted space, and one whose repository is gone
		t.Run(map[bool]string{false: "evicted", true: "lost"}[lost], func(t *testing.T) {
			eachFlush(t, func(t *testing.T, st *store.Store, files bool) {
				var f *rm
				var disk flushed
				var root string
				placed := false
				hook := func(o *Options) {
					disk.on(t, o, files)
					o.EvictHook = func(step string) error {
						if step == "refetch:placed" {
							placed = true
							if miss, n := disk.missing(t, root); len(miss) > 0 || n < 5 {
								t.Errorf("in place, and not on the disk (of %d files): %s", n, strings.Join(miss, ", "))
							}
						}
						return nil
					}
				}
				f = remoteManager(t, st, hook)
				remote := filterBare(t)
				seedRemote(t, remote, 2)
				var in Info
				in, root = f.evictable(remote)
				if lost {
					f.lose(root, mineAndChanged, hook)
				} else if err := f.m.Evict(ctx, in.ID, EvictOptions{AdminRequest: true}); err != nil {
					t.Fatal(err)
				}
				h, err := f.m.Open(ctx, f.user, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
				if !placed {
					t.Fatal("nothing was restored")
				}
			})
		})
	}
}

func TestARestoreThatCannotBeFlushedIsNotPutInPlace(t *testing.T) {
	t.Parallel()
	eachFlush(t, func(t *testing.T, st *store.Store, files bool) {
		disk := flushed{err: errors.New("the disk is broken")}
		hook := func(o *Options) { disk.on(t, o, files) }
		f := remoteManager(t, st, hook)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, hook)
		if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
			t.Fatal("the space opened")
		}
		if exists(root) || len(f.asides(in.ID)) != 1 {
			t.Fatalf("in place: %v, set aside: %v", exists(root), f.asides(in.ID))
		}
	})
}

// The folder of the spaces cannot be flushed: the clone is in place, and what
// was set aside stays until a start that can.
func TestATreeSetAsideStaysUntilTheRestoreIsInPlaceOnTheDisk(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("a folder cannot be made unreadable to root")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var spaces string
		hook := func(o *Options) {
			o.EvictHook = func(step string) error {
				if step == "restore:closed" {
					return os.Chmod(spaces, 0o300)
				}
				return nil
			}
		}
		f := remoteManager(t, st, hook)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		spaces = filepath.Dir(root)
		t.Cleanup(func() { os.Chmod(spaces, 0o755) })
		f.lose(root, mineAndChanged, hook)
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		if !exists(root) || len(f.asides(in.ID)) != 1 {
			t.Fatalf("in place: %v, set aside: %v", exists(root), f.asides(in.ID))
		}
		f.m.Close()
		os.Chmod(spaces, 0o755)
		f.m = f.open(serving)
		if len(f.asides(in.ID)) != 0 || len(keptRefs(t, root)) != 1 || refetchRows(t, st) != 1 {
			t.Fatalf("set aside: %v, refs %v, %d audit rows", f.asides(in.ID), keptRefs(t, root), refetchRows(t, st))
		}
	})
}

// A start that finishes a re-fetch keeps the tree again, and removes it only
// when what it kept is on the disk.
func TestAStartFlushesWhatItKeptBeforeItRemovesATree(t *testing.T) {
	t.Parallel()
	eachFlush(t, func(t *testing.T, st *store.Store, files bool) {
		crash := "refetch:placed"
		hook := func(o *Options) {
			o.EvictHook = func(step string) error {
				if step == crash {
					return errors.New("crash at " + step)
				}
				return nil
			}
		}
		f := remoteManager(t, st, hook)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, root := f.evictable(remote)
		f.lose(root, mineAndChanged, hook)
		if _, err := f.m.Open(ctx, f.user, in.ID); err == nil {
			t.Fatal("no crash")
		}
		f.m.Close()
		runGit(t, root, "update-ref", "-d", keptRefs(t, root)[0])
		disk := flushed{err: errors.New("the disk is broken")}
		flush := func(o *Options) { disk.on(t, o, files) }
		f.m = f.open(serving, flush)
		if len(f.asides(in.ID)) != 1 {
			t.Fatal("a tree was removed, and what was kept of it is not on the disk")
		}
		f.m.Close()
		disk.err = nil
		f.m = f.open(serving, flush)
		if len(f.asides(in.ID)) != 0 || len(keptRefs(t, root)) != 1 {
			t.Fatalf("set aside: %v, refs %v", f.asides(in.ID), keptRefs(t, root))
		}
		miss, _ := disk.missing(t, root)
		for _, p := range miss {
			if strings.HasPrefix(p, ".git/") {
				t.Errorf("not on the disk: %s", p)
			}
		}
	})
}

// A start that finishes many re-fetches holds one directory open at a time.
func TestAStartHoldsOneSpaceOpenAtATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		crash := "refetch:placed"
		hook := func(o *Options) {
			o.EvictHook = func(step string) error {
				if step == crash {
					return errors.New("crash at " + step)
				}
				return nil
			}
		}
		f := remoteManager(t, st, hook)
		var ids []string
		for _, name := range []string{"One", "Two"} {
			remote := filterBare(t)
			seedRemote(t, remote, 1)
			in, h := f.connected(name, remote)
			h.Release()
			ids = append(ids, in.ID)
		}
		f.m.Close()
		for _, id := range ids {
			os.RemoveAll(filepath.Join(f.root(id), ".git"))
		}
		f.m = f.open(serving, hook)
		for _, id := range ids {
			if _, err := f.m.Open(ctx, f.user, id); err == nil {
				t.Fatal("no crash")
			}
		}
		f.m.Close()
		var dirs []*os.File
		f.m = f.open(serving, func(o *Options) {
			o.SyncFS = func(d *os.File) error {
				for _, before := range dirs {
					if _, err := before.Stat(); !errors.Is(err, os.ErrClosed) {
						t.Errorf("%s is still open", before.Name())
					}
				}
				dirs = append(dirs, d)
				return nil
			}
		})
		if len(dirs) != 2 {
			t.Fatalf("%d spaces were finished", len(dirs))
		}
	})
}
