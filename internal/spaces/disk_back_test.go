package spaces

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments that come back from the space's attachment repository to the server's disk
// (disk_back.go). A process killed at each step is in disk_move_kill_test.go.

// Files of two places are put back all or none: a refusal for those on the disk leaves
// those fetched from elsewhere removed too.
func TestPuttingBackFromTwoPlacesIsAllOrNone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		gone := f.add("gone.png", "GONE")
		id := gitstore.Identity{Name: "Bo", Email: "bo@example.test"}
		if _, err := f.h.Space.Assets().(backend).Remove(ctx, []string{below(gone)}, space.RemovedMarker+": 1\n", id, id); err != nil {
			t.Fatal(err)
		}
		delete(f.want, gone)
		f.tip = runGit(t, f.aRemote, "rev-parse", "main")
		f.start()
		f.back()
		rs, err := f.backend().Removals(ctx)
		if err != nil || len(rs) != 2 {
			t.Fatalf("%+v %v", rs, err)
		}
		var files []space.AssetRestore
		for _, r := range rs {
			files = append(files, space.AssetRestore{Rel: r.Rel, Commit: r.Commit, Removal: r.Removal})
		}
		full := errors.New("no room")
		f.m.readOnlyHooks.Room = func(_ context.Context, _, _ string, extra int64, _ bool, _ int64, _ func(string) (int64, int64)) (*ReadOnly, error) {
			if extra == int64(len("REMOVED")) {
				return nil, full // the one that was removed on the disk
			}
			return nil, nil
		}
		c := f.h.Space.Assets().(space.AssetCleaner)
		if _, err := c.Restore(ctx, files, "", id, id); !errors.Is(err, full) {
			t.Fatalf("put back: %v", err)
		}
		f.onTheDisk()
		f.m.readOnlyHooks.Room = nil
		if _, err := c.Restore(ctx, files, "", id, id); err != nil {
			t.Fatal(err)
		}
		f.want[gone], f.want[f.removed] = "GONE", "REMOVED"
		f.onTheDisk()
	})
}

// diskBackFixture is a space whose attachments are in its repository, and what that was.
type diskBackFixture struct {
	*diskMoveFixture
	tip  string
	late chan lateUpload
}

type lateUpload struct {
	as  space.Asset
	err error
}

// smallBackGroups makes a move back fetch n files at a time.
func smallBackGroups(n int) func() {
	start, most := diskBackStart, diskBackMost
	diskBackStart, diskBackMost = n, n
	return func() { diskBackStart, diskBackMost = start, most }
}

func newDiskBack(t *testing.T, st *store.Store, mod ...func(*Options)) *diskBackFixture {
	t.Helper()
	f := &diskBackFixture{diskMoveFixture: newDiskMove(t, st, mod...), late: make(chan lateUpload, 1)}
	f.connect(f.request())
	f.moved()
	f.tip = runGit(t, f.aRemote, "rev-parse", "main")
	return f
}

func (f *diskBackFixture) start() {
	f.t.Helper()
	if v, started, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil || !started || v.Move == nil || v.Move.Direction != MoveBack {
		f.t.Fatalf("%+v %v %v", v, started, err)
	}
}

// inRepositoryStill: nothing has changed for the space, and the disk has nothing of it but
// what waits to be used or deleted.
func (f *diskBackFixture) inRepositoryStill() {
	f.t.Helper()
	if p := f.place(); p != store.AttachmentsGit {
		f.t.Fatalf("the attachments are kept in %s", p)
	}
	if mode, err := f.m.AssetsMode(ctx, f.in.ID); err != nil || mode != "repository" {
		f.t.Fatal(mode, err)
	}
	if live, _ := checkDisk(f.t, f.st, f.dir, false); live != 0 {
		f.t.Fatalf("%d live files on the disk", live)
	}
	f.readsAll()
}

// back waits for the move back and checks that all of it is on the disk, whole, that the
// repository is as it was and that the space's own history has nothing.
func (f *diskBackFixture) back() {
	f.t.Helper()
	if j := f.job(ended); j.State != store.JobDone || len(j.Failed) != 0 || j.Done != j.Total || j.BytesDone != j.BytesTotal || directionOf(j) != MoveBack {
		f.t.Fatalf("the move back ended %s, %d of %d files, %d of %d bytes: %q %+v", j.State, j.Done, j.Total, j.BytesDone, j.BytesTotal, j.Error, j.Failed)
	}
	f.onTheDisk()
	if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveDone || v.Move.Direction != MoveBack {
		f.t.Fatalf("%+v %v", v, err)
	}
}

