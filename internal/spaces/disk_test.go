package spaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments on the server's disk (Core's docs/api.md, "Attachments on the server's
// disk"). A stop after each step is disk_kill_test.go.

func onDisk(o *Options) {
	o.NewSpacesOnDisk = true
	o.BucketRetry = func(int) time.Duration { return time.Second }
}

type diskFixture struct {
	*rm
	in   Info
	h    *Handle
	page string
}

func newDiskFixture(t *testing.T, st *store.Store, mod ...func(*Options)) *diskFixture {
	t.Helper()
	// The engine lists what was removed by the real clock. No sweeper runs by itself: one
	// that is late would take what a test has just made due.
	f := &diskFixture{rm: remoteManagerAt(t, st, time.Now().Truncate(time.Millisecond), append([]func(*Options){onDisk}, mod...)...)}
	f.in, f.h = f.space("Notes")
	t.Cleanup(func() { f.h.Release() })
	f.page = f.newPage(f.h.Space)
	return f
}

func (f *diskFixture) newPage(sp *space.Space) string {
	f.t.Helper()
	p, err := sp.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A page"}}, Body: "Text.\n"})
	if err != nil {
		f.t.Fatal(err)
	}
	return p.ID
}

func (f *diskFixture) put(name, data string) string {
	f.t.Helper()
	as, err := f.h.Space.PutAsset(space.Author{}, f.page, name, []byte(data))
	if err != nil {
		f.t.Fatal(err)
	}
	return as.Rel
}

