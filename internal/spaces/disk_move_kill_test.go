//go:build unix

package spaces

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A process that is really killed at each step of a move of attachments from the disk, and
// a server that starts again on what it left.

const killMoveHelper = "PETALBOOK_DISK_MOVE_KILL"

type killedMove struct {
	Target, Dir, Space string
	Remote, ARemote    string
	At                 string
	Undo               string // put this back instead of moving
	Back               bool   // it moves back to the disk
	Bucket             bool   // they are in the bucket, not on the disk
	Now                time.Time
}

// TestDiskMoveKillHelper is the process that is killed.
func TestDiskMoveKillHelper(t *testing.T) {
	if os.Getenv(killMoveHelper) == "" {
		t.Skip("only run by TestAKilledDiskMoveLosesNothing")
	}
	defer assetrepoChunk(4)()
	defer smallBackGroups(2)()
	var k killedMove
	if err := json.Unmarshal([]byte(os.Getenv(killMoveHelper)), &k); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, k.Target)
	if err != nil {
		t.Fatal(err)
	}
	die := func(p string) {
		if p == k.At {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	f := &rm{t: t, st: st, r: &runner{}, clk: &fakeClock{t: k.Now}, dir: k.Dir, user: store.User{ID: "U1", Username: "kazuha"}}
	place := onDisk
	if k.Bucket {
		place = bucketOptions
	}
	f.m = f.openBare(place, serving, func(o *Options) {
		o.AssetsHook = func(s string) error { die(s); return nil }
	})
	f.m.testHook = die
	runJobs(f.m, st)
	h, err := f.m.Open(ctx, f.user, k.Space)
	if err != nil {
		t.Fatal(err)
	}
	if k.Undo != "" {
		_, err = h.Space.Assets().(backend).Restore(ctx, []space.AssetRestore{{Rel: k.Undo}}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{Name: "Bo"})
		t.Fatalf("not stopped at %q: %v", k.At, err)
	}
	if k.Back {
		if _, started, err := f.m.StartMoveBack(ctx, h, f.user.ID, ""); err != nil || !started {
			t.Fatal(started, err)
		}
		time.Sleep(2 * time.Minute)
		t.Fatalf("not stopped at %q", k.At)
	}
	req := fileTokenReq(k.Remote)
	req.UserID, req.Attachments = f.user.ID, &ConnectAttachments{URL: "file://" + k.ARemote}
	if k.Bucket {
		req = fileTokenReq(k.ARemote)
		req.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, h, req); err != nil {
			t.Fatal(err)
		}
	} else if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if place, err := store.SpaceAttachments(ctx, st.Q(), k.Space); err == nil && place == store.AttachmentsGit {
			f.clk.Advance(2 * time.Minute)
			f.m.SweepAttachments(ctx)
		}
	}
	t.Fatalf("not stopped at %q", k.At)
}

func TestAKilledDiskMoveLosesNothing(t *testing.T) {
	defer assetrepoChunk(4)()
	for _, db := range storetest.Backends() {
		for _, at := range []string{"move-pending", "started", "copied", "copied-all", "switching", "pushed", "checked", "left", "sweep-given-up", "sweep-deleted", "sweep-rows-gone", "restored-from-disk"} {
			t.Run(db+"/"+at, func(t *testing.T) {
				target := storetest.Target(t, db, true)
				st, err := store.Open(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				f := newDiskMove(t, st)
				k := killedMove{Target: target, Dir: f.dir, Space: f.in.ID, Remote: f.remote, ARemote: f.aRemote, At: at}
				if at == "restored-from-disk" {
					f.connect(f.request())
					f.moved()
					k.Undo = below(f.removed)
				}
				k.Now = f.clk.Now()
				f.h.Release()
				f.m.Close()

				k.run(t)
				checkDisk(t, st, f.dir, false)
				if at == "restored-from-disk" {
					f.want[f.removed] = "REMOVED"
				}
				f.restart()
				f.readsAll()
				f.moved()
				if at == "restored-from-disk" {
					return
				}
				// The undo is there still.
				if _, err := f.h.Space.Assets().(backend).Restore(ctx, []space.AssetRestore{{Rel: below(f.removed)}}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{Name: "Bo"}); err != nil {
					t.Fatal(err)
				}
				f.want[f.removed] = "REMOVED"
				f.readsAll()
			})
		}
	}
}

func (k killedMove) run(t *testing.T) {
	t.Helper()
	b, _ := json.Marshal(k)
	cmd := exec.Command(os.Args[0], "-test.run=^TestDiskMoveKillHelper$")
	cmd.Env = append(os.Environ(), killMoveHelper+"="+string(b))
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the process was not killed: %v\n%s", err, out)
	}
}

// The same for a move back to the disk.
func TestAKilledMoveBackLosesNothing(t *testing.T) {
	for _, db := range storetest.Backends() {
		for _, at := range []string{"started", "back-rows", "back-files", "back-copied", "back-copied-all", "back-switching", "back-checked", "back-switched"} {
			t.Run(db+"/"+at, func(t *testing.T) {
				target := storetest.Target(t, db, true)
				st, err := store.Open(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				f := newDiskBack(t, st)
				k := killedMove{Target: target, Dir: f.dir, Space: f.in.ID, At: at, Back: true, Now: f.clk.Now()}
				f.h.Release()
				f.m.Close()
				k.run(t)
				checkDisk(t, st, f.dir, false)
				f.restart()
				f.readsAll()
				f.back()
				if err := f.undo(below(f.removed), "", ""); err != nil {
					t.Fatal(err)
				}
				f.want[f.removed] = "REMOVED"
				f.onTheDisk()
			})
		}
	}
}
