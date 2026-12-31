package spaces

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The move of attachments from the site's bucket into an attachment repository
// (Core's docs/api.md, "From the bucket to a repository").

type fromBucket struct {
	*bucketFixture
	bare    string
	want    map[string]string // the live files
	removed string            // a file removed before the move, in its 30 days
	gone    string            // its contents
	objects map[string]string // the object's key of every file, the removed one too

	stopAt  atomic.Pointer[string]
	stopped chan struct{}
	mu      sync.Mutex
	at      map[string]func() // run once at a step
}

// newFromBucket is a space with three attachments in the bucket and one removed.
func newFromBucket(t *testing.T, st *store.Store) *fromBucket {
	t.Helper()
	f := &fromBucket{stopped: make(chan struct{}, 1), at: map[string]func(){}}
	none := ""
	f.stopAt.Store(&none)
	f.bucketFixture = newBucketFixture(t, st, f.mod)
	if err := f.m.UseBucket(ctx, f.h); err != nil {
		t.Fatal(err)
	}
	f.want = f.uploadBeforeMove()
	as, err := f.h.Space.PutAsset(space.Author{}, pageB, "old.txt", []byte("OLD"))
	if err != nil {
		t.Fatal(err)
	}
	f.removed, f.gone = as.Rel, "OLD"
	f.objects = map[string]string{}
	for _, o := range f.bucketFixture.objects() {
		f.objects["assets/"+o.Path] = f.keyOf(o.Object)
	}
	f.remove(f.removed)
	// Read from the bucket itself, as after a long time.
	f.m.AssetCache().DropSpace(f.in.ID)
	f.bare = filterBare(t)
	return f
}

func (f *fromBucket) mod(o *Options) {
	o.AssetsHook = func(s string) error {
		f.mu.Lock()
		fn := f.at[s]
		delete(f.at, s)
		f.mu.Unlock()
		if fn != nil {
			fn()
		}
		if s == *f.stopAt.Load() {
			select {
			case f.stopped <- struct{}{}:
			default:
			}
			return errors.New("stopped at " + s)
		}
		return nil
	}
}

func (f *fromBucket) once(step string, fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.at[step] = fn
}

