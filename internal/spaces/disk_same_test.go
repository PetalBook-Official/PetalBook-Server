//go:build unix

package spaces

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The same contents in one space take room once.

// room is how many files a space has on the disk, and the blocks they take together.
func (f *diskFixture) room(id string) (names, files int, blocks int64) {
	f.t.Helper()
	dir := filepath.Join(f.dir, "attachments", id)
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	seen := map[uint64]bool{}
	for _, e := range ents {
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil {
			f.t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if names++; !seen[st.Ino] {
			seen[st.Ino] = true
			blocks += st.Blocks
		}
	}
	return names, len(seen), blocks
}

func (f *diskFixture) wantRoom(what string, names, files int) {
	f.t.Helper()
	if n, i, _ := f.room(f.in.ID); n != names || i != files {
		f.t.Errorf("%s: %d names of %d files, not %d of %d", what, n, i, names, files)
	}
}

func TestOnePictureOnTwoPagesTakesRoomOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		picture := strings.Repeat("a picture ", 20000)
		one := f.put("a.png", picture)
		_, _, alone := f.room(f.in.ID)
		second := f.newPage(f.h.Space)
		as, err := f.h.Space.PutAsset(space.Author{}, second, "b.png", []byte(picture))
		if err != nil {
			t.Fatal(err)
		}
		// A device's, without its SHA-256, and two in one call.
		up := filepath.Join(t.TempDir(), "up")
		if err := os.WriteFile(up, []byte(picture), 0o644); err != nil {
			t.Fatal(err)
		}
		id := gitstore.BlobID([]byte(picture))
		if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{
			{Rel: second + "/c.png", Path: up, ID: id, Size: int64(len(picture))},
			{Rel: second + "/d.png", Data: []byte("new")}, {Rel: second + "/e.png", Data: []byte("new")},
		}); err != nil {
			t.Fatal(err)
		}
		if n, files, blocks := f.room(f.in.ID); n != 5 || files != 2 || blocks > alone+16 {
			t.Errorf("%d names of %d files take %d blocks; one took %d", n, files, blocks, alone)
		}
		for rel, data := range map[string]string{one: picture, as.Rel: picture, "assets/" + second + "/c.png": picture, "assets/" + second + "/e.png": "new"} {
			f.reads(rel, data)
		}
		if live, _ := checkDisk(t, st, f.dir, true); live != 5 {
			t.Errorf("%d live", live)
		}
		// Not with another space.
		in, h := f.space("Other")
		defer h.Release()
		if _, err := h.Space.PutAsset(space.Author{}, f.newPage(h.Space), "a.png", []byte(picture)); err != nil {
			t.Fatal(err)
		}
		if _, _, blocks := f.room(in.ID); blocks != alone {
			t.Errorf("another space's takes %d blocks, not %d", blocks, alone)
		}
		if a, err := os.Stat(f.fileOf(one)); err != nil || a.Sys().(*syscall.Stat_t).Nlink != 3 {
			t.Errorf("%v %v", a, err)
		}
	})
}

// Each of two that share a file is removed, brought back and swept alone, in every order.
func TestSharedFilesGoAlone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		const data = "SHARED"
		n := 0
		for _, first := range []int{0, 1} {
			for _, undo := range []bool{false, true} {
				for _, both := range []bool{false, true} {
					n++
					what := fmt.Sprint(first, undo, both)
					rels := []string{f.put(fmt.Sprintf("a%d.png", n), data+what), f.put(fmt.Sprintf("b%d.png", n), data+what)}
					f.wantRoom(what, 2, 1)
					gone, other := rels[first], rels[1-first]
					f.remove(gone)
					if both {
						f.remove(other)
						if err := f.restore(other); err != nil {
							t.Fatal(err)
						}
					}
					if undo {
						if err := f.restore(gone); err != nil {
							t.Fatal(err)
						}
						f.reads(gone, data+what)
						f.remove(gone)
					}
					f.reads(other, data+what)
					pass(t, st, f.clk, 31*24*time.Hour)
					if d, _ := f.m.SweepAttachments(ctx); d != 1 {
						t.Fatalf("%s: %d deleted", what, d)
					}
					f.wantRoom(what, 1, 1)
					f.reads(other, data+what)
					checkDisk(t, st, f.dir, true)
					// Added again, it shares the one that is left.
					f.reads(f.put(fmt.Sprintf("c%d.png", n), data+what), data+what)
					f.wantRoom(what, 2, 1)
					f.remove(other, fmt.Sprintf("%s/%s", "assets", below(f.live(fmt.Sprintf("c%d", n)))))
					pass(t, st, f.clk, 31*24*time.Hour)
					f.m.SweepAttachments(ctx)
					f.wantRoom(what, 0, 0)
				}
			}
		}
	})
}

// live is the live attachment whose name begins so.
func (f *diskFixture) live(name string) string {
	f.t.Helper()
	for _, l := range f.backend().Files() {
		if strings.HasPrefix(l.Rel, f.page+"/"+name) {
			return "assets/" + l.Rel
		}
	}
	f.t.Fatal("no " + name)
	return ""
}

// A removed file is shared too, also by a server that has just started, and an upload
// whose source is swept at that moment is written.
func TestAnUploadSharesARemovedFile(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		a := f.put("a.png", "AAA")
		f.remove(a)
		f.put("b.png", "AAA")
		f.wantRoom("removed", 2, 1)
		f.remove(f.live("b"))
		f.reopen()
		c := f.put("c.png", "AAA")
		f.wantRoom("after a start", 3, 1)

		f.remove(c)
		pass(t, st, f.clk, 31*24*time.Hour)
		swept := 0
		f.m.testHook = func(p string) {
			if p == "disk-rows" {
				swept, _ = f.m.SweepAttachments(ctx)
			}
		}
		d := f.put("d.png", "AAA")
		f.m.testHook = nil
		if swept != 3 {
			t.Fatalf("%d swept", swept)
		}
		f.reads(d, "AAA")
		f.wantRoom("swept meanwhile", 1, 1)
		if live, removed := checkDisk(t, st, f.dir, true); live != 1 || removed != 0 {
			t.Fatal(live, removed)
		}
	})
}

// A damaged file is not spread, and the good one is shared from then on.
func TestADamagedFileIsNotShared(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		a := f.put("a.png", "GOOD")
		if err := os.WriteFile(f.fileOf(a), []byte("BADS"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(time.Second)
		b := f.put("b.png", "GOOD")
		f.reads(b, "GOOD")
		f.wantRoom("damaged", 2, 2)
		f.clk.Advance(time.Second)
		f.reads(f.put("c.png", "GOOD"), "GOOD")
		f.wantRoom("after it", 3, 2)
		// One that is missing is put back from the good one.
		if err := os.Remove(f.fileOf(a)); err != nil {
			t.Fatal(err)
		}
		f.put("a.png", "GOOD")
		f.reads(a, "GOOD")
		f.m.SweepAttachments(ctx)
		f.wantRoom("put back", 3, 1)
		checkDisk(t, st, f.dir, true)
	})
}
