package spaces

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// bytesUnder adds up the files below dir, as they are on the disk.
func bytesUnder(t *testing.T, dir string) (n int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			n += fi.Size()
		}
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return n
}

// Every size of a space on the disk is its directory and its files under DATA/attachments,
// but for the removed ones, and the usage of its owner and tenant is the same number.
func TestTheSizesOfASpaceAreTheFilesOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		root, _ := f.m.paths(f.in.ID)
		files := filepath.Join(f.dir, "attachments", f.in.ID)
		film := f.put("film.mp4", "0123456789012345678901234567890123456789")
		f.put("a.png", "AAA")
		check := func(step string, removed int64) {
			t.Helper()
			apart := bytesUnder(t, files) - removed
			n, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID)
			if err != nil {
				t.Fatal(err)
			}
			if dir := bytesUnder(t, root); n != dir+apart {
				t.Fatalf("%s: measured %d, the directory has %d and the files %d", step, n, dir, apart)
			}
			row, err := store.GetAdminSpace(ctx, st.Q(), store.AllTenants(), f.in.ID)
			if err != nil || *row.SizeBytes != n || row.Storage.DiskBytes != apart {
				t.Fatalf("%s: %v %+v %v", step, *row.SizeBytes, row.Storage, err)
			}
			for _, kind := range []string{store.UsageUser, store.UsageTenant} {
				id := f.user.ID
				if kind == store.UsageTenant {
					id = store.DefaultTenantID
				}
				u, err := store.GetUsage(ctx, st.Q(), kind, id)
				if err != nil || u.Bytes != n || u.Assets != apart {
					t.Fatalf("%s: %s uses %d (%d), want %d (%d) %v", step, kind, u.Bytes, u.Assets, n, apart, err)
				}
			}
			if c, err := st.RecountUsage(ctx); err != nil || c != 0 {
				t.Fatalf("%s: recount %d %v", step, c, err)
			}
		}
		check("uploaded", 0)
		f.remove(film)
		check("removed", 40)
		if err := f.restore(film); err != nil {
			t.Fatal(err)
		}
		check("restored", 0)
		// A missing file that is uploaded again is counted once.
		if err := os.Remove(f.fileOf(film)); err != nil {
			t.Fatal(err)
		}
		f.put("film.mp4", "0123456789012345678901234567890123456789")
		check("put back", 0)
	})
}

// Two uploads that each fit alone do not both get in.
func TestTwoUploadsCannotPassALimitTogether(t *testing.T) {
	t.Parallel()
	for _, limit := range []string{"space", "person", "tenant"} {
		t.Run(limit, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := newDiskFixture(t, st)
				other, h := f.space("Other")
				t.Cleanup(h.Release)
				page := f.newPage(h.Space)
				sp, pg := h.Space, page
				if limit == "space" {
					sp, pg, other = f.h.Space, f.page, f.in
				}
				n, _, err := f.m.Resize(ctx, store.AllTenants(), other.ID)
				if err != nil {
					t.Fatal(err)
				}
				used := func() int64 {
					u, err := store.GetUsage(ctx, st.Q(), store.UsageUser, f.user.ID)
					if err != nil {
						t.Fatal(err)
					}
					return u.Bytes
				}
				size, most := 100, used()+150
				if limit == "space" {
					// The setting is at least a mebibyte.
					size, most = 600_000, n+1<<20
					if _, _, err := setStorage(f.m, ctx, func(s *StorageSettings) error { s.LocalSpaces.MaxBytes = &most; return nil }); err != nil {
						t.Fatal(err)
					}
				} else {
					f.m.SetReadOnly(ReadOnlyHooks{Room: func(_ context.Context, _, _ string, extra int64, _ bool, _ int64, under func(string) (int64, int64)) (*ReadOnly, error) {
						var mine, all int64
						if under != nil {
							mine, all = under(f.user.ID)
						}
						if limit == "tenant" {
							mine = all
						}
						if used()+mine+extra > most {
							return &ReadOnly{Quota: "bytes", Scope: limit, Limit: most, Used: used()}, nil
						}
						return nil, nil
					}})
				}
				data := func(c byte) []byte {
					b := make([]byte, size)
					for i := range b {
						b[i] = c
					}
					return b
				}
				reached, release := make(chan struct{}), make(chan struct{})
				var first bool
				f.m.testHook = func(point string) {
					if point == "disk-rows" && !first {
						first = true
						close(reached)
						<-release
					}
				}
				done := make(chan error, 1)
				go func() {
					_, err := f.h.Space.PutAsset(space.Author{}, f.page, "one.bin.png", data('a'))
					done <- err
				}()
				<-reached
				before := bytesUnder(t, filepath.Join(f.dir, "attachments"))
				// The backend, not the space: an upload of the same space does not wait for the first one there.
				var second error
				if limit == "space" {
					b := f.backend()
					second = b.Put(ctx, []space.AssetFile{{Rel: pg + "/two.png", Data: data('b')}}, gitstore.Identity{Name: "Bo"}, gitstore.Identity{})
				} else {
					_, second = sp.PutAsset(space.Author{}, pg, "two.png", data('b'))
				}
				var full *SpaceFullError
				var q *QuotaError
				if limit == "space" && !errors.As(second, &full) || limit != "space" && (!errors.As(second, &q) || q.Tenant != (limit == "tenant")) {
					t.Errorf("the second upload: %v", second)
				}
				if after := bytesUnder(t, filepath.Join(f.dir, "attachments")); after != before {
					t.Errorf("a refused upload wrote %d bytes", after-before)
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				// Once the first is in, the second is refused by what is counted, and a small one fits.
				if _, err := sp.PutAsset(space.Author{}, pg, "two.png", data('b')); err == nil {
					t.Error("over the limit after the first")
				}
				if _, err := sp.PutAsset(space.Author{}, pg, "small.png", []byte(fmt.Sprintf("%040d", 1))); err != nil {
					t.Errorf("a file that fits: %v", err)
				}
				if len(f.m.du.under) != 0 {
					t.Errorf("%d uploads are still counted", len(f.m.du.under))
				}
			})
		})
	}
}
