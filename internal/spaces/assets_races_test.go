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

// pushGate holds the first push into the attachment repository's directory of
// a space until its context ends, and then until the test lets it go, as a git
// that takes its time to die does.
type pushGate struct {
	*runner
	prefix    string
	armed     atomic.Bool
	running   atomic.Bool
	in        chan struct{} // closed when the push is held
	cancelled chan struct{} // closed when its context ended
	finish    chan struct{} // closed by the test to let it return
}

func newPushGate() *pushGate {
	return &pushGate{runner: &runner{}, in: make(chan struct{}), cancelled: make(chan struct{}), finish: make(chan struct{})}
}

func (g *pushGate) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "push" && g.prefix != "" &&
		strings.HasPrefix(cmd.Dir, g.prefix+string(os.PathSeparator)) && g.armed.CompareAndSwap(true, false) {
		g.running.Store(true)
		close(g.in)
		<-c.Done()
		close(g.cancelled)
		<-g.finish
		g.running.Store(false)
		return "", "fatal: the command was stopped", c.Err()
	}
	return g.runner.Run(c, cmd)
}

func within(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// Replacing the attachment repository closes the old one: an upload that is
// pushing then must have ended before the old directory is touched. It used
// to go on writing in it (its scratch repository), while the swap removed the
// directory and renamed the new one into its place.
func TestASwapWaitsForAnUploadThatIsRunning(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		gate := newPushGate()
		a := newAssetFixture(t, st, func(o *Options) { o.RemoteRunner = gate })
		defer a.h.Release()
		a.connectAssets()
		gate.prefix = a.m.assetsDir(a.in.ID)
		gate.armed.Store(true)
		var overlapped atomic.Bool
		reached := make(chan struct{}, 1)
		a.m.testHook = func(point string) {
			if point != "assets-swap" {
				return
			}
			if gate.running.Load() {
				overlapped.Store(true)
			}
			reached <- struct{}{}
		}
		upload := make(chan error, 1)
		go func() {
			_, err := a.h.Space.PutAsset(space.Author{}, pageA, "slow.png", []byte("SLOW"))
			upload <- err
		}()
		within(t, "the upload to be pushing", gate.in)
		swap := make(chan error, 1)
		go func() {
			_, err := a.m.ConnectAssets(ctx, a.h, fileTokenReq(a.aRemote))
			swap <- err
		}()
		// The swap has closed the repository once the push's context ends.
		within(t, "the swap to close the repository", gate.cancelled)
		// The push is still dying: the swap may not have gone on to the directory.
		select {
		case <-reached:
		case <-time.After(300 * time.Millisecond):
		}
		if overlapped.Load() {
			t.Error("the swap replaced the directory while an upload was still running in it")
		}
		close(gate.finish)
		if err := <-upload; err == nil {
			t.Error("the upload of the closed repository was answered as done")
		}
		if err := <-swap; err != nil {
			t.Fatalf("the swap: %v", err)
		}
		// The new repository is the space's, and takes uploads.
		after, err := a.h.Space.PutAsset(space.Author{}, pageA, "after.png", []byte("AFTER"))
		if err != nil {
			t.Fatalf("an upload after the swap: %v", err)
		}
		if !hasFile(t, a.aRemote, pageA+"/"+after.Name) {
			t.Fatalf("the attachment repository has %v", remoteFiles(t, a.aRemote))
		}
	})
}

