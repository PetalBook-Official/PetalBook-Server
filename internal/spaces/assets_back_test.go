package spaces

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Moving the attachments back from the attachment repository into assets/ of
// the space (docs/api.md "POST …/remote/assets/move-back").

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

// everyAttachmentIsInTheSpace checks that each is in the space's repository,
// in its work tree, and read from assets/ (no tag: not from the repository).
func everyAttachmentIsInTheSpace(t *testing.T, a *assetFixture, want map[string]string) {
	t.Helper()
	for rel, data := range want {
		if !hasFile(t, a.remote, rel) {
			t.Fatalf("%s is not in the space's repository", rel)
		}
		if id := runGit(t, a.remote, "rev-parse", "main:"+rel); id != gitstore.BlobID([]byte(data)) {
			t.Fatalf("%s has other contents in the space's repository", rel)
		}
		body, etag, err := readAsset(t, a.h.Space, rel)
		if err != nil || body != data || etag != "" {
			t.Fatalf("%s: %v etag %q", rel, err, etag)
		}
	}
}

func TestMovingAttachmentsBackIntoTheSpace(t *testing.T) {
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
		everyAttachmentIsInTheSpace(t, a, want)
		if gi := runGit(t, a.remote, "cat-file", "-p", "main:.gitignore"); strings.Contains(gi, "/assets/") {
			t.Fatalf(".gitignore: %q", gi)
		}
		for rel := range want {
			if _, err := os.Stat(filepath.Join(a.root(a.in.ID), filepath.FromSlash(rel))); err != nil {
				t.Fatalf("%s is not on disk: %v", rel, err)
			}
		}
		// The space stopped using the repository, which is untouched.
		if a.h.Space.Assets() != nil {
			t.Fatal("the space still uses the attachment repository")
		}
		if got := runGit(t, a.aRemote, "rev-parse", "main"); got != aTip {
			t.Fatal("the attachment repository was changed")
		}
		if a.m.AssetBytes(a.in.ID) != 0 {
			t.Fatal("the attachment cache of the space was not dropped")
		}
		if a.m.AssetsMode(ctx, a.in.ID) != "space" {
			t.Fatal("the space's attachments are not its own")
		}
		// New uploads go into the space.
		as, err := a.h.Space.PutAsset(space.Author{}, pageA, "after.txt", []byte("AFTER"))
		if err != nil || !hasFile(t, a.remote, as.Rel) || hasFile(t, a.aRemote, pageA+"/"+as.Name) {
			t.Fatalf("%+v %v", as, err)
		}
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
		if h.Space.Assets() != nil {
			t.Fatal("the repository is used again after a restart")
		}
		everyAttachmentIsInTheSpace(t, a, want)
		if err := a.m.DisconnectAssets(ctx, a.h); err != nil {
			t.Fatalf("disconnecting after the move back: %v", err)
		}
		if _, err := a.m.AssetsRemote(ctx, a.h); !errors.Is(err, ErrNoAssets) {
			t.Fatalf("%v", err)
		}
		everyAttachmentIsInTheSpace(t, a, want)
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
		everyAttachmentIsInTheSpace(t, a, want)
	})
}

// Uploads that arrive while the files are copied go to the attachment
// repository, and are in assets/ of the space by the switch.
func TestUploadsWhileMovingBackArriveInTheSpace(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var a *assetFixture
		var during string
		done := make(chan struct{})
		var once sync.Once
		fx, want := movedInFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				if s != "back-copied-all" {
					return nil
				}
				var err error
				once.Do(func() {
					// The files are copied; the switch has not begun: this goes to the repository.
					as, perr := a.h.Space.PutAsset(space.Author{}, pageB, "during.txt", []byte("DURING"))
					if perr != nil {
						err = perr
						return
					}
					during = as.Rel
					close(done)
				})
				return err
			}
		})
		a = fx
		defer a.h.Release()
		if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the copy never ended")
		}
		a.waitBack(MoveDone)
		if !hasFile(t, a.aRemote, strings.TrimPrefix(during, "assets/")) {
			t.Fatal("the upload during the copy did not go to the attachment repository")
		}
		want[during] = "DURING"
		everyAttachmentIsInTheSpace(t, a, want)
	})
}