func (f *diskBackFixture) onTheDisk() {
	f.t.Helper()
	if mode, err := f.m.AssetsMode(ctx, f.in.ID); err != nil || mode != "disk" {
		f.t.Fatal(mode, err)
	}
	f.stays()
	if tip := runGit(f.t, f.aRemote, "rev-parse", "main"); f.tip != "" && tip != f.tip {
		f.t.Fatal("the attachment repository was written to")
	}
	if err := f.h.Space.Flush(); err != nil {
		f.t.Fatal(err)
	}
	if out := runGit(f.t, f.remote, "log", "--all", "--format=", "--name-only"); strings.Contains(out, "assets/") {
		f.t.Fatalf("attachments in the history of the notes:\n%s", out)
	}
	pass(f.t, f.st, f.clk, 2*time.Minute)
	f.m.SweepAttachments(ctx)
	if live, _ := checkDisk(f.t, f.st, f.dir, true); live != len(f.want) {
		f.t.Fatalf("%d files on the disk, not %d", live, len(f.want))
	}
	if pathExists(f.m.assetsDir(f.in.ID) + ".back") {
		f.t.Fatal("the scratch directory was left")
	}
	f.readsAll()
}

func (f *diskBackFixture) undo(rel, commit, removal string) error {
	c, ok := f.h.Space.Assets().(space.AssetCleaner)
	if !ok {
		f.t.Fatalf("%T", f.h.Space.Assets())
	}
	_, err := c.Restore(ctx, []space.AssetRestore{{Rel: rel, Commit: commit, Removal: removal}}, "", gitstore.Identity{Name: "Bo", Email: "bo@example.test"}, gitstore.Identity{Name: "Bo", Email: "bo@example.test"})
	return err
}

func TestAttachmentsComeBackFromTheRepositoryToTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		// The same contents twice take room once; one that was removed can come back.
		f.add("again.png", "AAA")
		gone := f.add("gone.png", "GONE")
		id := gitstore.Identity{Name: "Bo", Email: "bo@example.test"}
		commit, err := f.h.Space.Assets().(backend).Remove(ctx, []string{below(gone)}, space.RemovedMarker+": 1\n", id, id)
		if err != nil || commit == "" {
			t.Fatal(commit, err)
		}
		delete(f.want, gone)
		f.tip = runGit(t, f.aRemote, "rev-parse", "main")

		f.start()
		f.back()
		a, err := os.Stat(f.fileOf(f.named("a.png")))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := os.Stat(f.fileOf(f.named("again.png"))); err != nil || !os.SameFile(a, b) {
			t.Fatalf("the same contents are there twice: %v", err)
		}

		// It is over: nothing moves out again by itself, and another move back has nothing to do.
		f.restart()
		f.onTheDisk()
		if v, started, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil || started {
			t.Fatalf("%+v %v %v", v, started, err)
		}
		if ids, err := store.PendingDiskMoves(ctx, st.Q()); err != nil || len(ids) != 0 {
			t.Fatalf("%v %v", ids, err)
		}
		if _, err := st.Q().Exec(ctx, `DELETE FROM jobs`); err != nil { // as when it is pruned
			t.Fatal(err)
		}
		f.m.startPendingMove(ctx, f.in.ID, f.user.ID, "")
		if _, err := store.LastJobOf(ctx, st.Q(), MoveKind, f.in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("they are moved out again: %v", err)
		}
		f.add("later.png", "LATER")
		f.onTheDisk()

		// What was removed in the repository, and what was removed on the disk before.
		rs, err := f.backend().Removals(ctx)
		if err != nil || len(rs) != 2 {
			t.Fatalf("%+v %v", rs, err)
		}
		for _, r := range rs {
			if err := f.undo(r.Rel, r.Commit, r.Removal); err != nil {
				t.Fatalf("%+v: %v", r, err)
			}
		}
		f.want[gone], f.want[f.removed] = "GONE", "REMOVED"
		f.onTheDisk()
		if err := f.undo(below(gone), commit, ""); !errors.Is(err, space.ErrExists) {
			t.Fatal(err)
		}

		// Without the repository all is as before.
		if err := f.m.DisconnectAssets(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		f.restart()
		f.onTheDisk()
	})
}