func (f *fromBucket) connect() {
	f.t.Helper()
	if _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.bare)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fromBucket) restart() {
	f.t.Helper()
	f.h.Release()
	f.m.Close()
	none := ""
	f.stopAt.Store(&none)
	f.m = f.rm.open(serving, bucketOptions, f.mod)
	h, err := f.m.Open(ctx, f.user, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	f.h = h
}

func (f *fromBucket) place() string {
	f.t.Helper()
	p, err := store.SpaceAttachments(ctx, f.st.Q(), f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// keptAll: every file, the removed one too, is in the bucket still, whole.
func (f *fromBucket) keptAll() {
	f.t.Helper()
	f.m.SweepAttachments(ctx)
	all := map[string]string{f.removed: f.gone}
	for rel, data := range f.want {
		all[rel] = data
	}
	for rel, data := range all {
		if f.objects[rel] == "" {
			continue // added during the move
		}
		if got, ok := f.fake.Object(f.objects[rel]); !ok || string(got) != data {
			f.t.Fatalf("%s: the object was deleted or changed", rel)
		}
	}
}

// keptAllBut is keptAll of every file but one.
func (f *fromBucket) keptAllBut(bad string) {
	f.t.Helper()
	key := f.objects[bad]
	delete(f.objects, bad)
	f.keptAll()
	f.objects[bad] = key
}

// inRepository: every live file is in the repository with its size and contents.
func (f *fromBucket) inRepository() {
	f.t.Helper()
	have := map[string]bool{}
	for _, rel := range remoteFiles(f.t, f.bare) {
		have[rel] = true
	}
	for rel, data := range f.want {
		at := strings.TrimPrefix(rel, "assets/")
		if !have[at] {
			f.t.Fatalf("%s is not in the repository", rel)
		}
		if got := runGit(f.t, f.bare, "cat-file", "blob", "main:"+at); got != data {
			f.t.Fatalf("%s in the repository has %d bytes, not %d", rel, len(got), len(data))
		}
		delete(have, at)
	}
	if len(have) != 0 {
		f.t.Fatalf("the repository has files the space has not: %v", have)
	}
}

// moved: the space is in its repository, the live objects go after the move, the
// removed one when its days end, and the server keeps no copy.
func (f *fromBucket) moved() {
	f.t.Helper()
	f.waitMove(MoveDone)
	if p := f.place(); p != store.AttachmentsGit {
		f.t.Fatalf("the space is in %q", p)
	}
	f.inRepository()
	for rel, data := range f.want {
		if body, _, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data {
			f.t.Fatalf("read %s: %v", rel, err)
		}
	}
	f.pass(2 * time.Minute)
	f.waitDeletedDue()
	for rel := range f.want {
		if key := f.objects[rel]; key != "" {
			if _, ok := f.fake.Object(key); ok {
				f.t.Fatalf("the object of %s was not deleted", rel)
			}
		}
	}
	if _, ok := f.fake.Object(f.objects[f.removed]); !ok {
		f.t.Fatal("the object of a removed file was deleted before its days ended")
	}
	f.noCopies()
}

// noCopies: nothing fetched for the move is left on the server.
func (f *fromBucket) noCopies() {
	f.t.Helper()
	scratch := filepath.Join(f.m.assetsDir(f.in.ID), ".git", "petalbook-scratch")
	if left, err := os.ReadDir(scratch); err == nil && len(left) > 0 {
		f.t.Fatalf("copies are left on the server: %d in %s", len(left), scratch)
	}
}

// waitDeletedDue sweeps until nothing that is due is left.
func (f *fromBucket) waitDeletedDue() {
	f.t.Helper()
	for range 20 {
		f.m.SweepAttachments(ctx)
		due, err := store.DueAttachments(ctx, f.st.Q(), store.AttachmentsBucket, f.clk.Now(), 100)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(due) == 0 {
			return
		}
		f.pass(2 * time.Second)
	}
	f.t.Fatal("deletes are still due")
}

func (f *fromBucket) waitMove(state string) *MoveView {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		v, err := f.m.AssetsRemote(ctx, f.h)
		if err == nil && v.Move != nil && v.Move.State == state {
			return v.Move
		}
		if time.Now().After(deadline) {
			if v != nil && v.Move != nil {
				var id, state, failed, row, used string
				err := f.st.Q().QueryRow(ctx, `SELECT j.id, j.state, j.failed, r.job_id, r.used FROM jobs j, remotes r WHERE j.kind = 'assets.move' AND r.space_id = j.subject AND r.role = 'assets'`).Scan(&id, &state, &failed, &row, &used)
				f.t.Log("job", id, state, failed, "row", row, used, err)
				f.t.Fatalf("the move did not reach %s: %+v in %q %v", state, *v.Move, f.place(), err)
			}
			f.t.Fatalf("the move did not reach %s: %+v %v", state, v, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fromBucket) awaitStop(step string) {
	f.t.Helper()
	select {
	case <-f.stopped:
	case <-time.After(20 * time.Second):
		v, err := f.m.AssetsRemote(ctx, f.h)
		f.t.Fatalf("the move never reached %s: %+v %v", step, v, err)
	}
}

func TestMovingFromTheBucketIntoARepository(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		f.connect()
		f.moved()
		defer f.h.Release()
		// The removed one is brought back into the repository, and its object goes.
		c := f.h.Space.Assets().(space.AssetCleaner)
		rs, err := c.Removals(ctx)
		if err != nil || len(rs) != 1 {
			t.Fatalf("%+v %v", rs, err)
		}
		if _, err := c.Restore(ctx, []space.AssetRestore{{Rel: below(f.removed), Removal: rs[0].Removal}}, "Restore", gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}, gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}); err != nil {
			t.Fatal(err)
		}
		f.want[f.removed] = f.gone
		f.inRepository()
		f.pass(time.Second)
		f.waitDeletedDue()
		if _, ok := f.fake.Object(f.objects[f.removed]); ok {
			t.Fatal("the object of a file that was brought back stays")
		}
	})
}

// The objects of removed files stay until their 30 days end.
func TestARemovedObjectStaysItsDaysAfterTheMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		f.connect()
		f.moved()
		defer f.h.Release()
		f.pass(29 * 24 * time.Hour)
		f.waitDeletedDue()
		if _, ok := f.fake.Object(f.objects[f.removed]); !ok {
			t.Fatal("deleted before 30 days")
		}
		f.pass(2 * 24 * time.Hour)
		f.waitDeletedDue()
		if _, ok := f.fake.Object(f.objects[f.removed]); ok {
			t.Fatal("kept after 30 days")
		}
	})
}

// A stop at any step loses nothing, deletes nothing early, and the next run ends
// the move.
func TestAStopAtEveryStepOfMovingFromTheBucket(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range []string{"started", "copied", "copied-all", "switching", "pushed", "checked", "left"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newFromBucket(t, st)
				f.stopAt.Store(&step)
				f.connect()
				f.awaitStop(step)
				if step != "left" {
					if p := f.place(); p != store.AttachmentsBucket {
						t.Fatalf("switched at %s: %q", step, p)
					}
					f.keptAll()
					for rel, data := range f.want {
						if body, _, err := readAsset(t, f.h.Space, rel); err != nil || body != data {
							t.Fatalf("read %s: %v", rel, err)
						}
					}
				}
				f.restart()
				f.moved()
				f.h.Release()
			})
		})
	}
}

