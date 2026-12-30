package spaces

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A delete the bucket owes never takes an object the space has at that moment,
// and a space whose place cannot be read is not taken for one that keeps its
// attachments itself.

// newLiveFixture is a bucket fixture whose space is placed in the bucket.
func newLiveFixture(t *testing.T, st *store.Store, mod ...func(*Options)) *bucketFixture {
	t.Helper()
	f := newBucketFixture(t, st, mod...)
	if err := f.m.UseBucket(ctx, f.h); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *bucketFixture) put(name, data string) string {
	f.t.Helper()
	as, err := f.h.Space.PutAsset(space.Author{}, pageA, name, []byte(data))
	if err != nil {
		f.t.Fatal(err)
	}
	return as.Rel
}

func (f *bucketFixture) backend() bucketBackend {
	f.t.Helper()
	bk, err := f.m.bucketBackendOf(ctx, f.in.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return bk
}

func below(rel string) string { return strings.TrimPrefix(rel, "assets/") }

// remove is what a cleanup does: the object stays for the days of the undo.
func (f *bucketFixture) remove(rel string) {
	f.t.Helper()
	if _, err := f.backend().Remove(ctx, []string{below(rel)}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{}); err != nil {
		f.t.Fatal(err)
	}
}

// drop takes the file off the space's table and queues the delete of its object at once.
func (f *bucketFixture) drop(rel string) {
	f.t.Helper()
	if err := f.st.Tx(ctx, func(q store.Q) error {
		return store.RemoveBucketObjects(ctx, q, f.in.ID, []string{below(rel)}, []string{f.key(rel)}, f.clk.Now())
	}); err != nil {
		f.t.Fatal(err)
	}
	f.backend().t.drop([]string{below(rel)})
}

func (f *bucketFixture) inBucket(rel, data string) {
	f.t.Helper()
	if got, ok := f.fake.Object(f.key(rel)); !ok || string(got) != data {
		f.t.Fatalf("the object of %s, which the space has, is gone from the bucket: %v", rel, f.fake.Keys())
	}
}

func (f *bucketFixture) owed() int {
	f.t.Helper()
	n, err := store.BucketDeletesOwed(ctx, f.st.Q())
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestAFileAddedAgainOutlivesTheDaysOfItsRemoval(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		again, gone := f.put("again.png", "AGAIN"), f.put("gone.png", "GONE")
		f.remove(again)
		f.remove(gone)
		f.put("again.png", "AGAIN")
		if rs, err := f.backend().Removals(ctx); err != nil || len(rs) != 1 || rs[0].Rel != below(gone) {
			t.Errorf("the removed: %+v %v", rs, err)
		}
		f.clk.Advance(31 * 24 * time.Hour)
		f.waitDeleted()
		f.inBucket(again, "AGAIN")
		if f.fake.Has(f.key(gone)) {
			t.Fatal("the file that stayed removed is still in the bucket")
		}
	})
}

// Both rows, as a server that did not drop the removed one left them.
func TestARemovalLeftBesideTheFileDoesNotDeleteIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("both.png", "BOTH")
		if _, err := st.Q().Exec(ctx, `INSERT INTO bucket_removed(space_id, path, bytes, blob_id, created, removed_at) SELECT space_id, path, bytes, blob_id, created, created FROM bucket_objects`); err != nil {
			t.Fatal(err)
		}
		f.clk.Advance(31 * 24 * time.Hour)
		f.waitDeleted()
		f.inBucket(rel, "BOTH")
	})
}

func TestAnOwedDeleteSparesTheFileUploadedAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel, gone := f.put("a.png", "AAA"), f.put("b.png", "BBB")
		f.drop(rel)
		f.drop(gone)
		f.fake.FailDeletes(100) // the first try fails, the file comes back, then it is tried again
		f.m.RunBucketDeletes(ctx)
		if f.owed() != 2 {
			t.Fatalf("%d owed", f.owed())
		}
		f.put("a.png", "AAA")
		f.fake.FailDeletes(0)
		f.clk.Advance(2 * time.Second)
		f.waitDeleted()
		f.inBucket(rel, "AAA")
		if f.fake.Has(f.key(gone)) {
			t.Fatal("the delete that was owed was not made")
		}
	})
}