func (f *diskFixture) backend() diskBackend {
	f.t.Helper()
	b, err := f.m.diskBackendOf(ctx, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *diskFixture) reads(rel, data string) {
	f.t.Helper()
	if body, tag, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data || tag != gitstore.BlobID([]byte(data)) {
		f.t.Fatalf("%s reads %q %q %v, not %q", rel, body, tag, err, data)
	}
}

func (f *diskFixture) remove(rels ...string) {
	f.t.Helper()
	for i, r := range rels {
		rels[i] = below(r)
	}
	if commit, err := f.backend().Remove(ctx, rels, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{}); err != nil || commit != "" {
		f.t.Fatal(commit, err)
	}
}

func (f *diskFixture) restore(rel string) error {
	_, err := f.backend().Restore(ctx, []space.AssetRestore{{Rel: below(rel)}}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{})
	return err
}

// fileOf is the file of an attachment that is live.
func (f *diskFixture) fileOf(rel string) string {
	f.t.Helper()
	a, err := store.AttachmentAt(ctx, f.st.Q(), f.in.ID, below(rel))
	if err != nil {
		f.t.Fatalf("%s: %v", rel, err)
	}
	return filepath.Join(f.dir, "attachments", f.in.ID, a.Object)
}

func (f *diskFixture) reopen() {
	f.t.Helper()
	f.h.Release()
	if err := f.m.CloseSpace(ctx, f.in.ID); err != nil {
		f.t.Fatal(err)
	}
	h, err := f.m.Open(ctx, f.user, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h = h
}

// pass moves the clock on, with a server that ran all the time: it is no jump.
func pass(t *testing.T, st *store.Store, clk *fakeClock, d time.Duration) {
	t.Helper()
	clk.Advance(d)
	if _, err := st.Q().Exec(ctx, `INSERT INTO attachment_sweep(id, seen_at) VALUES (1, ?) ON CONFLICT (id) DO UPDATE SET seen_at = excluded.seen_at, hold_until = 0`, clk.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

type attRow struct {
	object, space, path, state, sum string
	bytes                           int64
}

func attRows(t *testing.T, st *store.Store) []attRow {
	t.Helper()
	rows, err := st.Q().Query(ctx, `SELECT object_id, space_id, path, state, sha256, bytes FROM attachments WHERE place = 'disk' ORDER BY path, object_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []attRow
	for rows.Next() {
		var r attRow
		if err := rows.Scan(&r.object, &r.space, &r.path, &r.state, &r.sum, &r.bytes); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkDisk is what always holds: every live and every removed row has its file, whole
// and with 0600. With settled every file also has a row, and every row is one of those.
func checkDisk(t *testing.T, st *store.Store, data string, settled bool) (live, removed int) {
	t.Helper()
	known := map[string]bool{}
	for _, r := range attRows(t, st) {
		name := filepath.Join(data, "attachments", r.space, r.object)
		known[r.space+"/"+r.object] = true
		switch r.state {
		case "live":
			live++
		case "removed":
			removed++
		default:
			if settled {
				t.Errorf("%s is still %s", r.path, r.state)
			}
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("%s is %s and has no file: %v", r.path, r.state, err)
			continue
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != r.sum || int64(len(b)) != r.bytes {
			t.Errorf("the file of %s is not what its row says", r.path)
		}
		if fi, err := os.Lstat(name); err != nil || fi.Mode() != 0o600 {
			t.Errorf("the file of %s has mode %v %v", r.path, fi.Mode(), err)
		}
	}
	if !settled {
		return live, removed
	}
	dirs, err := os.ReadDir(filepath.Join(data, "attachments"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(data, "attachments", d.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range files {
			if !known[d.Name()+"/"+x.Name()] {
				t.Errorf("a file nobody knows: %s/%s", d.Name(), x.Name())
			}
		}
	}
	return live, removed
}

func isUnavailable503(err error) bool {
	var ue *space.UnavailableError
	return errors.As(err, &ue)
}

func TestAnAttachmentGoesToTheDiskAndNotIntoTheHistory(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		if mode, err := f.m.AssetsMode(ctx, f.in.ID); err != nil || mode != "disk" {
			t.Fatal(mode, err)
		}
		rel := f.put("a.png", "AAA")
		f.reads(rel, "AAA")
		// What a device sent: a file on the disk, that nobody flushed, hashed or closed to others.
		up := filepath.Join(t.TempDir(), "up")
		if err := os.WriteFile(up, []byte("SENT"), 0o644); err != nil {
			t.Fatal(err)
		}
		sent := space.AssetFile{Rel: f.page + "/sent.bin", Path: up, ID: gitstore.BlobID([]byte("SENT")), Size: 4}
		for range 2 { // sent again it is there
			if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{sent}); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(up); err != nil {
			t.Fatal(err)
		}
		f.reads("assets/"+sent.Rel, "SENT")
		// One that is not what it is said to be is refused, and leaves nothing.
		if err := os.WriteFile(up, []byte("ELSE"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: f.page + "/lie.bin", Path: up, ID: sent.ID, Size: 4}}); err == nil {
			t.Fatal("a file with other contents than its id was taken")
		}
		other := sent
		other.ID = gitstore.BlobID([]byte("ELSE"))
		other.Path = up
		if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{other}); !errors.Is(err, space.ErrExists) {
			t.Fatal(err)
		}
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 2 {
			t.Fatalf("%d live", live)
		}
		if err := f.h.Space.Flush(); err != nil {
			t.Fatal(err)
		}
		root, _ := f.m.paths(f.in.ID)
		if tree := runGit(t, root, "ls-tree", "-r", "--name-only", "HEAD"); strings.Contains(tree, "assets/") {
			t.Fatalf("in the history: %s", tree)
		}
		if _, err := os.Lstat(filepath.Join(root, "assets")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("in the space's folder: %v", err)
		}
		f.reopen()
		f.reads(rel, "AAA")
		if f.h.Space.AssetTag(rel) != gitstore.BlobID([]byte("AAA")) {
			t.Fatal("no tag from the table")
		}
		if _, _, err := readAsset(t, f.h.Space, "assets/"+f.page+"/none.png"); !errors.Is(err, space.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// Uploads of the same file at once: one stays and all are answered. With other contents
// one wins and the others are told.
func TestUploadsOfTheSameFileAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		who := gitstore.Identity{Name: "Bo"}
		run := func(rel string, data func(i int) string) (ok int) {
			t.Helper()
			var wg sync.WaitGroup
			var n atomic.Int64
			for i := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					files := []space.AssetFile{{Rel: f.page + "/" + rel, Data: []byte(data(i))}, {Rel: fmt.Sprintf("%s/%s-%d", f.page, rel, i), Data: []byte("own")}}
					switch err := f.backend().Put(ctx, files, who, who); {
					case err == nil:
						n.Add(1)
					case !errors.Is(err, space.ErrExists):
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			return int(n.Load())
		}
		if n := run("same", func(int) string { return "SAME" }); n != 8 {
			t.Fatalf("%d of 8 were taken", n)
		}
		if n := run("other", func(i int) string { return fmt.Sprint("OTHER", i) }); n != 1 {
			t.Fatalf("%d of 8 were taken", n)
		}
		f.reads("assets/"+f.page+"/same", "SAME")
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 1+8+1+1 { // nothing of a refused call
			t.Fatalf("%d live", live)
		}
	})
}

// A file that is missing is 503, never 404, and is there again when it is uploaded again.
func TestAMissingFileIsNotNotFound(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel, cut, kept := f.put("a.png", "AAA"), f.put("b.png", "BBB"), f.put("c.png", "CCC")
		if err := os.Remove(f.fileOf(rel)); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(f.fileOf(cut), 1); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			for _, r := range []string{rel, cut} {
				if _, _, err := readAsset(t, f.h.Space, r); !isUnavailable503(err) || !errors.Is(err, ErrAttachmentLost) {
					t.Fatalf("%s: %v", r, err)
				}
				if _, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, r); !isUnavailable503(err) {
					t.Fatalf("%s, public: %v", r, err)
				}
			}
		}
		if n, first := f.m.LostAttachments(); n != 2 || len(first) != 2 || first[0] != (LostAttachment{f.in.ID, below(rel)}) {
			t.Fatalf("%d %+v", n, first)
		}
		f.reads(kept, "CCC")
		// Other contents are still refused; the same put it back, through every way in.
		if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: below(rel), Data: []byte("XXX")}}); !errors.Is(err, space.ErrExists) {
			t.Fatal(err)
		}
		f.put("a.png", "AAA")
		if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: below(cut), Data: []byte("BBB")}}); err != nil {
			t.Fatal(err)
		}
		f.reads(rel, "AAA")
		f.reads(cut, "BBB")
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 3 {
			t.Fatalf("%d live", live)
		}
		// A removed one that is missing is not put back, and says why.
		file := f.fileOf(kept)
		f.remove(kept)
		if err := os.Rename(file, file+".away"); err != nil {
			t.Fatal(err)
		}
		if err := f.restore(kept); !isUnavailable503(err) {
			t.Fatal(err)
		}
		if err := os.Rename(file+".away", file); err != nil {
			t.Fatal(err)
		}
		if err := f.restore(kept); err != nil {
			t.Fatal(err)
		}
		f.reads(kept, "CCC")
	})
}

// The folder is not there, is empty (a disk that is not mounted) or is another
// database's: nothing is read, written or deleted, and the text is not affected.
func TestTheFolderIsNotTheDatabases(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel, gone := f.put("a.png", "AAA"), f.put("gone.png", "GONE")
		f.remove(gone)
		pass(t, st, f.clk, 31*24*time.Hour)
		dir := filepath.Join(f.dir, "attachments")
		away := dir + ".away"
		if err := os.Rename(dir, away); err != nil {
			t.Fatal(err)
		}
		before := fmt.Sprint(attRows(t, st))
		for name, there := range map[string]func() error{
			"missing": func() error { return nil },
			"empty":   func() error { return os.Mkdir(dir, 0o700) },
			"another": func() error { _, err := attachstore.Open(dir, attachstore.Options{New: true}); return err },
		} {
			if err := there(); err != nil {
				t.Fatal(err)
			}
			for _, start := range []bool{false, true} { // a server that runs, and one that starts now
				f.m.dk.mu.Lock()
				if start {
					f.m.dk.st = nil
				}
				f.m.dk.mu.Unlock()
				if _, _, err := readAsset(t, f.h.Space, rel); !isUnavailable503(err) || errors.Is(err, ErrAttachmentLost) {
					t.Fatalf("%s: read: %v", name, err)
				}
				for _, data := range []string{"AAA", "NEW"} {
					if _, err := f.h.Space.PutAsset(space.Author{}, f.page, map[string]string{"AAA": "a.png", "NEW": "new.png"}[data], []byte(data)); !isUnavailable503(err) {
						t.Fatalf("%s: upload: %v", name, err)
					}
				}
				if err := f.restore(gone); !isUnavailable503(err) {
					t.Fatalf("%s: undo: %v", name, err)
				}
				if n, again := f.m.SweepAttachments(ctx); n != 0 || again == 0 {
					t.Fatalf("%s: %d deleted, again %s", name, n, again)
				}
			}
			f.newPage(f.h.Space)
			if got, err := os.ReadDir(dir); name != "another" && (len(got) != 0 || err == nil && name == "missing") {
				t.Fatalf("%s: something was made: %v", name, got)
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}
		if n, _ := f.m.LostAttachments(); n != 0 {
			t.Fatalf("%d files are said to be missing", n)
		}
		if err := os.Rename(away, dir); err != nil {
			t.Fatal(err)
		}
		if after := fmt.Sprint(attRows(t, st)); after != before {
			t.Fatalf("%s\n%s", before, after)
		}
		f.reads(rel, "AAA")
		if err := f.restore(gone); err != nil {
			t.Fatal(err)
		}
		f.reads(gone, "GONE")
		// The record of the folder is lost while rows say that there are files: no new one.
		if _, err := st.Q().Exec(ctx, `DELETE FROM attachment_store`); err != nil {
			t.Fatal(err)
		}
		f.m.dk.st = nil
		if _, err := f.h.Space.PutAsset(space.Author{}, f.page, "new.png", []byte("NEW")); !isUnavailable503(err) {
			t.Fatal(err)
		}
	})
}

func TestAFullDiskTakesNoAttachment(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var free atomic.Uint64
		free.Store(1 << 40)
		f := newDiskFixture(t, st, func(o *Options) {
			o.DiskUsage = func(string) (uint64, uint64, bool) { return 1 << 41, free.Load(), true }
		})
		rel := f.put("a.png", "AAA")
		free.Store(uint64(f.m.ReserveBytes()) + 2)
		if _, err := f.h.Space.PutAsset(space.Author{}, f.page, "b.png", []byte("BBB")); !errors.Is(err, ErrAttachmentsFull) {
			t.Fatal(err)
		}
		if n := len(attRows(t, st)); n != 1 {
			t.Fatalf("%d rows", n)
		}
		f.put("a.png", "AAA") // it is there
		f.reads(rel, "AAA")
		f.newPage(f.h.Space) // text may use the reserve
		f.remove(rel)
		pass(t, st, f.clk, 31*24*time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 1 {
			t.Fatalf("%d deleted", n)
		}
		free.Store(1 << 40)
		f.put("b.png", "BBB")
		// The room goes between the question and the write.
		var asked atomic.Int64
		f.m.testHook = func(p string) {
			if p == "disk-rows" && asked.Add(1) == 1 {
				free.Store(0)
			}
		}
		if _, err := f.h.Space.PutAsset(space.Author{}, f.page, "c.png", []byte("CCC")); !errors.Is(err, ErrAttachmentsFull) {
			t.Fatal(err)
		}
		f.m.testHook = nil
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 1 {
			t.Fatalf("%d live", live)
		}
	})
}

func TestARemovedFileComesBackFor30DaysAndIsDeletedThen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		f.m.SetDraftRefs(noDrafts)
		rel, other := f.put("a.png", "AAA"), f.put("b.png", "BBB")
		// Old enough to be cleaned up, by the engine's clock.
		if _, err := st.Q().Exec(ctx, `UPDATE attachments SET created = created - ?`, int64(8*24*time.Hour/time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		f.reopen()
		res, err := f.h.Space.RemoveUnreferencedAttachments(ctx, space.Author{Name: "Bo"}, space.CleanupInput{All: true})
		if err != nil || len(res.Removed) != 2 || res.Commit != "" {
			t.Fatalf("%+v %v", res, err)
		}
		if _, _, err := readAsset(t, f.h.Space, rel); !errors.Is(err, space.ErrNotFound) {
			t.Fatal(err)
		}
		if _, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if _, removed := checkDisk(t, st, f.dir, true); removed != 2 {
			t.Fatalf("%d removed", removed)
		}
		if got, err := f.h.Space.RestoreAttachments(ctx, space.Author{Name: "Bo"}, []string{rel}); err != nil || len(got) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
		f.reads(rel, "AAA")
		// Added again while the removed one waits: both have their own fate.
		f.put("b.png", "BBB")
		if err := f.restore(other); !errors.Is(err, space.ErrExists) {
			t.Fatal(err)
		}
		pass(t, st, f.clk, 29*24*time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 0 {
			t.Fatalf("%d deleted before their days ended", n)
		}
		pass(t, st, f.clk, 2*24*time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 1 {
			t.Fatalf("%d deleted", n)
		}
		if live, removed := checkDisk(t, st, f.dir, true); live != 2 || removed != 0 {
			t.Fatal(live, removed)
		}
		f.reads(other, "BBB")
		if err := f.restore("assets/" + f.page + "/none"); !errors.Is(err, space.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// An upload that takes longer than its due time, or during which the clock is put on by
// 40 days and back, ends as any other, whatever the sweeper does meanwhile.
func TestASlowUploadIsNotSwept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, jump := range []bool{false, true} {
			f := newDiskFixture(t, st, func(o *Options) { o.NewSpacesOnDisk = true })
			swept := 0
			f.m.testHook = func(p string) {
				if p != "disk-rows" && p != "disk-files" {
					return
				}
				if jump {
					f.clk.Advance(40 * 24 * time.Hour)
				} else {
					pass(t, st, f.clk, 25*time.Hour)
				}
				f.m.SweepAttachments(ctx)
				swept++
				if jump { // the hold of the jump is over, and the upload still runs
					pass(t, st, f.clk, 25*time.Hour)
					f.m.SweepAttachments(ctx)
					f.clk.Advance(-65 * 24 * time.Hour)
					f.m.SweepAttachments(ctx)
				}
			}
			rel := f.put("slow.bin", "SLOW")
			f.m.testHook = nil
			if swept != 2 {
				t.Fatalf("swept %d times", swept)
			}
			f.reads(rel, "SLOW")
			pass(t, st, f.clk, 48*time.Hour)
			f.m.SweepAttachments(ctx)
			f.reads(rel, "SLOW")
			clearSpaces(t, f)
		}
	})
}

// clearSpaces takes a fixture's person away, so that the next can be made in the same database.
func clearSpaces(t *testing.T, f *diskFixture) {
	t.Helper()
	f.h.Release()
	f.m.Close()
	for _, s := range []string{`DELETE FROM attachments`, `DELETE FROM attachment_store`, `DELETE FROM attachment_sweep`, `DELETE FROM space_members`, `DELETE FROM spaces`, `DELETE FROM users`} {
		if _, err := f.st.Q().Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
}

// A clock that jumps on by 40 days takes nothing whose days have not ended.
func TestAClockThatJumpsDeletesNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.png", "AAA")
		f.m.SweepAttachments(ctx) // the last round before the jump
		f.remove(rel)
		f.clk.Advance(40 * 24 * time.Hour)
		if n, again := f.m.SweepAttachments(ctx); n != 0 || again < 23*time.Hour {
			t.Fatal(n, again)
		}
		f.clk.Advance(-40 * 24 * time.Hour) // noticed, and put right
		if n, again := f.m.SweepAttachments(ctx); n != 0 || again < 23*time.Hour {
			t.Fatal(n, again)
		}
		if err := f.restore(rel); err != nil {
			t.Fatal(err)
		}
		f.reads(rel, "AAA")
		if live, _ := checkDisk(t, st, f.dir, true); live != 1 {
			t.Fatal(live)
		}
	})
}

// Readers, uploads, removals and undos while the sweeper deletes: nobody ever finds a
// file missing.
func TestReadersDuringASweep(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		who := gitstore.Identity{Name: "Bo"}
		var old, keep []string
		var files []space.AssetFile
		for i := range 250 {
			r := fmt.Sprintf("%s/old-%d", f.page, i)
			old = append(old, r)
			files = append(files, space.AssetFile{Rel: r, Data: []byte(fmt.Sprint("OLD", i))})
		}
		for i := range 10 {
			keep = append(keep, fmt.Sprintf("%s/keep-%d", f.page, i))
			files = append(files, space.AssetFile{Rel: keep[i], Data: []byte(fmt.Sprint("KEEP", i))})
		}
		if err := f.backend().Put(ctx, files, who, who); err != nil {
			t.Fatal(err)
		}
		if _, err := f.backend().Remove(ctx, old, "", who, who); err != nil {
			t.Fatal(err)
		}
		pass(t, st, f.clk, 31*24*time.Hour)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					fl, _, err := f.backend().Open(ctx, keep[i%len(keep)])
					if err != nil {
						t.Error(err)
						return
					}
					b, err := io.ReadAll(fl)
					fl.Close()
					if err != nil || !strings.HasPrefix(string(b), "KEEP") {
						t.Errorf("%q %v", b, err)
						return
					}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := []string{f.page + "/turn"}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := f.backend().Put(ctx, []space.AssetFile{{Rel: r[0], Data: []byte("TURN")}}, who, who); err != nil {
					t.Error(err)
					return
				}
				if _, err := f.backend().Remove(ctx, r, "", who, who); err != nil {
					t.Error(err)
					return
				}
				if i%2 == 0 {
					if _, err := f.backend().Restore(ctx, []space.AssetRestore{{Rel: r[0]}}, "", who, who); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}()
		n, again := f.m.SweepAttachments(ctx)
		close(stop)
		wg.Wait()
		if n != len(old) || again != 0 {
			t.Fatal(n, again)
		}
		if live, _ := checkDisk(t, st, f.dir, true); live < len(keep) {
			t.Fatal(live)
		}
		if n, _ := f.m.LostAttachments(); n != 0 {
			t.Fatalf("%d said to be missing", n)
		}
	})
}

// A backup holds the deletes on the disk off, not those in the bucket, and the next
// backup does not get in before them.
func TestTheSweeperWaitsForABackup(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.png", "AAA")
		file := f.fileOf(rel)
		f.remove(rel)
		pass(t, st, f.clk, 31*24*time.Hour)
		dir, err := f.m.attachStore(ctx)
		if err != nil {
			t.Fatal(err)
		}
		backup, err := dir.ShareDeletes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan int, 1)
		go func() { n, _ := f.m.sweepPlace(ctx, store.AttachmentsDisk); done <- n }()
		if n, again := f.m.sweepPlace(ctx, store.AttachmentsBucket); n != 0 || again != 0 {
			t.Fatal(n, again)
		}
		// The delete waits: from then on the next backup does.
		for {
			short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			l, err := dir.ShareDeletes(short)
			cancel()
			if err != nil {
				break
			}
			l.Release()
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatal("deleted during a backup")
		}
		if err := f.restore(rel); err != nil { // the undo does not wait
			t.Fatal(err)
		}
		f.remove(rel)
		if err := backup.Release(); err != nil {
			t.Fatal(err)
		}
		if n := <-done; n != 0 { // it was removed anew while the sweeper waited
			t.Fatalf("%d deleted", n)
		}
		pass(t, st, f.clk, 31*24*time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 1 {
			t.Fatalf("%d deleted", n)
		}
	})
}

// Deleting a space keeps its files, restoring it brings them back, and the purge deletes
// them and the folder.
func TestADeletedSpaceKeepsItsFilesUntilThePurge(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel, gone := f.put("a.png", "AAA"), f.put("b.png", "BBB")
		f.remove(gone)
		other, oh := f.space("Other")
		op := f.newPage(oh.Space)
		oa, err := oh.Space.PutAsset(space.Author{}, op, "o.png", []byte("OOO"))
		if err != nil {
			t.Fatal(err)
		}
		defer oh.Release()
		f.h.Release()
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pass(t, st, f.clk, 24*time.Hour)
		f.m.SweepAttachments(ctx)
		if live, removed := checkDisk(t, st, f.dir, true); live != 2 || removed != 1 {
			t.Fatal(live, removed)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, f.user.ID); err != nil {
			t.Fatal(err)
		}
		f.m.WaitPurges(ctx)
		if f.h, err = f.m.Open(ctx, f.user, f.in.ID); err != nil {
			t.Fatal(err)
		}
		f.reads(rel, "AAA")
		if err := f.restore(gone); err != nil {
			t.Fatal(err)
		}
		f.reads(gone, "BBB")
		f.h.Release()
		if item, err = f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.PurgeItem(ctx, store.AllTenants(), item.ID); err != nil {
			t.Fatal(err)
		}
		f.m.WaitPurges(ctx)
		f.m.SweepAttachments(ctx)
		if live, removed := checkDisk(t, st, f.dir, true); live != 1 || removed != 0 {
			t.Fatal(live, removed)
		}
		if _, err := os.Lstat(filepath.Join(f.dir, "attachments", f.in.ID)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the folder of the purged space: %v", err)
		}
		if body, _, err := readAsset(t, oh.Space, oa.Rel); err != nil || body != "OOO" {
			t.Fatal(other.ID, body, err)
		}
		if h, err := f.m.Open(ctx, f.user, other.ID); err != nil {
			t.Fatal(err)
		} else {
			f.h = h
		}
	})
}

// A space that is given up while it is made takes its attachments along.
func TestAGivenUpCreationLeavesNoAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		f.put("a.png", "AAA")
		add := func(stg *Staged) {
			t.Helper()
			// Its row, its attachment, and its row gone again: what a creation in steps does.
			if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, stg.ID(), "New", "", "", store.AttachmentsDisk, f.clk.Now()); err != nil {
				t.Fatal(err)
			}
			b, err := f.m.diskBackendOf(ctx, stg.ID())
			if err != nil {
				t.Fatal(err)
			}
			if err := b.Put(ctx, []space.AssetFile{{Rel: f.page + "/n.png", Data: []byte("NEW")}}, gitstore.Identity{}, gitstore.Identity{}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Q().Exec(ctx, `DELETE FROM spaces WHERE id = ?`, stg.ID()); err != nil {
				t.Fatal(err)
			}
		}
		stg, err := f.m.Stage("New", Identity{Name: "Bo", Email: "bo@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		add(stg)
		stg.Abort()
		if pathExists(f.m.stagedMark(stg.ID())) {
			t.Fatal("the mark of a space that was given up")
		}
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 1 {
			t.Fatal(live)
		}
		// The same after a crash.
		if stg, err = f.m.Stage("New", Identity{Name: "Bo", Email: "bo@example.test"}); err != nil {
			t.Fatal(err)
		}
		add(stg)
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(f.m.stagedMark(stg.ID()), old, old); err != nil {
			t.Fatal(err)
		}
		if n, err := f.m.SweepStaged(ctx); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		f.m.SweepAttachments(ctx)
		if live, _ := checkDisk(t, st, f.dir, true); live != 1 {
			t.Fatal(live)
		}
		for _, id := range []string{stg.ID()} {
			if pathExists(filepath.Join(f.dir, "attachments", id)) {
				t.Fatal("the folder of a space that was given up")
			}
		}
	})
}

// What is not built yet for a space with attachments on the disk is refused, and changes
// nothing.
func TestWhatASpaceOnTheDiskCannotDoYet(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		noCooldown(t, st)
		rel := f.put("a.png", "AAA")
		remote := filterBare(t)
		if _, _, err := f.m.StartConnect(ctx, f.h, fileTokenReq(remote)); !errors.Is(err, ErrAssetsConflict) {
			t.Errorf("connect: %v", err)
		}
		if _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(remote)); !errors.Is(err, ErrAssetsConflict) {
			t.Errorf("an attachment repository: %v", err)
		}
		if _, err := f.m.ConnectAssetsSync(ctx, f.h, f.user.ID, "", SyncCreate{}); !errors.Is(err, ErrAssetsConflict) {
			t.Errorf("an attachment repository at a provider: %v", err)
		}
		for _, to := range []string{ToRepository, ToBucket} {
			if _, _, err := f.m.StartMoveTo(ctx, f.h, to, "", ""); !errors.Is(err, ErrAssetsConflict) {
				t.Errorf("a move to the %s: %v", to, err)
			}
		}
		if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); !errors.Is(err, ErrAssetsConflict) {
			t.Errorf("a move back: %v", err)
		}
		for _, to := range []string{ModeServer, ModeOwn, ModeTenant, ModeSite} {
			if _, err := f.m.PlanMove(ctx, f.in.ID, to); err == nil {
				t.Errorf("a move to %s was planned", to)
			}
		}
		if err := f.m.refuseExportOfDisk(ctx, f.in.ID); err == nil {
			t.Error("an export without its attachments")
		}
		if mode, _ := f.m.AssetsMode(ctx, f.in.ID); mode != "disk" {
			t.Error(mode)
		}
		f.reads(rel, "AAA")
		// The rows of a space in the recycle bin say it too.
		f.h.Release()
		if _, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := f.m.refuseExportOfDisk(ctx, f.in.ID); err == nil {
			t.Error("an export from the recycle bin without its attachments")
		}
	})
}

// A reader of public pages costs no open space and no table.
func TestAPublicReaderOpensNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.png", "AAA")
		check := func() {
			t.Helper()
			fl, size, tag, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(fl)
			fl.Close()
			if string(b) != "AAA" || size != 3 || tag != gitstore.BlobID(b) {
				t.Fatal(string(b), size, tag)
			}
			if id, size, ok := f.m.PublicAssetID(ctx, f.in.ID, rel); !ok || id != tag || size != 3 {
				t.Fatal(id, size, ok)
			}
			if !f.m.PublicAssetAtHand(ctx, f.in.ID, rel) {
				t.Fatal("not at hand")
			}
			if _, _, _, err := f.m.PublicPasser(ctx, f.in.ID, rel); !errors.Is(err, space.ErrNotPassed) {
				t.Fatal(err)
			}
			if _, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel+"x"); !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
		}
		check()
		f.h.Release()
		if err := f.m.CloseSpace(ctx, f.in.ID); err != nil {
			t.Fatal(err)
		}
		check()
		if n := len(f.m.bk.tables); n != 0 {
			t.Fatalf("%d tables", n)
		}
		if f.m.OpenCount() != 0 {
			t.Fatal("the space was opened")
		}
		h, err := f.m.Open(ctx, f.user, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.h = h
	})
}

// A space that follows a remote and was evicted: its attachments are no copy of anything,
// and stay, readable by its index alone.
func TestAnEvictedSpaceKeepsItsFilesOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st, func(o *Options) { o.Bucket = assetbucket.Options{} })
		// Slice 7 makes such spaces; here by hand, before it has an attachment.
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET attachments = 'disk' WHERE id = ?`, a.in.ID); err != nil {
			t.Fatal(err)
		}
		a.m.notePlace(a.in.ID, store.AttachmentsDisk)
		b, err := a.m.diskBackendOf(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		b.give(a.h.Space)
		as, err := a.h.Space.PutAsset(space.Author{}, pageA, "a.png", []byte("AAA"))
		if err != nil {
			t.Fatal(err)
		}
		if hasFile(t, a.remote, as.Rel) {
			t.Fatal("it was pushed")
		}
		a.h.Release()
		a.clk.Advance(100 * 24 * time.Hour)
		if err := a.m.Evict(ctx, a.in.ID, EvictOptions{AdminRequest: true}); err != nil {
			t.Fatal(err)
		}
		if n := len(a.m.bk.tables); n != 0 {
			t.Fatalf("%d tables after the eviction", n)
		}
		sp, release, err := a.m.AcquireIndex(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if info, ok := sp.Assets().Lookup(below(as.Rel)); !ok || info.Size != 3 {
			t.Fatalf("by the index: %+v %v", info, ok)
		}
		if len(a.m.bk.tables) != 1 {
			t.Fatal("no table")
		}
		release()
		if a.h, err = a.m.Open(ctx, a.user, a.in.ID); err != nil {
			t.Fatal(err)
		}
		defer a.h.Release()
		if body, _, err := readAsset(t, a.h.Space, as.Rel); err != nil || body != "AAA" {
			t.Fatalf("restored: %q %v", body, err)
		}
		if n, u := len(a.m.bk.tables), a.m.bk.tables[a.in.ID].users; n != 1 || u != 1 {
			t.Fatalf("%d tables, %d users", n, u)
		}
	})
}

// 20,000 files: what the table takes is counted, and goes with the space.
func TestTheTableOfManyFilesIsSmallAndGoes(t *testing.T) {
	if testing.Short() {
		t.Skip("makes 20,000 rows")
	}
	st := storetest.Open(t, "sqlite") // the memory is the same for both
	f := newDiskFixture(t, st)
	rel := f.put("a.png", "AAA")
	const n = 20000
	if err := st.Tx(ctx, func(q store.Q) error {
		for i := 0; i < n; i += 500 {
			var v []string
			var args []any
			for j := range 500 {
				v = append(v, `(?, ?, ?, 'disk', 'live', 1, ?, '', 1, 0)`)
				args = append(args, fmt.Sprintf("%032x", i+j+1), f.in.ID, fmt.Sprintf("%s/a picture %05d.png", f.page, i+j), fmt.Sprintf("%040x", i+j))
			}
			if _, err := q.Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES `+strings.Join(v, ","), args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.h.Release()
	if err := f.m.CloseSpace(ctx, f.in.ID); err != nil {
		t.Fatal(err)
	}
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		return int64(ms.HeapAlloc)
	}
	before := heap()
	tab, err := f.m.keptTableOf(ctx, f.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	took, cost := heap()-before, tab.cost()
	t.Logf("the table of %d files takes %d KiB, and is counted as %d", len(tab.files), took>>10, cost>>10)
	if len(tab.files) != n+1 || took > 5<<20 {
		t.Fatalf("%d files take %d bytes", len(tab.files), took)
	}
	if cost < took*2/3 || cost > took*3/2 {
		t.Fatalf("%d bytes are counted as %d", took, cost)
	}
	tab = nil
	h, err := f.m.Open(ctx, f.user, f.in.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.m.refreshCosts()
	if c := f.m.OpenCost(); c < cost {
		t.Fatalf("the open space is counted as %d", c)
	}
	f.reads2(h, rel, "AAA")
	h.Release()
	f.clk.Advance(24 * time.Hour)
	f.m.Trim()
	if f.m.OpenCount() != 0 || len(f.m.bk.tables) != 0 || len(f.m.bk.held) != 0 {
		t.Fatalf("%d open, %d tables, %d held", f.m.OpenCount(), len(f.m.bk.tables), len(f.m.bk.held))
	}
	// One that no open space has goes when nobody asks for it.
	if _, err := f.m.keptTableOf(ctx, f.in.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.m.Trim()
	}
	if len(f.m.bk.tables) != 0 {
		t.Fatal("a table nobody uses stays")
	}
	if f.h, err = f.m.Open(ctx, f.user, f.in.ID); err != nil {
		t.Fatal(err)
	}
}

func (f *diskFixture) reads2(h *Handle, rel, data string) {
	f.t.Helper()
	if body, _, err := readAsset(f.t, h.Space, rel); err != nil || body != data {
		f.t.Fatalf("%q %v", body, err)
	}
}

// An answer to a commit that is lost: the change was made, or not. The table is read
// again, and an upload sent again finds what there is.
func TestALostAnswerToACommit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.png", "AAA")
		b := f.backend()
		lostAnswer := errors.New("the connection went")
		// A removal that was made: the same upload does not count as stored already.
		a, _ := b.t.lookup(below(rel))
		b.t.change.Lock()
		if err := store.RemoveAttachments(ctx, st.Q(), f.in.ID, []string{a.Object}, "Bo", "R", f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		b.t.doubt()
		b.t.change.Unlock()
		if !b.Lost(below(rel)) {
			t.Fatal("a table in doubt says that the file is there")
		}
		f.put("a.png", "AAA")
		f.reads(rel, "AAA")
		if err := b.changing(ctx, func() error { return lostAnswer }, func() { t.Error("taken") }); !errors.Is(err, lostAnswer) {
			t.Fatal(err)
		}
		if b.t.doubted() {
			t.Fatal("not read again")
		}
		if live, removed := checkDisk(t, st, f.dir, true); live != 1 || removed != 1 {
			t.Fatal(live, removed)
		}
	})
}