// What a person does while the move runs ends up in the repository.
func TestChangesDuringTheMoveFromTheBucket(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range []string{"copied", "copied-all"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newFromBucket(t, st)
				var dropped string
				for rel := range f.want {
					if strings.HasSuffix(rel, ".png") {
						dropped = rel // the first by path is among those already copied
					}
				}
				f.once(step, func() {
					as, err := f.h.Space.PutAsset(space.Author{}, pageA, "new.txt", []byte("NEW"))
					if err != nil {
						t.Error(err)
						return
					}
					f.want[as.Rel] = "NEW"
					f.remove(dropped)
					delete(f.want, dropped)
					if err := f.restore(f.removed); err != nil {
						t.Error(err)
					}
					f.want[f.removed] = f.gone
				})
				f.connect()
				f.waitMove(MoveDone)
				defer f.h.Release()
				f.inRepository()
				for rel, data := range f.want {
					if body, _, err := readAsset(t, f.h.Space, rel); err != nil || body != data {
						t.Fatalf("read %s: %v", rel, err)
					}
				}
				f.pass(2 * time.Minute)
				f.waitDeletedDue()
				if _, ok := f.fake.Object(f.objects[dropped]); !ok {
					t.Fatal("the object of a file removed during the move was deleted before its days ended")
				}
			})
		})
	}
}

func TestTheBucketGoingAwayDuringTheMoveDeletesNothing(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		clock := &gateClock{}
		f.h.Release()
		f.rm.reopen(clock.options, serving, bucketOptions, f.mod)
		h, err := f.m.Open(ctx, f.user, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.h = h
		defer h.Release()
		f.once("copied", func() { f.fake.SetDown(true) })
		f.connect()
		j, err := store.LastJobOf(ctx, st.Q(), MoveKind, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		waitJob(t, f.m, j.ID, func(j *store.Job) bool { return ended(j) || waitsAgain(j) })
		if v := f.waitMove(MoveCopying); v.NotBefore.IsZero() {
			t.Fatalf("%+v", v)
		}
		f.fake.SetDown(false)
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
		clock.pass()
		f.moved()
	})
}

// An object that is not what was written is kept, and the move says which.
func TestAnObjectThatDoesNotMatchStopsTheMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		var bad string
		for rel := range f.want {
			if strings.HasSuffix(rel, ".pdf") {
				bad = rel
			}
		}
		good := f.want[bad]
		f.fake.Set(f.objects[bad], []byte(strings.Repeat("z", len(good))))
		f.connect()
		v := f.waitMove(MoveFailed)
		if v.Code != codeAttachmentMissing || v.Path != bad || !strings.Contains(v.Error, below(bad)) {
			t.Fatalf("%+v", v)
		}
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		if got, ok := f.fake.Object(f.objects[bad]); !ok || len(got) != len(good) {
			t.Fatal("the object was not kept")
		}
		// One cut short says the same.
		f.fake.Set(f.objects[bad], []byte(good[:len(good)-1]))
		f.keptAllBut(bad)
		if _, _, err := f.m.StartMove(ctx, f.h, "", ""); err != nil {
			t.Fatal(err)
		}
		if v := f.waitMove(MoveFailed); v.Code != codeAttachmentMissing || v.Path != bad || !strings.Contains(v.Error, below(bad)) {
			t.Fatalf("%+v", v)
		}
		// Put right, and started again.
		f.fake.Set(f.objects[bad], []byte(good))
		f.keptAll()
		if _, _, err := f.m.StartMove(ctx, f.h, "", ""); err != nil {
			t.Fatal(err)
		}
		f.moved()
	})
}

func TestAnotherFileInTheRepositoryKeepsTheSpaceInTheBucket(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		var at string
		for rel := range f.want {
			if strings.HasSuffix(rel, ".png") {
				at = below(rel)
			}
		}
		f.once("copied-all", func() { push(t, f.bare, at, "somebody else's") })
		f.connect()
		if v := f.waitMove(MoveFailed); v.Code != codeAttachmentsDiffer {
			t.Fatalf("%+v", v)
		}
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
	})
}