// Removed again with an older delete still owed: the days of the undo hold.
func TestAnOwedDeleteSparesARemovedFileThatCanBeRestored(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		f.drop(rel)
		f.put("a.png", "AAA")
		f.remove(rel)
		f.waitDeleted()
		if _, err := f.backend().Restore(ctx, []space.AssetRestore{{Rel: below(rel)}}, "", gitstore.Identity{}, gitstore.Identity{}); err != nil {
			t.Fatal(err)
		}
		f.inBucket(rel, "AAA")
	})
}

func TestTheDeletesOfAMoveBackSpareTheNextMoveIn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		want := f.uploadBeforeMove()
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil {
			t.Fatal(err)
		}
		f.waitMove(MoveDone)
		f.fake.Set("pb/"+f.in.ID+"/orphan", []byte("x"))
		f.fake.FailDeletes(1 << 20) // the bucket does not make the deletes of the move back yet
		if _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); err != nil {
			t.Fatal(err)
		}
		f.waitBack(MoveDone)
		if _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for v, err := f.m.AssetsRemote(ctx, f.h); err != nil || v.Move == nil || v.Move.Direction != MoveIn || v.Move.State != MoveDone; v, err = f.m.AssetsRemote(ctx, f.h) {
			if time.Now().After(deadline) {
				t.Fatalf("%+v %v", v, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if f.owed() != 1 {
			t.Fatalf("%d owed", f.owed())
		}
		f.fake.FailDeletes(0)
		f.clk.Advance(2 * time.Second)
		f.waitDeleted()
		for rel, data := range want {
			f.inBucket(rel, data)
		}
		if f.fake.Has("pb/" + f.in.ID + "/orphan") {
			t.Fatal("an object no row names was left under the prefix")
		}
	})
}

// The delete is on its way to the bucket when the file is uploaded again.
func TestAnUploadWaitsForTheDeleteOfItsObject(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		f.drop(rel)
		started, goOn, stored := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
		f.fake.OnDelete(func(string) { close(started); <-goOn })
		f.fake.OnStored(func(string) { stored <- struct{}{} })
		swept, put := make(chan struct{}), make(chan error, 1)
		go func() { defer close(swept); f.m.RunBucketDeletes(ctx) }()
		<-started
		go func() {
			_, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.png", []byte("AAA"))
			put <- err
		}()
		select {
		case <-stored: // written under a delete that has not ended
		case <-time.After(300 * time.Millisecond):
		}
		close(goOn)
		<-swept
		if err := <-put; err != nil {
			t.Fatal(err)
		}
		f.inBucket(rel, "AAA")
	})
}

// The object is written and its row is not when the delete comes to be made.
func TestADeleteIsPutOffWhileItsObjectIsUploaded(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"object", "prefix"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newLiveFixture(t, st)
				defer f.h.Release()
				rel := f.put("a.png", "AAA")
				f.drop(rel)
				if kind == "prefix" {
					if err := st.Tx(ctx, func(q store.Q) error {
						if err := store.BucketDeleteDone(ctx, q, f.key(rel)); err != nil {
							return err
						}
						return store.QueueBucketDelete(ctx, q, "pb/"+f.in.ID+"/", "prefix", f.clk.Now())
					}); err != nil {
						t.Fatal(err)
					}
				}
				stored, goOn := make(chan struct{}), make(chan struct{})
				f.fake.OnStored(func(string) { close(stored); <-goOn })
				put := make(chan error, 1)
				go func() {
					_, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.png", []byte("AAA"))
					put <- err
				}()
				<-stored
				f.m.RunBucketDeletes(ctx)
				if f.owed() != 1 {
					t.Errorf("%d owed while the upload runs", f.owed())
				}
				close(goOn)
				if err := <-put; err != nil {
					t.Fatal(err)
				}
				f.clk.Advance(2 * time.Second)
				f.waitDeleted()
				f.inBucket(rel, "AAA")
			})
		})
	}
}

// unreadable makes the database fail every read of the table until the
// returned function is called.
func unreadable(t *testing.T, st *store.Store, table string) (readable func()) {
	t.Helper()
	rename := func(from, to string) {
		t.Helper()
		if _, err := st.Q().Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
			t.Fatal(err)
		}
	}
	rename(table, table+"_away")
	return func() { t.Helper(); rename(table+"_away", table) }
}