// A swap that fails after the old repository was closed leaves the space with
// the old one, working: it used to be left with the closed repository, its
// directory gone.
func TestAFailedSwapLeavesTheOldRepositoryWorking(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		first, err := a.h.Space.PutAsset(space.Author{}, pageA, "first.png", []byte("FIRST"))
		if err != nil {
			t.Fatal(err)
		}
		a.m.testHook = func(point string) {
			if point == "assets-swap" {
				os.RemoveAll(a.m.assetsDir(a.in.ID) + ".new") // the rename in fails
			}
		}
		if _, err := a.m.ConnectAssets(ctx, a.h, fileTokenReq(a.aRemote)); err == nil {
			t.Fatal("the swap that could not rename went through")
		}
		a.m.testHook = nil
		if body, _, err := readAsset(t, a.h.Space, first.Rel); err != nil || body != "FIRST" {
			t.Fatalf("the earlier attachment: %q %v", body, err)
		}
		second, err := a.h.Space.PutAsset(space.Author{}, pageA, "second.png", []byte("SECOND"))
		if err != nil {
			t.Fatalf("an upload after the failed swap: %v", err)
		}
		if !hasFile(t, a.aRemote, pageA+"/"+second.Name) {
			t.Fatalf("the attachment repository has %v", remoteFiles(t, a.aRemote))
		}
		if exists(a.m.assetsDir(a.in.ID) + ".old") {
			t.Fatal("the old directory was left aside")
		}
		if v, err := a.m.AssetsRemote(ctx, a.h); err != nil || v.State != "ok" {
			t.Fatalf("%+v %v", v, err)
		}
	})
}

// The row is written after the new directory is in place. When that fails, the
// directory goes back: the next open must not find the new clone under the
// old row's address.
func TestAFailedRowWriteInASwapPutsTheOldDirectoryBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		other := filterBare(t)
		seedRemote(t, other, 1) // a repository with files, so that the clones differ
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		a.m.testHook = func(point string) {
			if point == "assets-swap-row" {
				cancel() // the write of the row fails
			}
		}
		if _, err := a.m.ConnectAssets(cctx, a.h, fileTokenReq(other)); err == nil {
			t.Fatal("the swap whose row could not be written went through")
		}
		a.m.testHook = nil
		row, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets)
		if err != nil || row.URL != "file://"+a.aRemote {
			t.Fatalf("%+v %v", row, err)
		}
		// As the next start would open it.
		a.m.forgetAssetRepo(a.in.ID)
		r, _, err := a.m.assetRepo(ctx, a.in.ID)
		if err != nil || r == nil {
			t.Fatalf("%v %v", r, err)
		}
		if n := r.Count(); n != 0 {
			t.Fatalf("the repository of the row has %d files of the one that was tried", n)
		}
		a.h.Space.SetAssets(backend{a.m, a.in.ID, r})
		as, err := a.h.Space.PutAsset(space.Author{}, pageA, "kept.png", []byte("KEPT"))
		if err != nil {
			t.Fatalf("an upload after the failed swap: %v", err)
		}
		if !hasFile(t, a.aRemote, pageA+"/"+as.Name) || hasFile(t, other, pageA+"/"+as.Name) {
			t.Fatalf("the upload went to %v, not to %v", remoteFiles(t, other), remoteFiles(t, a.aRemote))
		}
	})
}

// An upload that lands between the check of a disconnect and the detaching of
// the repository is in the repository: the disconnect is refused, and the
// space goes on with it. It used to delete the row and lose track of the file.
func TestADisconnectDoesNotLoseAnUploadThatLandsMeanwhile(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		var as space.Asset
		var upErr error
		a.m.testHook = func(point string) {
			if point == "assets-disconnect" {
				as, upErr = a.h.Space.PutAsset(space.Author{}, pageA, "late.png", []byte("LATE"))
			}
		}
		err := a.m.DisconnectAssets(ctx, a.h)
		a.m.testHook = nil
		if upErr != nil {
			t.Fatalf("the upload: %v", upErr)
		}
		if !errors.Is(err, ErrAssetsConflict) {
			t.Fatalf("the disconnect: %v", err)
		}
		if _, err := store.GetRemote(ctx, st.Q(), a.in.ID, store.RoleAssets); err != nil {
			t.Fatalf("the row: %v", err)
		}
		if body, _, err := readAsset(t, a.h.Space, as.Rel); err != nil || body != "LATE" {
			t.Fatalf("the attachment: %q %v", body, err)
		}
		// The repository is the space's again, and takes uploads.
		if _, err := a.h.Space.PutAsset(space.Author{}, pageA, "next.png", []byte("NEXT")); err != nil {
			t.Fatalf("an upload after the refused disconnect: %v", err)
		}
		if !hasFile(t, a.aRemote, pageA+"/"+as.Name) {
			t.Fatalf("the attachment repository has %v", remoteFiles(t, a.aRemote))
		}
	})
}