// A stop or a crash at any step leaves the move to go on at the next start,
// and loses nothing.
func TestACrashAtEveryStepOfMovingAttachmentsBackLosesNone(t *testing.T) {
	steps := []string{"back-copied", "back-copied-all", "back-switching", "back-switch-held", "back-switch-committed", "back-switch-pushed"}
	t.Cleanup(assetrepoChunk(1500))
	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				var crash string
				crashed := make(chan struct{}, 1)
				a, want := movedInFixture(t, st, func(o *Options) {
					o.AssetsHook = func(s string) error {
						if s == crash {
							select {
							case crashed <- struct{}{}:
							default:
							}
							return errors.New("crash at " + s)
						}
						return nil
					}
				})
				crash = step
				if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil {
					t.Fatal(err)
				}
				select {
				case <-crashed:
				case <-time.After(20 * time.Second):
					t.Fatalf("the move back never reached %s", step)
				}
				// Whatever is on the remotes is whole, and the attachment
				// repository still has everything.
				for rel, data := range want {
					if id := runGit(t, a.aRemote, "rev-parse", "main:"+strings.TrimPrefix(rel, "assets/")); id != gitstore.BlobID([]byte(data)) {
						t.Fatalf("%s: the attachment repository lost it", rel)
					}
				}
				row, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets)
				if err != nil || row.JobID == "" {
					t.Fatalf("%+v %v", row, err)
				}
				a.h.Release()
				a.m.Close()
				if j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), row.JobID); err != nil || j.State != store.JobQueued {
					t.Fatalf("after a crash at %s and a stop: %+v %v", step, j, err)
				}
				crash = ""
				m2 := a.open(serving)
				h, err := m2.Open(ctx, a.user, a.in.ID)
				if err != nil {
					t.Fatalf("the space does not open after a crash at %s: %v", step, err)
				}
				defer h.Release()
				a.m, a.h = m2, h
				a.waitBack(MoveDone)
				everyAttachmentIsInTheSpace(t, a, want)
				if _, err := h.Space.PutAsset(space.Author{}, pageB, "after.txt", []byte("AFTER")); err != nil {
					t.Fatalf("not writable after a crash at %s: %v", step, err)
				}
				if st, _ := h.Space.Remote(); st.State != "ok" {
					t.Fatalf("remote %+v", st)
				}
			})
		})
	}
}

// A failure before the switch changes nothing in how the space reads its
// attachments, and the move goes on from the commits that were pushed.
func TestAFailureBeforeTheSwitchLeavesReadsOnTheRepository(t *testing.T) {
	t.Cleanup(assetrepoChunk(1500))
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var hook atomic.Pointer[func(string) error]
		a, want := movedInFixture(t, st, func(o *Options) {
			o.AssetsHook = func(s string) error {
				if f := hook.Load(); f != nil {
					return (*f)(s)
				}
				return nil
			}
		})
		defer a.h.Release()
		for rel := range want { // all cached, so that they read without the network
			readAsset(t, a.h.Space, rel)
		}
		// The space's own remote disappears after the first commit.
		hidden := a.remote + ".away"
		var away atomic.Bool
		f := func(s string) error {
			if s == "back-copied" && away.CompareAndSwap(false, true) {
				return os.Rename(a.remote, hidden)
			}
			return nil
		}
		hook.Store(&f)
		if _, _, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil {
			t.Fatal(err)
		}
		mv := a.waitBack(MoveFailed)
		if mv.Error == "" {
			t.Fatalf("%+v", mv)
		}
		if a.h.Space.Assets() == nil {
			t.Fatal("the space does not read from the attachment repository any more")
		}
		for rel, data := range want {
			body, etag, err := readAsset(t, a.h.Space, rel)
			if err != nil || body != data || etag == "" {
				t.Fatalf("%s: %v etag %q", rel, err, etag)
			}
		}
		if a.m.AssetsMode(ctx, a.in.ID) != "repository" {
			t.Fatal("the space does not count as on the repository")
		}
		if err := a.m.DisconnectAssets(ctx, a.h); !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("%v", err)
		}
		// The remote is back: the move goes on from what was pushed.
		if err := os.Rename(hidden, a.remote); err != nil {
			t.Fatal(err)
		}
		if _, started, err := a.m.StartMoveBack(ctx, a.h, "", ""); err != nil || !started {
			t.Fatalf("%v %v", started, err)
		}
		a.waitBack(MoveDone)
		everyAttachmentIsInTheSpace(t, a, want)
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
		if err != nil || !bytes.Equal([]byte(body), want) || etag != "" {
			t.Fatalf("%v etag %q", err, etag)
		}
	})
}
