package spaces

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The only copies of missing files stay while their space is in the recycle bin, and
// go with its purge.
func TestARecycledSpaceKeepsTheCopiesOfItsMissingFiles(t *testing.T) {
	t.Parallel()
	for _, purge := range []string{"by hand", "by the day"} {
		t.Run(purge, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newRbFix(t, st)
				f.m.SetRecycleDays(func(context.Context) (int, error) { return 30, nil })
				fake := s3fake.New()
				t.Cleanup(fake.Close)
				if _, err := f.m.SetBucket(ctx, fakeRequest(fake), ""); err != nil {
					t.Fatal(err)
				}
				info := f.fullSpace("olive", "edith", "mia")
				if _, err := f.m.makeAttachStore(ctx); err != nil {
					t.Fatal(err)
				}
				client, err := f.m.bucketClient(ctx)
				if err != nil {
					t.Fatal(err)
				}
				row := func(n int, place, data string) string {
					obj := fmt.Sprintf("%032x", n)
					if _, err := st.Q().Exec(ctx, `INSERT INTO attachments (object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES (?, ?, ?, ?, 'removed', ?, ?, ?, 1, 1)`,
						obj, info.ID, "p/"+obj, place, len(data), gitstore.BlobID([]byte(data)), strings.Repeat("0", 64)); err != nil {
						t.Fatal(err)
					}
					return obj
				}
				dir := filepath.Join(f.dir, attachmentsDir, info.ID)
				onDisk := filepath.Join(dir, row(1, store.AttachmentsDisk, "disk"))
				writeOwn(t, onDisk, "disk")
				other := filepath.Join(dir, row(2, store.AttachmentsDisk, "other"))
				writeOwn(t, other, "other")
				key := client.Key(info.ID, row(3, store.AttachmentsBucket, "bucket"))
				fake.Set(key, []byte("bucket"))
				cached := gitstore.BlobID([]byte("cached"))
				if _, err := f.m.AssetCache().Put(info.ID, cached, strings.NewReader("cached")); err != nil {
					t.Fatal(err)
				}
				var missing []store.MissingAttachment
				for _, data := range []string{"disk", "bucket", "cached"} {
					missing = append(missing, store.MissingAttachment{Path: "p/" + data, Bytes: int64(len(data)), BlobID: gitstore.BlobID([]byte(data))})
				}
				if err := store.AddMissingAttachments(ctx, st.Q(), info.ID, missing); err != nil {
					t.Fatal(err)
				}
				sweep := func() {
					// The clock of the fixture is moved by days: no hold for that.
					if _, err := st.Q().Exec(ctx, `DELETE FROM attachment_sweep`); err != nil {
						t.Fatal(err)
					}
					f.m.SweepAttachments(ctx)
				}
				there := func(when string, want bool) {
					t.Helper()
					_, err := os.Stat(onDisk)
					disk, bucket, cache := err == nil, fake.Has(key), f.m.AssetCache().Has(info.ID, cached)
					if disk != want || bucket != want || cache != want {
						t.Fatalf("%s: disk %v, bucket %v, cache %v", when, disk, bucket, cache)
					}
				}
				listed := func() int {
					t.Helper()
					rows, err := store.MissingAttachments(ctx, st.Q(), info.ID, "", 0)
					if err != nil {
						t.Fatal(err)
					}
					return len(rows)
				}
				all := listed()

				item, err := f.m.RecycleSpace(ctx, store.AllTenants(), info.ID, RecycleOptions{})
				if err != nil {
					t.Fatal(err)
				}
				sweep()
				there("in the bin", true)
				if _, err := os.Stat(other); !os.IsNotExist(err) {
					t.Fatal("a file that is not listed was kept", err)
				}
				if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
					t.Fatal(err)
				}
				sweep()
				there("restored", true)
				if n := listed(); n != all {
					t.Fatalf("listed %d of %d", n, all)
				}
				if item, err = f.m.RecycleSpace(ctx, store.AllTenants(), info.ID, RecycleOptions{}); err != nil {
					t.Fatal(err)
				}
				if purge == "by hand" {
					_, err = f.m.PurgeItem(ctx, store.AllTenants(), item.ID)
				} else {
					f.advance(31 * 24 * time.Hour)
					_, err = f.m.PurgeExpired(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				f.noItem(item.ID)
				sweep()
				there("purged", false)
				if n := listed(); n != 0 {
					t.Fatalf("listed %d", n)
				}
			})
		})
	}
}

// A file that was taken as missing once does not stop a later move when its copy still
// cannot be read.
func TestAnAcceptedMissingFileDoesNotStopALaterMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOnlyCopies(t, st, store.AttachmentsBucket)
		bad := o.rels[2]
		o.fake.Set(o.keys[bad], []byte(strings.Repeat("?", len(o.want[bad]))))
		if err := store.AddMissingAttachments(ctx, st.Q(), o.in.ID, []store.MissingAttachment{{Path: below(bad), BlobID: gitstore.BlobID([]byte(o.want[bad])), Bytes: -1}}); err != nil {
			t.Fatal(err)
		}
		o.done(bad)
	})
}

// One that is listed and was not accepted yet is named first, as any other.
func TestAListedFileThatWasNotAcceptedIsNamedFirst(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		o := newOnlyCopies(t, st, store.AttachmentsBucket)
		bad := o.rels[2]
		o.fake.Set(o.keys[bad], []byte(strings.Repeat("?", len(o.want[bad]))))
		if err := store.AddMissingAttachments(ctx, st.Q(), o.in.ID, []store.MissingAttachment{{Path: below(bad), BlobID: gitstore.BlobID([]byte(o.want[bad])), Bytes: -1, Untold: true}}); err != nil {
			t.Fatal(err)
		}
		if said := o.run(); !strings.Contains(said, below(bad)) {
			t.Fatal(said)
		}
		o.done(bad)
	})
}

// A copy just written that cannot be opened again says nothing of the copy it was
// read from.
func TestAWrittenCopyThatCannotBeOpenedIsNotAnUnreadableFile(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root opens it all the same")
	}
	for _, place := range []string{store.AttachmentsBucket, store.AttachmentsDisk} {
		t.Run(place, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				o := newOnlyCopies(t, st, place)
				o.mu.Lock()
				o.hook = func(s string) error {
					if s != "copy-written" {
						return nil
					}
					return filepath.WalkDir(o.m.opt.DataDir, func(p string, d fs.DirEntry, err error) error {
						if err == nil && d.Type().IsRegular() && slices.Contains([]string{"c0", "c1", "c2", "c3", "c4", "c5", "c6"}, d.Name()) {
							return os.Chmod(p, 0)
						}
						return nil
					})
				}
				o.mu.Unlock()
				o.failed("the server's own disk")
				o.on("", nil)
				o.done()
			})
		})
	}
}
