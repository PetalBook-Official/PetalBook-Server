package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What a space's row says of its size, and what its owner and tenant use.
type diskCounts struct{ size, disk, asset, used, usedAssets, person, tenant int64 }

func countsOf(t *testing.T, st *store.Store, space, user string) diskCounts {
	t.Helper()
	var c diskCounts
	noErr(t, st.Q().QueryRow(ctx, `SELECT COALESCE(size_bytes, -1), disk_bytes, asset_size, usage_bytes, usage_assets FROM spaces WHERE id = ?`, space).
		Scan(&c.size, &c.disk, &c.asset, &c.used, &c.usedAssets))
	c.person = mustUsage(t, st, store.UsageUser, user).Bytes
	c.tenant = mustUsage(t, st, store.UsageTenant, store.DefaultTenantID).Bytes
	return c
}

func diskFile(n int, path string, bytes int64) store.Attachment {
	return store.Attachment{Object: object(n), Path: path, Bytes: bytes, BlobID: "blob-" + path, SHA256: "sum"}
}

func addDisk(t *testing.T, st *store.Store, space string, instead map[string]string, files ...store.Attachment) {
	t.Helper()
	noErr(t, store.WriteAttachments(ctx, st.Q(), space, store.AttachmentsDisk, files, attT0))
	_, err := store.FinishAttachments(ctx, st.Q(), space, store.AttachmentsDisk, files, instead, attT0)
	noErr(t, err)
}

// Attachments on the server's disk count from their rows, in every size of the space
// and in what its owner and tenant use, whatever happens to the text.
func TestAttachmentsOnTheDiskAreCounted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "kazuha", "admin")
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "Films", "", "", store.AttachmentsDisk, attT0))
		noErr(t, store.AddMember(ctx, q, "S1", "U1", "owner", attT0))
		is := func(step string, want diskCounts) {
			t.Helper()
			if got := countsOf(t, st, "S1", "U1"); got != want {
				t.Fatalf("%s: %+v, want %+v", step, got, want)
			}
			consistent(t, st)
		}
		// size, disk, asset, used, usedAssets, person, tenant
		is("new", diskCounts{-1, 0, 0, 0, 0, 0, 0})
		addDisk(t, st, "S1", nil, diskFile(1, "a.mp4", 1000), diskFile(2, "b.png", 20))
		is("uploaded, never measured", diskCounts{-1, 1020, 1020, 1020, 1020, 1020, 1020})
		measure(t, st, "S1", 500, 1) // the directory, without the files on the disk
		is("measured", diskCounts{1520, 1020, 1020, 1520, 1020, 1520, 1520})
		measure(t, st, "S1", 500, 1)
		is("measured again", diskCounts{1520, 1020, 1020, 1520, 1020, 1520, 1520})

		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(2)}, "Bo", "r1", attT0))
		is("removed", diskCounts{1500, 1000, 1000, 1500, 1000, 1500, 1500})
		removed, err := store.RemovedBytes(ctx, q, []string{"S1", "S2"})
		noErr(t, err)
		if len(removed) != 1 || removed["S1"] != 20 {
			t.Fatal(removed)
		}
		_, err = store.RestoreAttachments(ctx, q, "S1", store.AttachmentsDisk, []store.AttachmentUndo{{Path: "b.png"}})
		noErr(t, err)
		is("restored", diskCounts{1520, 1020, 1020, 1520, 1020, 1520, 1520})
		// A lost file put back: the new one takes the place of the old.
		addDisk(t, st, "S1", map[string]string{"b.png": object(2)}, diskFile(3, "b.png", 20))
		is("replaced", diskCounts{1520, 1020, 1020, 1520, 1020, 1520, 1520})

		// Partial: only the directory is measured.
		noErr(t, store.SetSpaceSize(ctx, q, "S1", 300, time.Now()))
		if got := countsOf(t, st, "S1", "U1"); got.size != 1320 || got.used != 1520 {
			t.Fatalf("a partial clone: %+v", got)
		}

		// The text goes to a repository of the owner's: only the files here count.
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://example.test/x.git", Branch: "main", CredType: "token", State: "ok", Updated: attT0}))
		is("own", diskCounts{1320, 1020, 1020, 1020, 1020, 1020, 1020})
		measure(t, st, "S1", 700, 1)
		is("own, measured", diskCounts{1720, 1020, 1020, 1020, 1020, 1020, 1020})
		addDisk(t, st, "S1", nil, diskFile(4, "c.png", 5))
		is("own, uploaded", diskCounts{1725, 1025, 1025, 1025, 1025, 1025, 1025})

		// Evicted and archived: the files stay, and are all the server holds of it.
		noErr(t, store.SetSpaceCache(ctx, q, "S1", store.CacheEvicted))
		noErr(t, store.NoteCloneGone(ctx, q, "S1", time.Now()))
		is("evicted", diskCounts{1025, 1025, 1025, 1025, 1025, 1025, 1025})
		if u := mustUsage(t, st, store.UsageTenant, store.DefaultTenantID); u.Assets != 1025 {
			t.Fatalf("%+v", u)
		}
		sums, err := store.SumStorage(ctx, q)
		noErr(t, err)
		if sums.CloneBytes != 0 {
			t.Fatalf("%+v", sums)
		}
		s, err := store.GetSpaceStorage(ctx, q, "S1")
		noErr(t, err)
		if s.SizeBytes != 1025 || s.DiskBytes != 1025 || s.RestoreBytes != 700 {
			t.Fatalf("%+v", s)
		}
		noErr(t, store.SetSpaceArchived(ctx, q, "S1", time.Now()))
		is("archived", diskCounts{1025, 1025, 1025, 1025, 1025, 1025, 1025})

		// A file that left the rows some other way is put right by the next measurement.
		_, err = q.Exec(ctx, `UPDATE attachments SET state = 'deleting' WHERE object_id = ?`, object(4))
		noErr(t, err)
		noErr(t, store.SettleDiskBytes(ctx, q, "S1"))
		is("settled", diskCounts{1020, 1020, 1020, 1020, 1020, 1020, 1020})
	})
}