// A space in the bucket is not opened while the database does not say so: its
// uploads would be committed to the repository of its pages.
func TestASpaceWhosePlaceCannotBeReadIsNotOpened(t *testing.T) {
	t.Parallel()
	for _, table := range []string{"space_buckets", "bucket_objects"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newLiveFixture(t, st)
				f.h.Release()
				f.m.Close()
				f.m = f.open(bucketOptions)
				readable := unreadable(t, st, table)
				h, err := f.m.Open(ctx, f.user, f.in.ID)
				if err == nil {
					as, perr := h.Space.PutAsset(space.Author{}, pageA, "a.png", []byte("AAA"))
					h.Release()
					t.Fatalf("opened; an upload answered %v and is in the repository of the pages: %v", perr, hasFile(t, f.remote, as.Rel))
				}
				if !isUnavailable(err) {
					t.Fatalf("%v", err)
				}
				readable()
				if f.h, err = f.m.Open(ctx, f.user, f.in.ID); err != nil {
					t.Fatal(err)
				}
				defer f.h.Release()
				rel := f.put("a.png", "AAA")
				f.inBucket(rel, "AAA")
				if hasFile(t, f.remote, rel) {
					t.Fatal("the attachment went to the repository of the pages")
				}
			})
		})
	}
}

// Whatever asks where the attachments are fails while that cannot be read.
func TestNothingIsDecidedWhileThePlaceCannotBeRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		readable := unreadable(t, st, "space_buckets")
		defer readable()
		for name, ask := range map[string]func() error{
			"disconnect":        func() error { return f.m.Disconnect(ctx, f.h) },
			"connect":           func() error { _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.aRemote)); return err },
			"move out":          func() error { _, _, err := f.m.StartMoveTo(ctx, f.h, ToRepository, "", ""); return err },
			"move back":         func() error { _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); return err },
			"move to server":    func() error { _, err := f.m.PlanMove(ctx, f.in.ID, ModeServer); return err },
			"the view":          func() error { _, err := f.m.AssetsRemote(ctx, f.h); return err },
			"evict":             func() error { return f.m.verifyAssets(ctx, f.in.ID) },
			"size":              func() error { _, err := f.m.bucketBytes(ctx, f.in.ID); return err },
			"public file":       func() error { _, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel); return err },
			"public file apart": func() error { _, _, _, err := f.m.PublicPasser(ctx, f.in.ID, rel); return err },
			"list":              func() error { _, err := f.m.List(ctx, f.user.ID); return err },
		} {
			f.m.forgetBucketPlaced(f.in.ID)
			if err := ask(); !isUnavailable(err) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if _, _, ok := f.m.PublicAssetID(ctx, f.in.ID, rel); ok || f.m.PublicAssetAtHand(ctx, f.in.ID, rel) {
			t.Error("a file of the public pages is told of")
		}
	})
}

// An open space that cannot be given the bucket is not placed in it.
func TestASpaceIsNotPlacedWhenItsTableCannotBeRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		readable := unreadable(t, st, "bucket_objects")
		err := f.m.UseBucket(ctx, f.h)
		readable()
		if err == nil {
			t.Error("placed")
		}
		if sb, err := store.GetSpaceBucket(ctx, st.Q(), f.in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%+v %v", sb, err)
		}
	})
}

// The list of the spaces placed that was read before a space was placed, and
// comes to be kept after it, does not say that the space is not. Not parallel: the
// hook is the package's.
func TestASpacePlacedWhileThePlacesAreReadIsKnown(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		f.m.forgetBucketPlaced(f.in.ID)
		var once sync.Once
		testHookPlacesRead = func(m *Manager) {
			if m != f.m {
				return
			}
			once.Do(func() {
				if err := f.m.UseBucket(ctx, f.h); err != nil {
					t.Error(err)
				}
			})
		}
		defer func() { testHookPlacesRead = nil }()
		if _, err := f.m.bucketPlaced(ctx, f.in.ID); err != nil {
			t.Fatal(err)
		}
		if sb, err := f.m.bucketActive(ctx, f.in.ID); err != nil || sb == nil {
			t.Fatalf("a space in the bucket is taken for one that is not: %+v %v", sb, err)
		}
	})
}
