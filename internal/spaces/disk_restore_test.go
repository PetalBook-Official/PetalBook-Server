package spaces

import (
	"os"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A file removed while the space was in the bucket is put back where the space
// keeps its files now, the server's disk too.
func TestAFileRemovedInTheBucketComesBackToTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFromBucket(t, st)
		f.connect()
		f.moved()
		defer f.h.Release()
		if _, started, err := f.m.StartMoveBack(ctx, f.h, f.user.ID, ""); err != nil || !started {
			t.Fatal(started, err)
		}
		f.waitMove(MoveDone)
		if p := f.place(); p != store.AttachmentsDisk {
			t.Fatalf("the space is in %q", p)
		}
		undo := func() error {
			who := gitstore.Identity{Name: "Bo", Email: "bo@example.invalid"}
			_, err := f.h.Space.Assets().(space.AssetCleaner).Restore(ctx, []space.AssetRestore{{Rel: below(f.removed)}}, "Restore", who, who)
			return err
		}
		// The bucket is away: nothing changes, and it can be asked again.
		f.fake.SetDown(true)
		if err := undo(); err == nil {
			t.Fatal("put back with the bucket away")
		}
		f.fake.SetDown(false)
		// Nor with an object of other contents.
		f.fake.Set(f.objects[f.removed], []byte("XXX"))
		if err := undo(); err == nil {
			t.Fatal("a damaged object was put back")
		}
		if live, err := store.LiveAttachments(ctx, st.Q(), f.in.ID); err != nil || len(live) != len(f.want) {
			t.Fatalf("%d live %v", len(live), err)
		}
		f.fake.Set(f.objects[f.removed], []byte(f.gone))
		if err := undo(); err != nil {
			t.Fatal(err)
		}
		if body, _, err := readAsset(t, f.h.Space, f.removed); err != nil || body != f.gone {
			t.Fatalf("read %q %v", body, err)
		}
		var at string
		if err := st.Q().QueryRow(ctx, `SELECT place FROM attachments WHERE space_id = ? AND path = ? AND state = 'live'`, f.in.ID, below(f.removed)).Scan(&at); err != nil || at != store.AttachmentsDisk {
			t.Fatalf("the file is in %q %v", at, err)
		}
		// The object goes, and the file on the disk stays past the old days.
		f.pass(31 * 24 * time.Hour)
		f.waitDeletedDue()
		if _, ok := f.fake.Object(f.objects[f.removed]); ok {
			t.Fatal("the object of a file that was brought back stays")
		}
		if body, _, err := readAsset(t, f.h.Space, f.removed); err != nil || body != f.gone {
			t.Fatalf("read %q %v", body, err)
		}
	})
}

// The move that finds an object damaged says what to do, and both of its ways work: the
// same file added to its page again, and the attachment removed and added again. The
// path, and so the page's link, stays.
func TestADamagedObjectIsPutRightByUploadingTheFileAgain(t *testing.T) {
	t.Parallel()
	for name, removeFirst := range map[string]bool{"added again": false, "removed and added": true} {
		t.Run(name, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newFromBucket(t, st)
				defer f.h.Release()
				const data = "PDF-AGAIN"
				add := func() string {
					as, err := f.h.Space.PutAsset(space.Author{}, pageB, "again.pdf", []byte(data))
					if err != nil {
						t.Fatal(err)
					}
					return as.Rel
				}
				rel := add()
				f.want[rel] = data
				f.fake.Set(f.key(rel), []byte("XXXXXXXXX"))
				f.m.AssetCache().DropSpace(f.in.ID)
				f.connect()
				v := f.waitMove(MoveFailed)
				if v.Path != rel || !strings.Contains(v.Error, "same file") || !strings.Contains(v.Error, "remove") {
					t.Fatalf("%+v", v)
				}
				if removeFirst {
					f.remove(rel)
				}
				if got := add(); got != rel {
					t.Fatalf("the file is at %s now, not %s", got, rel)
				}
				if got, ok := f.fake.Object(f.key(rel)); !removeFirst && (!ok || string(got) != data) {
					a, err := store.AttachmentAt(ctx, st.Q(), f.in.ID, below(rel))
					if err != nil {
						t.Fatal(err)
					}
					if got, ok := f.fake.Object(f.keyOf(a.Object)); !ok || string(got) != data {
						t.Fatalf("the object was not put again: %q", got)
					}
				}
				if _, _, err := f.m.StartMove(ctx, f.h, "", ""); err != nil {
					t.Fatal(err)
				}
				f.waitMove(MoveDone)
				f.inRepository()
			})
		})
	}
}

// A file on the disk that is damaged, at its old size too, is written again by an upload
// of the same file.
func TestADamagedFileOnTheDiskIsPutRightByUploadingItAgain(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.pdf", "PDF-AGAIN")
		if err := os.WriteFile(f.fileOf(rel), []byte("XXXXXXXXX"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := f.put("a.pdf", "PDF-AGAIN"); got != rel {
			t.Fatal(got)
		}
		f.reads(rel, "PDF-AGAIN")
	})
}
