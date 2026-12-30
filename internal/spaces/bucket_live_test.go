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

// A delete never takes an object the space has at that moment, and a space whose
// place cannot be read is not taken for one that keeps its attachments itself.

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

func (f *bucketFixture) restore(rel string) error {
	_, err := f.backend().Restore(ctx, []space.AssetRestore{{Rel: below(rel)}}, "", gitstore.Identity{Name: "Bo"}, gitstore.Identity{})
	return err
}

// drop gives the file up, to be deleted at once.
func (f *bucketFixture) drop(rel string) {
	f.t.Helper()
	f.key(rel) // remembered
	if _, err := f.st.Q().Exec(ctx, `UPDATE attachments SET state = 'deleting', due = ? WHERE space_id = ? AND path = ? AND state = 'live'`, f.clk.Now().UnixMilli(), f.in.ID, below(rel)); err != nil {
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
		old := f.key(again)
		f.remove(again)
		f.remove(gone)
		f.put("again.png", "AGAIN")
		if rs, err := f.backend().Removals(ctx); err != nil || len(rs) != 2 { // the space leaves out the one that has a file again
			t.Errorf("the removed: %+v %v", rs, err)
		}
		if err := f.restore(again); !errors.Is(err, space.ErrExists) {
			t.Errorf("the undo of a file that is there again: %v", err)
		}
		f.pass(31 * 24 * time.Hour)
		f.waitDeleted()
		f.inBucket(again, "AGAIN")
		f.reads(again, "AGAIN")
		if f.fake.Has(old) || f.fake.Has(f.key(gone)) || len(f.fake.Keys()) != 1 {
			t.Fatalf("what stayed removed is still in the bucket: %v", f.fake.Keys())
		}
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
		old := f.key(rel)
		f.fake.FailDeletes(100) // the first try fails, the file comes back, then it is tried again
		f.m.SweepAttachments(ctx)
		if f.owed() != 2 {
			t.Fatalf("%d owed", f.owed())
		}
		f.put("a.png", "AAA")
		f.fake.FailDeletes(0)
		f.clk.Advance(2 * time.Second)
		f.waitDeleted()
		f.inBucket(rel, "AAA")
		if f.fake.Has(f.key(gone)) || f.fake.Has(old) {
			t.Fatal("the deletes that were owed were not made")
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
		if f.owed() != len(want) {
			t.Fatalf("%d owed", f.owed())
		}
		f.fake.FailDeletes(0)
		f.clk.Advance(2 * time.Second)
		f.waitDeleted()
		for rel, data := range want {
			f.inBucket(rel, data)
		}
		if len(f.fake.Keys()) != len(want) {
			t.Fatalf("the objects of the time before were left: %v", f.fake.Keys())
		}
	})
}

// The delete is on its way to the bucket when the file is uploaded again: another
// object, so neither waits for the other.
func TestAnUploadGoesOnBesideTheDeleteOfTheSameFile(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		f.drop(rel)
		started, goOn := make(chan struct{}), make(chan struct{})
		f.fake.OnDelete(func(string) { close(started); <-goOn })
		swept := make(chan struct{})
		go func() { defer close(swept); f.m.SweepAttachments(ctx) }()
		<-started
		f.put("a.png", "AAA")
		close(goOn)
		<-swept
		f.inBucket(rel, "AAA")
		if len(f.fake.Keys()) != 1 {
			t.Fatalf("%v", f.fake.Keys())
		}
	})
}

// An upload that takes longer than its row's day is not swept from under it, and
// one that nobody is at any more is.
func TestTheSweeperPassesOverAnUploadUnderWay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		stored, goOn := make(chan struct{}), make(chan struct{})
		f.fake.OnStored(func(string) { close(stored); <-goOn })
		put := make(chan error, 1)
		go func() {
			_, err := f.h.Space.PutAsset(space.Author{}, pageA, "a.png", []byte("AAA"))
			put <- err
		}()
		<-stored
		f.pass(25 * time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 0 || len(f.fake.Keys()) != 1 {
			t.Errorf("%d deleted while the upload runs", n)
		}
		close(goOn)
		if err := <-put; err != nil {
			t.Fatal(err)
		}
		f.fake.OnStored(nil)
		f.pass(25 * time.Hour)
		f.waitDeleted()
		if len(f.fake.Keys()) != 1 || len(f.objects()) != 1 {
			t.Fatalf("%v %+v", f.fake.Keys(), f.objects())
		}
		f.fake.WrongETag(true)
		if _, err := f.h.Space.PutAsset(space.Author{}, pageA, "b.png", []byte("BBB")); !isUnavailable(err) {
			t.Fatal(err)
		}
		if f.m.SweepAttachments(ctx); len(f.fake.Keys()) != 2 {
			t.Fatal("an upload the bucket may still be at was deleted at once")
		}
		f.pass(25 * time.Hour)
		if n, _ := f.m.SweepAttachments(ctx); n != 1 || len(f.fake.Keys()) != 1 {
			t.Fatalf("%d deleted, left %v", n, f.fake.Keys())
		}
	})
}

