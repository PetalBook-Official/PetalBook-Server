package spaces

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments that are in more than one place, and what counts them.

// exports checks that an export has each attachment of want, and lacks none.
// (exportedWith fails on a path that is in the archive twice.)
func exports(t *testing.T, m *Manager, st *store.Store, what string, src store.ExportSource, want map[string]string) {
	t.Helper()
	files, res := exportedWith(t, m, st, "somebody else", src, false)
	for rel, data := range want {
		if files[rel] != data {
			t.Fatalf("%s: %s is %q in the export", what, rel, files[rel])
		}
	}
	if res.Missing != 0 {
		t.Fatalf("%s: the export lacks %d: %s", what, res.Missing, res.Warnings)
	}
}

// A space on its own files, as all were made before: it goes on so, also with a newer file
// in an attachment repository, and comes to the disk by a move back or to the server.
func TestASpaceWithAttachmentsInItsOwnFilesGoesOn(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"move back", "to the server"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			storetest.Each(t, func(t *testing.T, st *store.Store) {
				f := remoteManagerAt(t, st, time.Now().Truncate(time.Millisecond), serving) // its spaces are as they were made before
				noCooldown(t, st)
				in, h := f.space("Notes")
				defer func() { h.Release() }()
				d := &diskFixture{rm: f, in: in, h: h}
				d.page = d.newPage(h.Space)
				want := map[string]string{d.put("old.png", "OLD"): "OLD"}
				// The server that keeps attachments on the disk takes over.
				h.Release()
				f.reopen(nil, serving, func(o *Options) { o.ownFiles = false })
				var err error
				if h, err = f.m.Open(ctx, f.user, in.ID); err != nil {
					t.Fatal(err)
				}
				d.h = h
				src := store.ExportSource{Space: in.ID, SpaceID: in.ID, Name: "Notes"}
				check := func(what, mode string) {
					t.Helper()
					if got, err := f.m.AssetsMode(ctx, in.ID); err != nil || got != mode {
						t.Fatalf("%s: the attachments are kept in %s (%v)", what, got, err)
					}
					for rel, data := range want {
						if body, _, err := readAsset(t, h.Space, rel); err != nil || body != data {
							t.Fatalf("%s: %s reads %q %v", what, rel, body, err)
						}
					}
					exports(t, f.m, st, what, src, want)
				}
				check("taken over", "space")
				added := d.put("added.png", "ADDED")
				want[added] = "ADDED"
				if !exists(filepath.Join(f.root(in.ID), added)) {
					t.Fatal("a new file is not with the others")
				}
				check("a new file", "space")

				remote, aRemote := filterBare(t), filterBare(t)
				req := fileTokenReq(remote)
				req.UserID = f.user.ID
				if _, _, err := f.m.StartConnect(ctx, h, req); err != nil {
					t.Fatal(err)
				}
				if j := f.connectJob(in.ID, ended); j.State != store.JobDone {
					t.Fatalf("%s %q", j.State, j.Error)
				}
				if _, err := f.m.ConnectAssets(ctx, h, fileTokenReq(aRemote)); err != nil {
					t.Fatal(err)
				}
				newer := d.put("newer.png", "NEWER")
				want[newer] = "NEWER"
				if !hasFile(t, aRemote, below(newer)) || hasFile(t, remote, newer) {
					t.Fatal("the newer file is not in the attachment repository alone")
				}
				check("with a repository", "repository")

				var job string
				if way == "move back" {
					if _, started, err := f.m.StartMoveBack(ctx, h, f.user.ID, ""); err != nil || !started {
						t.Fatal(started, err)
					}
					j, err := store.LastJobOf(ctx, st.Q(), MoveKind, in.ID)
					if err != nil {
						t.Fatal(err)
					}
					job = j.ID
				} else {
					j, err := f.m.StartStorageMove(ctx, MoveRequest{SpaceID: in.ID, To: ModeServer, By: f.user.ID})
					if err != nil {
						t.Fatal(err)
					}
					job = j.ID
				}
				if j := waitJob(t, f.m, job, ended); j.State != store.JobDone {
					t.Fatalf("%s %q %+v", j.State, j.Error, j.Failed)
				}
				check("on the disk", "disk")
				latest := d.put("latest.png", "LATEST")
				want[latest] = "LATEST"
				if exists(filepath.Join(f.root(in.ID), latest)) {
					t.Fatal("a new file is not on the disk")
				}
				check("with another", "disk")

				h.Release()
				it, err := f.m.RecycleSpace(ctx, store.AllTenants(), in.ID, RecycleOptions{By: f.user.ID, ByName: "kazuha"})
				if err != nil {
					t.Fatal(err)
				}
				exports(t, f.m, st, "in the recycle bin", store.ExportSource{Item: it.ID, SpaceID: in.ID, Name: "Notes"}, want)
				if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), it.ID, ""); err != nil {
					t.Fatal(err)
				}
				if h, err = f.m.Open(ctx, f.user, in.ID); err != nil {
					t.Fatal(err)
				}
				d.h = h
				check("restored", "disk")
			})
		})
	}
}

