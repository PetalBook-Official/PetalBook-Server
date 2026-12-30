package spaces

import (
	"errors"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// reads checks that the space gives the file with these contents, asked of the
// place it is kept in and not of the cache.
func (f *bucketFixture) reads(rel, data string) {
	f.t.Helper()
	f.m.AssetCache().DropSpace(f.in.ID)
	if body, _, err := readAsset(f.t, f.h.Space, rel); err != nil || body != data {
		f.t.Fatalf("%s reads %q %v, not %q", rel, body, err, data)
	}
}

// A delete the server gave up waiting for is done later by the bucket, when the
// same file has been added again.
func TestADeleteTheBucketMakesLateNeverTakesTheFileAddedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st, func(o *Options) { o.Bucket.RequestTimeout, o.Bucket.MaxAttempts = 300*time.Millisecond, 1 })
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		f.drop(rel)
		var once sync.Once
		goOn, began := make(chan struct{}), make(chan struct{})
		f.fake.OnDelete(func(string) {
			held := false
			once.Do(func() { held = true; close(began) })
			if held {
				<-goOn
			}
		})
		f.m.SweepAttachments(ctx)
		<-began
		if f.owed() != 1 {
			t.Fatalf("%d owed after a delete that was not answered", f.owed())
		}
		f.put("a.png", "AAA")
		close(goOn)
		time.Sleep(300 * time.Millisecond) // the bucket does it now
		f.reads(rel, "AAA")
		f.clk.Advance(2 * time.Second)
		f.waitDeleted()
		f.reads(rel, "AAA")
	})
}

// A file with other contents at the path of a removed one does not take the place
// of what the undo keeps.
func TestOtherContentsAtARemovedPathLeaveTheRemovedFile(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		who := gitstore.Identity{Name: "Bo"}
		put := func(data string) {
			t.Helper()
			if err := f.backend().Put(ctx, []space.AssetFile{{Rel: pageA + "/x.txt", Data: []byte(data)}}, who, who); err != nil {
				t.Fatal(err)
			}
		}
		rel := "assets/" + pageA + "/x.txt"
		put("ONE")
		if _, err := f.backend().Remove(ctx, []string{below(rel)}, "", who, who); err != nil {
			t.Fatal(err)
		}
		first, err := f.backend().Removals(ctx)
		if err != nil || len(first) != 1 {
			t.Fatal(first, err)
		}
		put("TWO")
		undo := []space.AssetRestore{{Rel: below(rel), Removal: first[0].Removal}}
		if _, err := f.backend().Restore(ctx, undo, "", who, who); !errors.Is(err, space.ErrExists) {
			t.Fatalf("the undo of a file that is there again: %v", err)
		}
		f.reads(rel, "TWO")
		f.clk.Advance(time.Minute)
		f.remove(rel)
		if _, err := f.backend().Restore(ctx, undo, "", who, who); err != nil {
			t.Fatalf("the first removal can not be undone: %v", err)
		}
		f.reads(rel, "ONE")
	})
}

// A device's files are on their way into the bucket when the space's move out of
// it ends: they are in the space then, or the device is told to send them again.
func TestADevicesUploadIsNotLeftInABucketTheSpaceHasLeft(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		f.put("first.png", "FIRST")
		stored, goOn := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f.fake.OnStored(func(string) { once.Do(func() { close(stored); <-goOn }) })
		rel := "assets/" + pageA + "/late.txt"
		sent := make(chan error, 1)
		go func() {
			sent <- f.h.Space.StoreAssets(ctx, space.Author{}, []space.AssetFile{{Rel: below(rel), Data: []byte("LATE")}})
		}()
		<-stored
		if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 50 && f.h.Space.Assets() != nil; i++ { // the end of the move, unless it waits for the upload
			time.Sleep(20 * time.Millisecond)
		}
		close(goOn)
		err := <-sent
		f.waitBack(MoveDone)
		if err != nil {
			if !isUnavailable(err) {
				t.Fatal(err)
			}
			return
		}
		if !hasFile(t, f.remote, rel) {
			t.Fatal("the device was told its file is stored, and the space does not have it")
		}
		f.reads(rel, "LATE")
	})
}

// A space with an attachment repository is not opened as one without while its
// row cannot be read.
func TestASpaceWhoseAttachmentRepositoryCannotBeReadIsNotOpened(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		defer a.h.Release()
		a.connectAssets()
		a.h.Space.SetAssets(nil) // as it is while it is being opened
		a.m.forgetAssetRepo(a.in.ID)
		readable := unreadable(t, st, "remotes")
		err := a.m.attachAssets(ctx, a.in.ID, a.h.Space)
		derr := a.m.Disconnect(ctx, a.h)
		readable()
		if !isUnavailable(err) {
			t.Errorf("opened with its attachments in %v: %v", a.h.Space.Assets(), err)
		}
		if derr == nil {
			t.Error("disconnected")
		}
	})
}

// Whether there is a bucket is not known: that is not the same as none.
func TestABucketThatCannotBeReadIsNotTakenForNone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		f.m.bk.mu.Lock()
		f.m.bk.has = 0 // as after a start
		f.m.bk.mu.Unlock()
		readable := unreadable(t, st, "site_bucket")
		defer readable()
		if _, _, err := f.m.newInBucket(ctx, "NEWSPACE01", true); !isUnavailable(err) {
			t.Errorf("a new space: %v", err)
		}
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); !isUnavailable(err) {
			t.Errorf("move: %v", err)
		}
	})
}

// The answer to a commit can be lost: what the space has is read again, whatever was
// said of the change.
func TestAChangeWhoseAnswerWasLostIsSeen(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		object := f.objects()[0].Object
		lost := errors.New("the connection was closed")
		err := f.backend().changing(ctx, func() error {
			if err := store.RemoveAttachments(ctx, st.Q(), f.in.ID, []string{object}, "Bo", "R1", f.clk.Now()); err != nil {
				return err
			}
			return lost
		}, func() { t.Error("taken for made") })
		if !errors.Is(err, lost) {
			t.Fatal(err)
		}
		if _, ok := f.backend().Lookup(below(rel)); ok {
			t.Fatal("a file that was removed is still shown")
		}
	})
}