func TestAMoveBackAsksForRoomBeforeAnythingMoves(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var free atomic.Uint64
		free.Store(1 << 40)
		f := newDiskBack(t, st, func(o *Options) {
			o.DiskUsage = func(string) (uint64, uint64, bool) { return 1 << 41, free.Load(), true }
		})
		rows := len(attRows(t, st))
		refused := func(what string, is func(error) bool) {
			t.Helper()
			if _, started, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); started || !is(err) {
				t.Fatalf("%s: %v %v", what, started, err)
			}
			if n := len(attRows(t, st)); n != rows {
				t.Fatalf("%s: %d rows, not %d", what, n, rows)
			}
			f.inRepositoryStill()
		}
		free.Store(uint64(f.m.ReserveBytes()) + 11)
		refused("the disk", func(err error) bool { return errors.Is(err, ErrAttachmentsFull) })
		free.Store(1 << 40)
		f.m.SetReadOnly(ReadOnlyHooks{ToDisk: func(_ context.Context, _ string, extra int64, _ func(string) (int64, int64)) (*ReadOnly, error) {
			if extra <= 11 {
				return nil, nil
			}
			return &ReadOnly{Quota: "bytes", Scope: "tenant", Limit: 11}, nil
		}})
		var qe *QuotaError
		refused("the quota", func(err error) bool { return errors.As(err, &qe) })
		f.m.SetReadOnly(ReadOnlyHooks{})
		f.start()
		f.back()
	})
}

func TestADiskThatFillsDuringAMoveBack(t *testing.T) {
	defer smallBackGroups(1)()
	for _, db := range storetest.Backends() {
		t.Run(db, func(t *testing.T) {
			var free atomic.Uint64
			free.Store(1 << 40)
			f := newDiskBack(t, storetest.Open(t, db), func(o *Options) {
				o.DiskUsage = func(string) (uint64, uint64, bool) { return 1 << 41, free.Load(), true }
			})
			f.once("back-copied", func() error { free.Store(0); return nil })
			f.start()
			f.failed("insufficient_storage")
			f.inRepositoryStill()
			// What it had written is let go at once.
			pass(t, f.st, f.clk, 2*time.Minute)
			f.m.SweepAttachments(ctx)
			checkDisk(t, f.st, f.dir, true)
			f.restart()
			f.inRepositoryStill()
			free.Store(1 << 40)
			f.start()
			f.back()
		})
	}
}

func TestAMoveBackWaitsForTheNetwork(t *testing.T) {
	defer smallBackGroups(1)()
	for _, db := range storetest.Backends() {
		t.Run(db, func(t *testing.T) {
			f := newDiskBack(t, storetest.Open(t, db), func(o *Options) { o.AttachmentRetry = []time.Duration{} })
			// It goes in the middle of the files.
			f.once("back-copied", func() error {
				f.net.setFetch(func(dir string, _ []string) string {
					if strings.HasPrefix(dir, f.m.assetsDir(f.in.ID)) {
						return netGone
					}
					return ""
				})
				return nil
			})
			if c := f.m.AssetCache(); c != nil {
				c.DropSpace(f.in.ID)
			}
			f.start()
			f.waits(1)
			if v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.State != MoveCopying || v.Move.NotBefore.IsZero() || v.Move.FilesDone != 1 {
				t.Fatalf("%+v %v", v.Move, err)
			}
			f.net.setFetch(nil)
			f.inRepositoryStill()
			f.clock.pass()
			f.back()
		})
	}
}

func TestAStopAtEachStepOfAMoveBackLosesNothing(t *testing.T) {
	defer smallBackGroups(1)()
	for _, db := range storetest.Backends() {
		for _, step := range []string{"started", "back-copied", "back-copied-all", "back-switching", "back-checked", "back-switched"} {
			t.Run(db+"/"+step, func(t *testing.T) {
				f := newDiskBack(t, storetest.Open(t, db))
				hit := make(chan struct{})
				f.once(step, func() error { close(hit); return ErrMoveCrash })
				f.start()
				<-hit
				f.readsAll()
				f.at(nil)
				f.restart()
				f.readsAll()
				f.back()
			})
		}
	}
}

func TestChangesDuringTheSwitchOfAMoveBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		a := f.named("a.png")
		id := gitstore.Identity{Name: "Bo", Email: "bo@example.test"}
		// While it copies, the space goes on in its repository.
		f.once("back-copied-all", func() error {
			if _, err := f.h.Space.Assets().(backend).Remove(ctx, []string{below(a)}, space.RemovedMarker+": 1\n", id, id); err != nil {
				return err
			}
			f.add("copying.png", "COPYING")
			delete(f.want, a)
			f.tip = runGit(t, f.aRemote, "rev-parse", "main")
			f.once("back-checked", func() error {
				go func() {
					as, err := f.h.Space.PutAsset(space.Author{}, f.page, "during.png", []byte("DURING"))
					f.late <- lateUpload{as, err}
				}()
				time.Sleep(50 * time.Millisecond)
				return nil
			})
			return nil
		})
		f.start()
		up := <-f.late
		if up.err != nil {
			t.Fatal(up.err)
		}
		f.want[up.as.Rel] = "DURING"
		f.back()
	})
}