// Around a move to a repository and back both places have the files.
func TestAnExportHasEachAttachmentOnceWhileTheyMove(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskBack(t, st)
		src := store.ExportSource{Space: f.in.ID, SpaceID: f.in.ID, Name: "Notes"}
		exports(t, f.m, st, "in the repository", src, f.want)
		f.start()
		f.back()
		// The repository stays connected, with all of the files.
		if r, err := store.GetRemote(ctx, st.Q(), f.in.ID, store.RoleAssets); err != nil || !r.MovedBack() {
			t.Fatalf("%+v %v", r, err)
		}
		exports(t, f.m, st, "back on the disk", src, f.want)
		f.h.Release()
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID, ByName: "kazuha"})
		if err != nil {
			t.Fatal(err)
		}
		exports(t, f.m, st, "in the recycle bin", store.ExportSource{Item: it.ID, SpaceID: f.in.ID, Name: "Notes"}, f.want)
	})
}

// The organization is charged for attachments on the disk already: a move of the space to
// the server asks for room for the rest of it.
func TestAMoveToTheServerChargesTheDiskOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskMove(t, st)
		big := string(make([]byte, 1<<20))
		f.add("big.bin", big)
		req := f.request()
		req.Attachments = &ConnectAttachments{Stay: true}
		f.connect(req)
		size, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		row, err := store.GetAdminSpace(ctx, st.Q(), store.AllTenants(), f.in.ID)
		if err != nil || row.Counted() || row.Storage.DiskBytes < 1<<20 {
			t.Fatalf("%+v %v", row, err)
		}
		u, err := store.GetUsage(ctx, st.Q(), store.UsageTenant, store.DefaultTenantID)
		if err != nil || u.Bytes < row.Storage.DiskBytes {
			t.Fatalf("%+v %v", u, err)
		}
		quota := func(n int64) {
			t.Helper()
			if _, err := settings.Of(st).SetSite(ctx, settings.QuotaBytes, settings.Change{HasValue: true, Value: n}); err != nil {
				t.Fatal(err)
			}
		}
		most := u.Bytes + size - row.Storage.DiskBytes
		quota(most)
		if _, err := f.m.PlanMove(ctx, f.in.ID, ModeServer); err != nil {
			t.Fatalf("with room for the text: %v", err)
		}
		quota(most - 1)
		var full *QuotaError
		if _, err := f.m.PlanMove(ctx, f.in.ID, ModeServer); !errors.As(err, &full) {
			t.Fatalf("with a byte too few: %v", err)
		}
	})
}

// A restore of removed files counts as an upload of them.
func TestARestoreAsksForRoomAsAnUploadDoes(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		rel := f.put("a.png", "AAAA")
		f.remove(rel)
		over := func(most int64) func(context.Context, string, string, int64, bool, int64, func(string) (int64, int64)) (*ReadOnly, error) {
			return func(_ context.Context, _, _ string, extra int64, _ bool, _ int64, _ func(string) (int64, int64)) (*ReadOnly, error) {
				if extra > most {
					return &ReadOnly{Quota: "bytes", Scope: "person", Limit: most}, nil
				}
				return nil, nil
			}
		}
		f.m.SetReadOnly(ReadOnlyHooks{Room: over(3)})
		var full *QuotaError
		if err := f.restore(rel); !errors.As(err, &full) {
			t.Fatalf("%v", err)
		}
		if _, _, err := f.h.Space.OpenFile(rel); !errors.Is(err, space.ErrNotFound) {
			t.Fatalf("a refused restore brought it back: %v", err)
		}
		f.m.SetReadOnly(ReadOnlyHooks{Room: over(4)})
		if err := f.restore(rel); err != nil {
			t.Fatal(err)
		}
		f.reads(rel, "AAAA")
	})
}

// Attachments on the disk weigh on the storage budget, the removed ones until they are deleted.
func TestTheBudgetCountsTheAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newDiskFixture(t, st)
		f.put("a.png", "AAAA")
		f.remove(f.put("b.png", "BBB"))
		if _, _, err := f.m.Resize(ctx, store.AllTenants(), f.in.ID); err != nil {
			t.Fatal(err)
		}
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetAdminSpace(ctx, st.Q(), store.AllTenants(), f.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if u := f.m.Pressure().Used; u.Attachments != 7 || u.Clones != *row.SizeBytes-4 || u.Total() < u.Clones+7 {
			t.Fatalf("%+v of a space of %d bytes", u, *row.SizeBytes)
		}
	})
}