// The size a provider reports for a space at the site does not have the files here.
func TestAttachmentsOnTheDiskBesideWhatAProviderReports(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "kazuha", "admin")
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "Films", "", "", store.AttachmentsDisk, attT0))
		noErr(t, store.AddMember(ctx, q, "S1", "U1", "owner", attT0))
		addDisk(t, st, "S1", nil, diskFile(1, "a.mp4", 1000))
		_, err := q.Exec(ctx, `UPDATE spaces SET location = 'site' WHERE id = ?`, "S1")
		noErr(t, err)
		_, counted, err := st.SetSiteSpaceSize(ctx, "S1", 40, time.Now())
		noErr(t, err)
		if got := countsOf(t, st, "S1", "U1"); !counted || got.used != 1040 || got.usedAssets != 1000 || got.person != 1040 {
			t.Fatalf("%v %+v", counted, got)
		}
		measure(t, st, "S1", 300, 1)
		if got := countsOf(t, st, "S1", "U1"); got.used != 1040 || got.size != 1300 || got.person != 1040 {
			t.Fatalf("%+v", got)
		}
		addDisk(t, st, "S1", nil, diskFile(2, "b.png", 5))
		if got := countsOf(t, st, "S1", "U1"); got.used != 1045 || got.usedAssets != 1005 || got.person != 1045 {
			t.Fatalf("%+v", got)
		}
	})
}

// Files that leave the disk, or come to it, in one step are counted in the same step.
func TestTheSwitchBetweenTheDiskAndARepositoryIsCounted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "kazuha", "admin")
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "Films", "", "", store.AttachmentsDisk, attT0))
		noErr(t, store.AddMember(ctx, q, "S1", "U1", "owner", attT0))
		addDisk(t, st, "S1", nil, diskFile(1, "a.mp4", 1000), diskFile(2, "b.png", 20))
		measure(t, st, "S1", 500, 1)
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://example.test/x.git", Branch: "main", CredType: "token", State: "ok", Updated: attT0}))
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", Role: store.RoleAssets, URL: "u", Branch: "main", CredType: "token", State: "ok", Updated: attT0}))
		is := func(step string, want diskCounts) {
			t.Helper()
			if got := countsOf(t, st, "S1", "U1"); got != want {
				t.Fatalf("%s: %+v, want %+v", step, got, want)
			}
			consistent(t, st)
		}
		is("on the disk", diskCounts{1520, 1020, 1020, 1020, 1020, 1020, 1020})
		noErr(t, store.LeaveDisk(ctx, q, "S1", "u", map[string]bool{object(1): true, object(2): true}, attT0))
		is("left", diskCounts{500, 0, 0, 0, 0, 0, 0})

		back := []store.Attachment{diskFile(3, "a.mp4", 1000), diskFile(4, "c.png", 7)}
		noErr(t, store.WriteArrivals(ctx, q, "S1", back, attT0))
		noErr(t, store.ArrivalsWritten(ctx, q, back))
		is("arriving", diskCounts{500, 0, 0, 0, 0, 0, 0})
		noErr(t, store.EnterDisk(ctx, q, "S1", "u", map[string]bool{object(3): true, object(4): true}, false, attT0))
		is("back", diskCounts{1507, 1007, 1007, 1007, 1007, 1007, 1007})
	})
}
