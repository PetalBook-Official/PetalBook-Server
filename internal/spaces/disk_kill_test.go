//go:build unix

package spaces

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A process that is really killed after each step of what is done to attachments on the
// disk, and a server that starts again on what it left.

const killHelper = "PETALBOOK_DISK_KILL"

// killed is what the helper process is told.
type killed struct {
	Target, Dir, Space, Page string
	Now                      time.Time
	Do, At                   string // what to do, and the step after which it is killed
	Rels                     []string
	Data                     string
}

// TestDiskKillHelper is the process that is killed.
func TestDiskKillHelper(t *testing.T) {
	if os.Getenv(killHelper) == "" {
		t.Skip("only run by TestAKilledServerLosesNoAttachment")
	}
	var k killed
	if err := json.Unmarshal([]byte(os.Getenv(killHelper)), &k); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, k.Target)
	if err != nil {
		t.Fatal(err)
	}
	f := &diskFixture{rm: &rm{t: t, st: st, r: &runner{}, clk: &fakeClock{t: k.Now}, dir: k.Dir}, in: Info{ID: k.Space}, page: k.Page}
	f.m = f.open(onDisk)
	f.m.testHook = func(p string) {
		if p == k.At {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	who := gitstore.Identity{Name: "Bo"}
	switch k.Do {
	case "put":
		var files []space.AssetFile
		for _, r := range k.Rels {
			files = append(files, space.AssetFile{Rel: r, Data: []byte(k.Data)})
		}
		err = f.backend().Put(ctx, files, who, who)
	case "remove":
		_, err = f.backend().Remove(ctx, k.Rels, "", who, who)
	case "restore":
		_, err = f.backend().Restore(ctx, []space.AssetRestore{{Rel: k.Rels[0]}}, "", who, who)
	case "sweep":
		f.m.SweepAttachments(ctx)
	case "purge":
		var item *store.RecycleItem
		if item, err = f.m.RecycleSpace(ctx, store.AllTenants(), k.Space, RecycleOptions{}); err == nil {
			_, err = f.m.PurgeItem(ctx, store.AllTenants(), item.ID)
			f.m.WaitPurges(ctx)
		}
	}
	t.Fatalf("%s was not stopped at %q: %v", k.Do, k.At, err)
}

func TestAKilledServerLosesNoAttachment(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	type step struct{ do, at string }
	steps := []step{
		{"first", "disk-folder"}, {"first", "disk-rows"}, {"first", "disk-files"}, {"first", "disk-live"},
		{"put", "disk-rows"}, {"put", "disk-files"}, {"put", "disk-live"},
		{"share", "disk-rows"}, {"share", "disk-files"}, {"share", "disk-live"},
		{"replace", "disk-files"}, {"replace", "disk-live"},
		{"remove", "kept-removed"}, {"restore", "kept-restored"},
		{"sweep", "sweep-given-up"}, {"sweep", "sweep-deleted"}, {"sweep", "sweep-rows-gone"},
		{"purge", "purged"},
	}
	for _, backend := range storetest.Backends() {
		for _, s := range steps {
			t.Run(backend+"/"+s.do+" "+s.at, func(t *testing.T) {
				t.Parallel()
				target := storetest.Target(t, backend, true)
				st, err := store.Open(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				f := newDiskFixture(t, st)
				var stays, gone string
				if s.do != "first" {
					stays, gone = f.put("stays.png", "STAYS"), f.put("gone.png", "GONE")
					f.remove(gone)
				}
				k := killed{Target: target, Dir: f.dir, Space: f.in.ID, Page: f.page, Do: s.do, At: s.at}
				fresh := []string{f.page + "/n1.png", f.page + "/n2.png"}
				switch s.do {
				case "first", "put":
					k.Do, k.Rels, k.Data = "put", fresh, "NEW"
				case "share":
					k.Do, k.Rels, k.Data = "put", fresh, "STAYS"
				case "replace":
					if err := os.Remove(f.fileOf(stays)); err != nil {
						t.Fatal(err)
					}
					k.Do, k.Rels, k.Data = "put", []string{below(stays)}, "STAYS"
				case "remove":
					k.Rels = []string{below(stays)}
				case "restore":
					k.Rels = []string{below(gone)}
				case "sweep":
					pass(t, st, f.clk, 31*day)
				}
				k.Now = f.clk.Now()
				f.h.Release()
				f.m.Close()

				b, _ := json.Marshal(k)
				cmd := exec.Command(os.Args[0], "-test.run=^TestDiskKillHelper$")
				cmd.Env = append(os.Environ(), killHelper+"="+string(b))
				out, err := cmd.CombinedOutput()
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("the process was not killed: %v\n%s", err, out)
				}
				if s.do != "replace" {
					checkDisk(t, st, f.dir, false)
				}

				f.m = f.open(onDisk, serving)
				if s.do == "purge" {
					// The item is still there, or the purge is ended by the start.
					for begun := time.Now(); ; time.Sleep(50 * time.Millisecond) {
						var item string
						if err := st.Q().QueryRow(ctx, `SELECT id FROM recycle_items WHERE space_id = ?`, f.in.ID).Scan(&item); err != nil {
							break
						}
						if time.Since(begun) > time.Minute {
							t.Fatal("the purge does not end")
						}
						f.m.PurgeItem(ctx, store.AllTenants(), item)
						f.m.WaitPurges(ctx)
					}
					f.m.SweepAttachments(ctx)
					if live, removed := checkDisk(t, st, f.dir, true); live+removed != 0 {
						t.Fatal(live, removed)
					}
					if _, err := os.Lstat(filepath.Join(f.dir, "attachments", f.in.ID)); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("the folder of the purged space: %v", err)
					}
					f.h, err = f.m.Open(ctx, f.user, f.space2())
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if f.h, err = f.m.Open(ctx, f.user, f.in.ID); err != nil {
					t.Fatal(err)
				}
				has := func(rel string) bool { _, ok := f.h.Space.Assets().Lookup(rel); return ok }
				live, removed := 0, 0
				switch s.do {
				case "first", "put", "share":
					// All of a call or none of it.
					if a, b := has(fresh[0]), has(fresh[1]); a != b || a != (s.at == "disk-live") {
						t.Fatal(a, b)
					}
					for range 2 { // sent again, as a client does that had no answer
						if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: fresh[0], Data: []byte(k.Data)}, {Rel: fresh[1], Data: []byte(k.Data)}}); err != nil {
							t.Fatal(err)
						}
					}
					f.reads("assets/"+fresh[0], k.Data)
					f.reads("assets/"+fresh[1], k.Data)
					live = 2
				case "replace":
					_, _, err := readAsset(t, f.h.Space, stays)
					if s.at == "disk-live" && err != nil || s.at != "disk-live" && !isUnavailable503(err) {
						t.Fatal(err)
					}
					if err := f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: below(stays), Data: []byte("STAYS")}}); err != nil {
						t.Fatal(err)
					}
				case "remove":
					if has(below(stays)) {
						t.Fatal("the removal was lost")
					}
					if err := f.restore(stays); err != nil {
						t.Fatal(err)
					}
				case "restore":
					f.reads(gone, "GONE")
				case "sweep":
					if err := f.restore(gone); !errors.Is(err, space.ErrNotFound) {
						t.Fatal(err)
					}
				}
				if stays != "" {
					f.reads(stays, "STAYS")
					live++
					if s.do == "restore" {
						live++
					} else if s.do != "sweep" {
						removed++
					}
				}
				// What was not finished is given up a day later; what was removed stays.
				pass(t, st, f.clk, 25*time.Hour)
				f.m.SweepAttachments(ctx)
				if l, r := checkDisk(t, st, f.dir, true); l != live || r != removed {
					t.Fatalf("%d live and %d removed, not %d and %d", l, r, live, removed)
				}
				if s.do == "share" {
					f.wantRoom("shared", live+removed, 2)
				}
			})
		}
	}
}

// space2 is a new space, for a fixture whose space is purged.
func (f *diskFixture) space2() string {
	f.t.Helper()
	in, err := f.m.Create(ctx, f.user.ID, "Another")
	if err != nil {
		f.t.Fatal(err)
	}
	return in.ID
}