// Where it is not known whether the switch was made, nothing goes to the repository on a guess.
func TestAnUnknownPlaceIsAskedForBeforeARepositoryIsWritten(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		if err := store.EnterDisk(ctx, st.Q(), f.in.ID, "file://"+f.aRemote, nil, false, f.clk.Now()); err != nil {
			t.Fatal(err)
		}
		f.m.doubtPlace(f.in.ID)
		f.want = map[string]string{}
		f.add("new.png", "NEW")
		f.stays()
		if tip := runGit(t, f.aRemote, "rev-parse", "main"); tip != f.tip {
			t.Fatal("the upload went to the repository")
		}
	})
}

// A reader that was given the repository before the switch, and writes that waited for it,
// find the disk.
func TestTheRepositoryASpaceLeftLeadsToTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		old := f.h.Space.Assets().(backend)
		f.start()
		f.back()
		if err := f.m.DisconnectAssets(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		a := f.named("a.png")
		fl, _, err := old.Open(ctx, below(a))
		if err != nil {
			t.Fatal(err)
		}
		fl.Close()
		id := gitstore.Identity{Name: "Bo", Email: "bo@example.test"}
		if err := old.Put(ctx, []space.AssetFile{{Rel: strings.Replace(below(a), "a-", "z-", 1), Data: []byte("OLD")}}, id, id); err != nil {
			t.Fatal(err)
		}
		f.want[strings.Replace(a, "/a-", "/z-", 1)] = "OLD"
		if _, err := old.Remove(ctx, []string{below(a)}, "", id, id); err != nil {
			t.Fatal(err)
		}
		delete(f.want, a)
		f.onTheDisk()
	})
}

func TestASpaceComesToTheServerWithItsAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		if pl, err := f.m.PlanMove(ctx, f.in.ID, ModeServer); err != nil {
			t.Fatalf("%+v %v", pl, err)
		}
		j, err := f.m.StartStorageMove(ctx, MoveRequest{SpaceID: f.in.ID, To: ModeServer, By: f.user.ID})
		if err != nil {
			t.Fatal(err)
		}
		if j = waitJob(t, f.m, j.ID, ended); j.State != store.JobDone {
			t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
		}
		f.onTheDisk()
		for _, role := range []string{store.RoleContent, store.RoleAssets} {
			if _, err := store.GetRemote(ctx, st.Q(), f.in.ID, role); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s: %v", role, err)
			}
		}
		f.restart()
		f.onTheDisk()
	})
}

// The same on the way of the whole space to the server, stopped at each of its steps.
func TestAStopAtEachStepOfAMoveToTheServerLosesNothing(t *testing.T) {
	defer smallBackGroups(1)()
	for _, db := range storetest.Backends() {
		for _, step := range []string{"attachments-copied", "history", "switching", "attachments-back", "recorded"} {
			t.Run(db+"/"+step, func(t *testing.T) {
				var armed atomic.Bool
				hit := make(chan struct{})
				f := newDiskBack(t, storetest.Open(t, db), func(o *Options) {
					o.MoveHook = func(c context.Context, _, at string) error {
						if at != step || !armed.CompareAndSwap(true, false) {
							return nil
						}
						close(hit)
						<-c.Done()
						return ErrMoveCrash
					}
				})
				armed.Store(true)
				j, err := f.m.StartStorageMove(ctx, MoveRequest{SpaceID: f.in.ID, To: ModeServer, By: f.user.ID})
				if err != nil {
					t.Fatal(err)
				}
				<-hit
				at := store.AttachmentsGit
				if step == "recorded" {
					at = store.AttachmentsDisk
				}
				if p := f.place(); p != at {
					t.Fatal(p)
				}
				f.restart()
				f.readsAll()
				if j = waitJob(t, f.m, j.ID, ended); j.State != store.JobDone {
					t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
				}
				f.onTheDisk()
				if _, err := store.GetRemote(ctx, f.st.Q(), f.in.ID, store.RoleContent); !errors.Is(err, store.ErrNotFound) {
					t.Fatal(err)
				}
			})
		}
	}
}