// A push refused for a file's size switches and deletes nothing, and names it.
func TestAPushRefusedForSizeKeepsTheBucket(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		hook := "#!/bin/sh\necho 'File exceeds the maximum file size' >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(f.bare, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		f.connect()
		v := f.waitMove(MoveFailed)
		if v.Code != codeAttachmentTooLarge || f.want[v.Path] == "" {
			t.Fatalf("%+v", v)
		}
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
	})
}

// A file over the platform's limit is named before anything is made or sent.
func TestAFileOverTheLimitIsNamedBeforeTheMove(t *testing.T) {
	old := platformFileLimit
	platformFileLimit = func(string, string) int64 { return 4000 }
	defer func() { platformFileLimit = old }()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		_, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.bare))
		var big *AttachmentsTooLargeError
		if !errors.As(err, &big) || big.Limit != 4000 || big.Count != 1 || len(big.Files) != 1 ||
			!strings.HasSuffix(big.Files[0].Path, ".pdf") || !strings.HasPrefix(big.Files[0].Path, "assets/") || big.Files[0].Bytes != 5004 {
			t.Fatalf("%v %+v", err, big)
		}
		if _, err := store.GetRemote(ctx, st.Q(), f.in.ID, store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a repository was connected: %v", err)
		}
		f.keptAll()
	})
}