// With a clock that jumped nothing is deleted for a day.
func TestNothingIsDeletedAfterTheClockJumped(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newLiveFixture(t, st)
		defer f.h.Release()
		rel := f.put("a.png", "AAA")
		key := f.key(rel)
		f.m.SweepAttachments(ctx)
		f.remove(rel)
		f.clk.Advance(40 * 24 * time.Hour)
		if n, again := f.m.SweepAttachments(ctx); n != 0 || again < 23*time.Hour || !f.fake.Has(key) {
			t.Fatalf("%d deleted, again in %s", n, again)
		}
		f.clk.Advance(-40 * 24 * time.Hour) // put right
		f.m.SweepAttachments(ctx)
		if err := f.restore(rel); err != nil {
			t.Fatal(err)
		}
		f.reads(rel, "AAA")
	})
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

// misplaced makes the space's row say what this build does not serve, or nothing it
// can read, until the returned function is called.
func misplaced(t *testing.T, st *store.Store, how string) (right func()) {
	t.Helper()
	exec := func(q string) {
		t.Helper()
		if _, err := st.Q().Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	switch how {
	case "attachments":
		return unreadable(t, st, "attachments")
	case "spaces":
		exec(`ALTER TABLE spaces RENAME COLUMN attachments TO attachments_away`)
		return func() { t.Helper(); exec(`ALTER TABLE spaces RENAME COLUMN attachments_away TO attachments`) }
	}
	if how != store.AttachmentsDisk {
		if st.Dialect() != store.Postgres {
			t.Skip("SQLite does not let a word in that the table does not know")
		}
		exec(`ALTER TABLE spaces DROP CONSTRAINT spaces_attachments_check`)
	}
	exec(`UPDATE spaces SET attachments = '` + how + `' WHERE attachments = 'bucket'`)
	return func() { t.Helper(); exec(`UPDATE spaces SET attachments = 'bucket' WHERE attachments = '` + how + `'`) }
}

// A space in the bucket is not opened while the database does not say so: its
// uploads would be committed to the repository of its pages.
func TestASpaceWhosePlaceCannotBeReadIsNotOpened(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"spaces", "attachments", store.AttachmentsDisk, "elsewhere"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newLiveFixture(t, st)
				f.h.Release()
				f.m.Close()
				f.m = f.open(bucketOptions)
				right := misplaced(t, st, how)
				if h, err := f.m.Open(ctx, f.user, f.in.ID); err == nil {
					h.Release()
					t.Fatal("opened")
				} else if !isUnavailable(err) {
					t.Fatalf("%v", err)
				}
				right()
				var err error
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

// Whatever asks where the attachments are fails while that cannot be read, or is a
// place this build does not know.
func TestNothingIsDecidedWhileThePlaceCannotBeRead(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"spaces", store.AttachmentsDisk, "elsewhere"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newLiveFixture(t, st)
				defer f.h.Release()
				rel := f.put("a.png", "AAA")
				right := misplaced(t, st, how)
				defer right()
				for name, ask := range map[string]func() error{
					"disconnect":        func() error { return f.m.Disconnect(ctx, f.h) },
					"connect":           func() error { _, err := f.m.ConnectAssets(ctx, f.h, fileTokenReq(f.aRemote)); return err },
					"move out":          func() error { _, _, err := f.m.StartMoveTo(ctx, f.h, ToRepository, "", ""); return err },
					"move in":           func() error { _, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", ""); return err },
					"move back":         func() error { _, _, err := f.m.StartMoveBack(ctx, f.h, "", ""); return err },
					"move to server":    func() error { _, err := f.m.PlanMove(ctx, f.in.ID, ModeServer); return err },
					"the view":          func() error { _, err := f.m.AssetsRemote(ctx, f.h); return err },
					"evict":             func() error { return f.m.verifyAssets(ctx, f.in.ID) },
					"size":              func() error { _, err := f.m.bucketBytes(ctx, f.in.ID); return err },
					"public file":       func() error { _, _, _, err := f.m.OpenPublicAsset(ctx, f.in.ID, rel); return err },
					"public file apart": func() error { _, _, _, err := f.m.PublicPasser(ctx, f.in.ID, rel); return err },
					"mode":              func() error { _, err := f.m.AssetsMode(ctx, f.in.ID); return err },
					"list":              func() error { _, err := f.m.List(ctx, f.user.ID); return err },
				} {
					f.m.forgetPlace(f.in.ID)
					if err := ask(); !isUnavailable(err) {
						t.Errorf("%s: %v", name, err)
					}
				}
				if _, _, ok := f.m.PublicAssetID(ctx, f.in.ID, rel); ok || f.m.PublicAssetAtHand(ctx, f.in.ID, rel) {
					t.Error("a file of the public pages is told of")
				}
				// An upload the open space still takes is not recorded.
				if _, err := f.h.Space.PutAsset(space.Author{}, pageA, "late.png", []byte("LATE")); err == nil {
					t.Error("an upload was taken")
				}
			})
		})
	}
}

// An open space that cannot be given the bucket is not placed in it.
func TestASpaceIsNotPlacedWhenItsTableCannotBeRead(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		f.uploadBeforeMove()
		readable := unreadable(t, st, "attachments")
		_, _, err := f.m.StartMoveTo(ctx, f.h, ToBucket, "", "")
		readable()
		if !isUnavailable(err) {
			t.Errorf("placed: %v", err)
		}
		if sb, err := store.GetSpaceBucket(ctx, st.Q(), f.in.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%+v %v", sb, err)
		}
	})
}

// Where a space keeps its attachments, read before it was placed and kept after it,
// does not say that it is not. Not parallel: the hook is the package's.
func TestASpacePlacedWhileThePlacesAreReadIsKnown(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		defer f.h.Release()
		f.m.forgetPlace(f.in.ID)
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