// A space deleted while the move waits keeps its objects until it is purged.
func TestASpaceDeletedDuringTheMoveKeepsItsObjects(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		step := "copied"
		f.stopAt.Store(&step)
		f.connect()
		f.awaitStop(step)
		f.h.Release()
		if _, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
		f.m.Close()
		none := ""
		f.stopAt.Store(&none)
		f.m = f.rm.open(serving, bucketOptions, f.mod)
		waitFor(t, func() bool {
			n := 0
			err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE subject = ? AND state IN ('queued', 'running')`, f.in.ID).Scan(&n)
			return err == nil && n == 0
		})
		f.keptAll()
		if n, err := store.AttachmentDeletesOwed(ctx, st.Q(), store.AttachmentsBucket); err != nil || n != 0 {
			t.Fatalf("%d deletes are owed %v", n, err)
		}
	})
}

// A person who may not move the space any more ends the move, and nothing is
// switched or deleted.
func TestAMoverWhoIsGoneEndsTheMoveFromTheBucket(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		var gone atomic.Bool
		f.m.SetMoverCheck(func(context.Context, string, string, bool) (bool, error) { return !gone.Load(), nil })
		f.once("copied", func() { gone.Store(true) })
		req := fileTokenReq(f.bare)
		req.UserID = f.user.ID
		if _, err := f.m.ConnectAssets(ctx, f.h, req); err != nil {
			t.Fatal(err)
		}
		f.waitMove(MoveFailed)
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
	})
}

// A process that is really killed at each step (TestDiskMoveKillHelper) loses nothing.
func TestAKilledMoveFromTheBucketLosesNothing(t *testing.T) {
	defer assetrepoChunk(4)()
	for _, db := range storetest.Backends() {
		for _, at := range []string{"move-pending", "started", "copied", "copied-all", "switching", "pushed", "checked", "left", "sweep-deleted", "restored-from-disk"} {
			t.Run(db+"/"+at, func(t *testing.T) {
				target := storetest.Target(t, db, true)
				st, err := store.Open(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				f := newFromBucket(t, st)
				k := killedMove{Target: target, Dir: f.dir, Space: f.in.ID, ARemote: f.bare, At: at, Bucket: true}
				if at == "restored-from-disk" {
					f.connect()
					f.waitMove(MoveDone)
					k.Undo = below(f.removed)
				}
				k.Now = f.clk.Now()
				f.h.Release()
				f.m.Close()

				k.run(t)
				switch at {
				case "left", "sweep-deleted", "restored-from-disk":
				default:
					for rel, key := range f.objects {
						if _, ok := f.fake.Object(key); !ok {
							t.Fatalf("%s: deleted before the switch", rel)
						}
					}
				}
				if at == "restored-from-disk" {
					f.want[f.removed] = f.gone
				}
				none := ""
				f.stopAt.Store(&none)
				f.m = f.rm.open(serving, bucketOptions, f.mod)
				f.clk.Advance(time.Minute)
				h, err := f.m.Open(ctx, f.user, f.in.ID)
				if err != nil {
					t.Fatal(err)
				}
				f.h = h
				defer h.Release()
				f.waitMove(MoveDone)
				f.inRepository()
				for rel, data := range f.want {
					if body, _, err := readAsset(t, f.h.Space, rel); err != nil || body != data {
						t.Fatalf("read %s: %v", rel, err)
					}
				}
				f.noCopies()
				f.pass(2 * time.Minute)
				f.waitDeletedDue()
				if _, ok := f.fake.Object(f.objects[f.removed]); !ok && at != "restored-from-disk" {
					t.Fatal("the object of a removed file was deleted before its days ended")
				}
			})
		}
	}
}

// put stores data at rel, as an upload that puts a removed file's name to use again does.
func (f *fromBucket) put(rel, data string) error {
	return f.h.Space.Assets().Put(ctx, []space.AssetFile{{Rel: below(rel), Data: []byte(data)}}, gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}, gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"})
}

// A file replaced after it was copied is in the repository with its new contents.
func TestAFileChangedDuringTheMoveFromTheBucket(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range []string{"copied", "copied-all"} {
		t.Run(step, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newFromBucket(t, st)
				var rel string
				for r := range f.want {
					if strings.HasSuffix(r, ".png") {
						rel = r
					}
				}
				f.once(step, func() {
					f.remove(rel)
					if err := f.put(rel, "CHANGED"); err != nil {
						t.Error(err)
					}
					f.want[rel] = "CHANGED"
				})
				f.connect()
				f.waitMove(MoveDone)
				defer f.h.Release()
				f.inRepository()
			})
		})
	}
}

// Uploads and removals made while the move switches wait for it and are then made in
// the repository.
func TestChangesWhileTheMoveFromTheBucketSwitches(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		var gone string
		for r := range f.want {
			if strings.HasSuffix(r, ".png") {
				gone = r
			}
		}
		done := make(chan error, 2)
		f.once("pushed", func() {
			bk := f.backend()
			go func() { done <- f.put("assets/"+pageA+"/late.txt", "LATE") }()
			go func() {
				_, err := bk.Remove(ctx, []string{below(gone)}, "", gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}, gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"})
				done <- err
			}()
			select {
			case err := <-done:
				t.Errorf("a change did not wait for the switch: %v", err)
				done <- err
			case <-time.After(500 * time.Millisecond):
			}
		})
		f.connect()
		f.waitMove(MoveDone)
		defer f.h.Release()
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		delete(f.want, gone)
		f.want["assets/"+pageA+"/late.txt"] = "LATE"
		f.inRepository()
	})
}

// One that comes during the move and is over the limit is named, and nothing is switched.
func TestAFileOverTheLimitThatComesDuringTheMove(t *testing.T) {
	old := platformFileLimit
	platformFileLimit = func(string, string) int64 { return 6000 }
	defer func() { platformFileLimit = old }()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		rel := "assets/" + pageA + "/big.bin"
		f.once("copied", func() {
			if err := f.put(rel, strings.Repeat("B", 7000)); err != nil {
				t.Error(err)
			}
		})
		f.connect()
		v := f.waitMove(MoveFailed)
		if v.Code != codeAttachmentTooLarge || v.Path != rel || v.PathBytes != 7000 {
			t.Fatalf("%+v", v)
		}
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
	})
}

// A space in the bucket whose move has not started yet cannot be moved back into its files
// while it has a repository to go to; taking the repository away leaves it where it was.
func TestARepositoryThatWaitsCanBeDisconnected(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		defer f.h.Release()
		f.fake.SetDown(false)
		hook := "#!/bin/sh\necho 'File exceeds the maximum file size' >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(f.bare, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		f.connect()
		f.waitMove(MoveFailed)
		if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); err == nil {
			t.Fatal("moved back with a repository connected")
		}
		if err := f.m.DisconnectAssets(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		if p := f.place(); p != store.AttachmentsBucket {
			t.Fatalf("%q", p)
		}
		f.keptAll()
		for rel, data := range f.want {
			if body, _, err := readAsset(t, f.h.Space, rel); err != nil || body != data {
				t.Fatalf("read %s: %v", rel, err)
			}
		}
	})
}

// A bucket that breaks off inside an object is away: the move waits and goes on.
func TestABucketThatBreaksInsideAnObjectIsWaitedFor(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		clock := &gateClock{}
		f.h.Release()
		f.rm.reopen(clock.options, serving, bucketOptions, f.mod)
		h, err := f.m.Open(ctx, f.user, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.h = h
		defer h.Release()
		f.fake.FailGets(&conntest.FileFaults{Cut: true, CutAfter: 1})
		f.connect()
		j, err := store.LastJobOf(ctx, st.Q(), MoveKind, f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j := waitJob(t, f.m, j.ID, func(j *store.Job) bool { return ended(j) || waitsAgain(j) }); ended(j) {
			t.Fatalf("the move ended %s: %q %+v", j.State, j.Error, j.Failed)
		}
		f.fake.FailGets(nil)
		f.keptAll()
		clock.pass()
		f.moved()
	})
}
