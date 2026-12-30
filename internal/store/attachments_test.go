package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

var attT0 = time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)

func object(n int) string { return fmt.Sprintf("%032x", n) }

// bucketSpaces makes spaces that keep their attachments in the bucket.
func bucketSpaces(t *testing.T, st *store.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		noErr(t, store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, id, id, "", "", store.AttachmentsBucket, attT0))
	}
}

func file(n int, path, blob string) store.Attachment {
	return store.Attachment{Object: object(n), Path: path, Bytes: 3, BlobID: blob, SHA256: "sum-" + blob}
}

// addFiles writes files and makes them live.
func addFiles(t *testing.T, st *store.Store, space string, files ...store.Attachment) {
	t.Helper()
	noErr(t, store.WriteAttachments(ctx, st.Q(), space, store.AttachmentsBucket, files, attT0))
	if _, err := store.FinishAttachments(ctx, st.Q(), space, store.AttachmentsBucket, files, nil, attT0); err != nil {
		t.Fatal(err)
	}
}

// states is every row, as "object:state" in the order of the ids.
func states(t *testing.T, st *store.Store) string {
	t.Helper()
	rows, err := st.Q().Query(ctx, `SELECT object_id, state FROM attachments ORDER BY object_id`)
	noErr(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o, s string
		noErr(t, rows.Scan(&o, &s))
		out = append(out, strings.TrimLeft(o, "0")+":"+s)
	}
	noErr(t, rows.Err())
	return strings.Join(out, " ")
}

// twice runs a step twice at the same time and returns how many of the two did it.
func twice(t *testing.T, step func() error, refused ...error) int {
	t.Helper()
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = step() }()
	}
	wg.Wait()
	done := 0
	for _, err := range errs {
		if err == nil {
			done++
			continue
		}
		known := false
		for _, r := range refused {
			known = known || errors.Is(err, r)
		}
		if !known {
			t.Fatalf("%v", err)
		}
	}
	return done
}

func TestEachStepOfAnAttachmentIsMadeOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		bucketSpaces(t, st, "S1")
		f := []store.Attachment{file(1, "p/a", "A")}
		noErr(t, store.WriteAttachments(ctx, q, "S1", store.AttachmentsBucket, f, attT0))
		if live, err := store.LiveAttachments(ctx, q, "S1"); err != nil || len(live) != 0 {
			t.Fatalf("half a file is live: %+v %v", live, err)
		}
		// The second finds the file of the first at the path, with the same contents.
		if n := twice(t, func() error {
			_, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, f, nil, attT0)
			return err
		}); n != 2 || states(t, st) != "1:live" {
			t.Fatalf("%d %s", n, states(t, st))
		}
		at := attT0.Add(time.Hour)
		if n := twice(t, func() error { return store.RemoveAttachments(ctx, q, "S1", []string{object(1)}, "Bo", "R1", at) }, store.ErrAttachmentState); n != 1 {
			t.Fatalf("removed %d times", n)
		}
		undo := []store.AttachmentUndo{{Path: "p/a", Removal: "R1"}}
		if n := twice(t, func() error {
			_, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsBucket, undo)
			return err
		}, store.ErrNotFound); n != 1 || states(t, st) != "1:live" {
			t.Fatalf("brought back %d times, %s", n, states(t, st))
		}
		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(1)}, "Bo", "R2", at))
		// The end of its days, at the same time as the undo: one of them.
		end := at.Add(store.AttachmentUndoFor)
		due, err := store.DueAttachments(ctx, q, store.AttachmentsBucket, end, 10)
		if err != nil || len(due) != 1 || due[0].State != store.AttachmentRemoved {
			t.Fatalf("%+v %v", due, err)
		}
		var once sync.Once
		first := func() bool { f := false; once.Do(func() { f = true }); return f }
		n := twice(t, func() error {
			if first() {
				return store.GiveUpAttachment(ctx, q, due[0], end)
			}
			_, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsBucket, []store.AttachmentUndo{{Path: "p/a"}})
			return err
		}, store.ErrNotFound, store.ErrAttachmentState)
		if s := states(t, st); n != 1 || s != "1:live" && s != "1:deleting" {
			t.Fatalf("%d %s", n, s)
		}
		if states(t, st) == "1:live" {
			noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(1)}, "Bo", "R3", at))
			if n := twice(t, func() error { return store.GiveUpAttachment(ctx, q, due[0], end) }, store.ErrAttachmentState); n != 1 {
				t.Fatalf("given up %d times", n)
			}
		}
		// Nothing comes back from there, and nothing but it is dropped.
		if _, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsBucket, []store.AttachmentUndo{{Path: "p/a"}}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
		if _, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, f, nil, attT0); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatalf("a file that was given up became an attachment: %v", err)
		}
		noErr(t, store.AttachmentDeleteFailed(ctx, q, object(1), "down", end.Add(time.Minute)))
		if due, err := store.DueAttachments(ctx, q, store.AttachmentsBucket, end, 10); err != nil || len(due) != 0 {
			t.Fatalf("tried again at once: %+v %v", due, err)
		}
		if at, ok, err := store.NextAttachmentDue(ctx, q, store.AttachmentsBucket); err != nil || !ok || !at.Equal(end.Add(time.Minute)) {
			t.Fatalf("%s %v %v", at, ok, err)
		}
		noErr(t, store.AttachmentGone(ctx, q, object(1)))
		if s := states(t, st); s != "" {
			t.Fatal(s)
		}
	})
}

// A step meant for one state does nothing to a row in another.
func TestAStepLeavesARowInAnotherState(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		bucketSpaces(t, st, "S1")
		addFiles(t, st, "S1", file(1, "a", "A"))
		noErr(t, store.WriteAttachments(ctx, q, "S1", store.AttachmentsBucket, []store.Attachment{file(2, "b", "B")}, attT0))
		late := attT0.Add(1000 * time.Hour)
		for _, o := range []string{object(1), object(2)} {
			noErr(t, store.AttachmentGone(ctx, q, o))
			noErr(t, store.AttachmentDeleteFailed(ctx, q, o, "x", late))
		}
		for _, d := range []store.DueAttachment{{Object: object(1), State: store.AttachmentWriting}, {Object: object(1), State: store.AttachmentRemoved},
			{Object: object(1), State: store.AttachmentLive}, {Object: object(2), State: store.AttachmentRemoved}} {
			if err := store.GiveUpAttachment(ctx, q, d, late); !errors.Is(err, store.ErrAttachmentState) {
				t.Errorf("%+v: %v", d, err)
			}
		}
		// Not before its time either.
		if err := store.GiveUpAttachment(ctx, q, store.DueAttachment{Object: object(2), State: store.AttachmentWriting}, attT0.Add(time.Hour)); !errors.Is(err, store.ErrAttachmentState) {
			t.Error(err)
		}
		// All or none.
		if err := store.RemoveAttachments(ctx, q, "S1", []string{object(1), object(2)}, "Bo", "R", attT0); !errors.Is(err, store.ErrAttachmentState) {
			t.Error(err)
		}
		if s := states(t, st); s != "1:live 2:writing" {
			t.Fatal(s)
		}
	})
}

// Two uploads at one path: with the same contents the first stays and the other's
// file is left to the sweeper, with others the second is refused whole.
func TestTwoUploadsAtOnePath(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		bucketSpaces(t, st, "S1")
		one, same, other := []store.Attachment{file(1, "a", "A")}, []store.Attachment{file(2, "a", "A"), file(3, "b", "B")}, []store.Attachment{file(4, "c", "C"), file(5, "a", "X")}
		for _, f := range [][]store.Attachment{one, same, other} {
			noErr(t, store.WriteAttachments(ctx, q, "S1", store.AttachmentsBucket, f, attT0))
		}
		if _, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, one, nil, attT0); err != nil {
			t.Fatal(err)
		}
		if now, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, same, nil, attT0); err != nil || len(now) != 2 || now[0].Object != object(1) || now[1].Object != object(3) {
			t.Fatalf("%+v %v", now, err)
		}
		if _, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, other, nil, attT0); !errors.Is(err, store.ErrAttachmentExists) {
			t.Fatal(err)
		}
		if s := states(t, st); s != "1:live 2:writing 3:live 4:writing 5:writing" {
			t.Fatal(s)
		}
		if n, err := store.SpaceAttachmentBytes(ctx, q, "S1"); err != nil || n != 6 {
			t.Fatalf("%d %v", n, err)
		}
		if sb, err := store.GetSpaceBucket(ctx, q, "S1"); err != nil || sb.Used != store.AssetsUsed {
			t.Fatalf("%+v %v", sb, err)
		}
	})
}

// A file removed, added again and removed again: each removal has its own days and
// its own undo.
func TestEachRemovalHasItsOwnDays(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		bucketSpaces(t, st, "S1")
		addFiles(t, st, "S1", file(1, "a", "A"))
		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(1)}, "Bo", "R1", attT0))
		addFiles(t, st, "S1", file(2, "a", "B"))
		if _, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsBucket, []store.AttachmentUndo{{Path: "a", Removal: "R1"}}); !errors.Is(err, store.ErrAttachmentExists) {
			t.Fatalf("%v", err)
		}
		later := attT0.Add(20 * 24 * time.Hour)
		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(2)}, "Bo", "R2", later))
		if rs, err := store.RemovedAttachments(ctx, q, "S1", attT0); err != nil || len(rs) != 2 || rs[0].Removal != "R2" || rs[1].Removal != "R1" || rs[0].RemovedBy != "Bo" {
			t.Fatalf("%+v %v", rs, err)
		}
		end := attT0.Add(store.AttachmentUndoFor)
		due, err := store.DueAttachments(ctx, q, store.AttachmentsBucket, end, 10)
		if err != nil || len(due) != 1 || due[0].Object != object(1) {
			t.Fatalf("%+v %v", due, err)
		}
		back, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsBucket, []store.AttachmentUndo{{Path: "a"}})
		if err != nil || len(back) != 1 || back[0].Object != object(2) || back[0].BlobID != "B" || back[0].SHA256 != "sum-B" {
			t.Fatalf("%+v %v", back, err)
		}
	})
}

// A space that left the bucket, or is gone, takes nothing there any more, and does
// not leave while there is a file nobody knew of.
func TestASpaceLeavesTheBucketWithNothingInIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		bucketSpaces(t, st, "S1", "S2")
		addFiles(t, st, "S1", file(1, "a", "A"), file(2, "b", "B"))
		addFiles(t, st, "S2", file(3, "a", "A"))
		slow := []store.Attachment{file(4, "c", "C")}
		noErr(t, store.WriteAttachments(ctx, q, "S1", store.AttachmentsBucket, slow, attT0))
		now := attT0.Add(time.Minute)
		if err := store.LeaveBucket(ctx, q, "S1", map[string]bool{object(1): true}, now); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatalf("%v", err)
		}
		if err := store.UnplaceSpaceBucket(ctx, q, "S1", nil); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatalf("%v", err)
		}
		if _, err := store.PurgeAttachments(ctx, q, "S1", now); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatalf("the files of a space that is there were purged: %v", err)
		}
		if s := states(t, st); s != "1:live 2:live 3:live 4:writing" {
			t.Fatal(s)
		}
		noErr(t, store.LeaveBucket(ctx, q, "S1", map[string]bool{object(1): true, object(2): true}, now))
		if s := states(t, st); s != "1:deleting 2:deleting 3:live 4:deleting" {
			t.Fatal(s)
		}
		// What may still be written is deleted when its day is over.
		if due, err := store.DueAttachments(ctx, q, store.AttachmentsBucket, now, 10); err != nil || len(due) != 2 {
			t.Fatalf("%+v %v", due, err)
		}
		if _, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsBucket, slow, nil, attT0); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatalf("%v", err)
		}
		for _, id := range []string{"S1", "gone"} {
			if err := store.WriteAttachments(ctx, q, id, store.AttachmentsBucket, []store.Attachment{file(5, "d", "D")}, now); !errors.Is(err, store.ErrPlaceLeft) {
				t.Fatalf("%s: %v", id, err)
			}
		}
		if sb, err := store.GetSpaceBucket(ctx, q, "S1"); err != nil || sb.Active() {
			t.Fatalf("%+v %v", sb, err)
		}
		if held, err := store.BucketHeld(ctx, q); err != nil || !held {
			t.Fatal(held, err)
		}
	})
}

// A space leaves the disk only with the files that were seen in its repository, and only
// for the repository it has.
func TestASpaceLeavesTheDiskWithWhatItsRepositoryHas(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsDisk, attT0))
		put := func(files ...store.Attachment) {
			t.Helper()
			noErr(t, store.WriteAttachments(ctx, q, "S1", store.AttachmentsDisk, files, attT0))
			_, err := store.FinishAttachments(ctx, q, "S1", store.AttachmentsDisk, files, nil, attT0)
			noErr(t, err)
		}
		put(file(1, "a", "A"), file(2, "b", "B"), file(3, "c", "C"))
		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(3)}, "Bo", "R1", attT0))
		both, due := map[string]bool{object(1): true, object(2): true}, attT0.Add(time.Minute)
		if err := store.LeaveDisk(ctx, q, "S1", "u", both, due); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatalf("without a repository: %v", err)
		}
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", Role: store.RoleAssets, URL: "u", Branch: "main", State: store.RemoteOK, Updated: attT0}))
		if ids, err := store.PendingDiskMoves(ctx, q); err != nil || len(ids) != 1 || ids[0] != "S1" {
			t.Fatal(ids, err)
		}
		for name, had := range map[string]map[string]bool{"one fewer": {object(1): true}, "another": {object(1): true, object(3): true}, "one more": {object(1): true, object(2): true, object(3): true}} {
			if err := store.LeaveDisk(ctx, q, "S1", "u", had, due); !errors.Is(err, store.ErrAttachmentState) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if err := store.LeaveDisk(ctx, q, "S1", "other", both, due); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatalf("for another repository: %v", err)
		}
		if s := states(t, st); s != "1:live 2:live 3:removed" {
			t.Fatal(s)
		}
		// With a removal at the same time, one of the two is refused or both agree.
		removed := make(chan error, 1)
		go func() { removed <- store.RemoveAttachments(ctx, q, "S1", []string{object(2)}, "Bo", "R2", attT0) }()
		err, rerr := store.LeaveDisk(ctx, q, "S1", "u", both, due), <-removed
		if (err == nil) == (rerr == nil) {
			t.Fatalf("%v %v", err, rerr)
		}
		if err != nil {
			noErr(t, store.LeaveDisk(ctx, q, "S1", "u", map[string]bool{object(1): true}, due))
		}
		if p, err := store.SpaceAttachments(ctx, q, "S1"); err != nil || p != store.AttachmentsGit {
			t.Fatal(p, err)
		}
		if r, err := store.GetRemote(ctx, q, "S1", store.RoleAssets); err != nil || !r.Moved() {
			t.Fatalf("%+v %v", r, err)
		}
		if due, err := store.DueAttachments(ctx, q, store.AttachmentsDisk, attT0, 10); err != nil || len(due) != 0 {
			t.Fatalf("deleted at once: %+v %v", due, err)
		}
		// The undo is not made live on a disk the space has left, and its file can be given up.
		undo := []store.AttachmentUndo{{Path: "c", Removal: "R1"}}
		if _, err := store.RestoreAttachments(ctx, q, "S1", store.AttachmentsDisk, undo); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatal(err)
		}
		if rs, err := store.FindRemoved(ctx, q, "S1", undo); err != nil || len(rs) != 1 {
			t.Fatal(rs, err)
		}
		noErr(t, store.GiveUpRemoved(ctx, q, []string{object(3), object(1)}, attT0))
		if due, err := store.DueAttachments(ctx, q, store.AttachmentsDisk, attT0, 10); err != nil || len(due) != 1 || due[0].Object != object(3) {
			t.Fatalf("%+v %v", due, err)
		}
		if ids, err := store.PendingDiskMoves(ctx, q); err != nil || len(ids) != 0 {
			t.Fatal(ids, err)
		}
	})
}

func TestASpaceEntersTheDiskWithWhatArrived(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, attT0))
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", Role: store.RoleAssets, URL: "u", Branch: "main", State: store.RemoteOK, Updated: attT0}))
		files := []store.Attachment{file(1, "a", "A"), file(2, "b", "B"), file(3, "c", "C"), file(4, "d", "D")}
		noErr(t, store.WriteArrivals(ctx, q, "S1", files, attT0))
		noErr(t, store.ArrivalsWritten(ctx, q, files[:3]))
		there, err := store.Arrivals(ctx, q, "S1")
		if err != nil || len(there) != 4 || there[0].SHA256 != files[0].SHA256 || there[0].Bytes != files[0].Bytes || there[3].SHA256 != "" {
			t.Fatalf("%+v %v", there, err)
		}
		if live, err := store.LiveAttachments(ctx, q, "S1"); err != nil || len(live) != 0 {
			t.Fatalf("they count before they are the space's: %+v %v", live, err)
		}
		noErr(t, store.KeepArrivals(ctx, q, "S1", attT0.Add(time.Hour)))
		if due, err := store.DueAttachments(ctx, q, store.AttachmentsDisk, attT0.Add(store.AttachmentWriteFor), 10); err != nil || len(due) != 0 {
			t.Fatalf("%+v %v", due, err)
		}
		both := map[string]bool{object(1): true, object(2): true}
		for name, c := range map[string]struct {
			url  string
			had  map[string]bool
			want error
		}{
			"another repository":      {"other", both, store.ErrPlaceLeft},
			"one that is not whole":   {"u", map[string]bool{object(1): true, object(4): true}, store.ErrAttachmentState},
			"one that is not there":   {"u", map[string]bool{object(1): true, object(9): true}, store.ErrAttachmentState},
			"no repository is needed": {"", both, store.ErrPlaceLeft},
		} {
			if err := store.EnterDisk(ctx, q, "S1", c.url, c.had, false, attT0); !errors.Is(err, c.want) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if s := states(t, st); s != "1:writing 2:writing 3:writing 4:writing" {
			t.Fatal(s)
		}
		noErr(t, store.EnterDisk(ctx, q, "S1", "u", both, false, attT0))
		if s := states(t, st); s != "1:live 2:live 3:deleting 4:deleting" {
			t.Fatal(s)
		}
		if p, err := store.SpaceAttachments(ctx, q, "S1"); err != nil || p != store.AttachmentsDisk {
			t.Fatal(p, err)
		}
		if r, err := store.GetRemote(ctx, q, "S1", store.RoleAssets); err != nil || !r.MovedBack() {
			t.Fatalf("%+v %v", r, err)
		}
		// It is not one to be moved there again.
		if ids, err := store.PendingDiskMoves(ctx, q); err != nil || len(ids) != 0 {
			t.Fatal(ids, err)
		}
		if err := store.EnterDisk(ctx, q, "S1", "u", both, false, attT0); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatal(err)
		}
		if err := store.WriteArrivals(ctx, q, "S1", []store.Attachment{file(5, "e", "E")}, attT0); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatal(err)
		}

		// The repository goes with it.
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S2", "S2", "", "", store.AttachmentsGit, attT0))
		noErr(t, store.PutRemote(ctx, q, store.Remote{SpaceID: "S2", Role: store.RoleAssets, URL: "v", Branch: "main", State: store.RemoteOK, Updated: attT0}))
		noErr(t, store.EnterDisk(ctx, q, "S2", "v", nil, true, attT0))
		if _, err := store.GetRemote(ctx, q, "S2", store.RoleAssets); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// The same steps for files on the server's disk, and what only those have: a file that
// is lost gives its path to the new one.
func TestTheStepsOfAFileOnTheDisk(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const disk = store.AttachmentsDisk
		q := st.Q()
		bucketSpaces(t, st, "S1")
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "D1", "D1", "", "", disk, attT0))
		write := func(files ...store.Attachment) {
			t.Helper()
			noErr(t, store.WriteAttachments(ctx, q, "D1", disk, files, attT0))
		}
		finish := func(instead map[string]string, files ...store.Attachment) ([]store.Attachment, error) {
			return store.FinishAttachments(ctx, q, "D1", disk, files, instead, attT0.Add(time.Hour))
		}
		// A place is not another.
		if err := store.WriteAttachments(ctx, q, "S1", disk, []store.Attachment{file(9, "x", "X")}, attT0); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatal(err)
		}
		a, b := file(1, "a", "A"), file(2, "b", "B")
		write(a, b)
		_, err := finish(nil, a, b)
		noErr(t, err)
		if on, err := store.HasDiskAttachments(ctx, q, "D1"); err != nil || !on {
			t.Fatal(on, err)
		}
		if on, err := store.HasDiskAttachments(ctx, q, "S1"); err != nil || on {
			t.Fatal(on, err)
		}
		if got, err := store.AttachmentAt(ctx, q, "D1", "b"); err != nil || got.Object != b.Object || got.SHA256 != b.SHA256 {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := store.AttachmentAt(ctx, q, "D1", "c"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}

		// The file of a is lost: the new one takes its place, once.
		again, late := file(3, "a", "A"), file(4, "a", "A")
		write(again, late)
		if now, err := finish(map[string]string{"a": a.Object}, again); err != nil || len(now) != 1 || now[0].Object != again.Object {
			t.Fatalf("%+v %v", now, err)
		}
		if now, err := finish(map[string]string{"a": a.Object}, late); err != nil || now[0].Object != again.Object {
			t.Fatalf("%+v %v", now, err) // another was quicker
		}
		if s := states(t, st); s != "1:deleting 2:live 3:live 4:writing" {
			t.Fatal(s)
		}
		// With other contents nothing is replaced.
		other := file(5, "a", "X")
		write(other)
		if _, err := finish(map[string]string{"a": again.Object}, other); !errors.Is(err, store.ErrAttachmentExists) {
			t.Fatal(err)
		}
		// An upload that failed, or that nobody knows the end of: only what is still
		// being written goes.
		noErr(t, store.AttachmentsUnwritten(ctx, q, []string{again.Object, late.Object, other.Object}, attT0))
		if s := states(t, st); s != "1:deleting 2:live 3:live 4:deleting 5:deleting" {
			t.Fatal(s)
		}
		// Each place has its own due files.
		addFiles(t, st, "S1", file(6, "a", "A"))
		noErr(t, store.RemoveAttachments(ctx, q, "S1", []string{object(6)}, "", "R", attT0.Add(-60*24*time.Hour)))
		if due, err := store.DueAttachments(ctx, q, disk, attT0.Add(time.Hour), 10); err != nil || len(due) != 3 {
			t.Fatalf("%+v %v", due, err)
		}
		if n, err := store.AttachmentDeletesOwed(ctx, q, disk); err != nil || n != 3 {
			t.Fatal(n, err)
		}
		if at, ok, err := store.NextAttachmentDue(ctx, q, disk); err != nil || !ok || !at.Equal(attT0) {
			t.Fatal(at, ok, err)
		}

		// The undo of the very file that was looked at.
		noErr(t, store.RemoveAttachments(ctx, q, "D1", []string{b.Object}, "Bo", "R1", attT0))
		rs, err := store.FindRemoved(ctx, q, "D1", []store.AttachmentUndo{{Path: "b"}})
		if err != nil || len(rs) != 1 || rs[0].Object != b.Object {
			t.Fatalf("%+v %v", rs, err)
		}
		if _, err := store.RestoreAttachments(ctx, q, "D1", store.AttachmentsDisk, []store.AttachmentUndo{{Path: "b", Object: object(77)}}); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}

		// A purge takes the files, and leaves what is being written to its time.
		write(file(7, "z", "Z"))
		if _, err := store.PurgeAttachments(ctx, q, "D1", attT0); !errors.Is(err, store.ErrAttachmentState) {
			t.Fatalf("the files of a space that is there were purged: %v", err)
		}
		_, err = q.Exec(ctx, `DELETE FROM spaces WHERE id = 'D1'`)
		noErr(t, err)
		if n, err := store.PurgeAttachments(ctx, q, "D1", attT0); err != nil || n != 2 {
			t.Fatal(n, err)
		}
		if s := states(t, st); s != "1:deleting 2:deleting 3:deleting 4:deleting 5:deleting 6:removed 7:writing" {
			t.Fatal(s)
		}
		if _, err := finish(nil, file(7, "z", "Z")); !errors.Is(err, store.ErrPlaceLeft) {
			t.Fatal(err)
		}
	})
}

// The folder of the files is recorded once.
func TestTheDatabaseHasOneFolderOfAttachments(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		if _, err := store.AttachmentStoreID(ctx, q); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		if on, err := store.AnyOnDisk(ctx, q); err != nil || on {
			t.Fatal(on, err)
		}
		for range 2 {
			for _, id := range []string{"one", "two"} {
				if now, err := store.SetAttachmentStoreID(ctx, q, id); err != nil || now != "one" {
					t.Fatal(now, err)
				}
			}
		}
	})
}

func TestWhatThisVersionDoesNotServeIsNoAnswer(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S0", "S0", "", "", "", attT0); err == nil {
			t.Fatal("a space that does not say where its attachments are")
		}
		if _, err := q.Exec(ctx, `INSERT INTO spaces(id, name, created) VALUES ('S0', 'S0', 1)`); err == nil {
			t.Fatal("a space that leaves out where its attachments are")
		}
		noErr(t, store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsDisk, attT0))
		if _, err := store.GetSpaceBucket(ctx, q, "S1"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err) // it has nothing to do with the bucket
		}
		if err := store.PlaceSpaceBucket(ctx, q, "S1"); !errors.Is(err, store.ErrPlaceUnknown) {
			t.Fatal(err)
		}
		if err := store.PlaceSpaceBucket(ctx, q, "S2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestTheSweeperWaitsWhenTheClockJumped(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		at := attT0
		for _, c := range []struct {
			on     time.Duration
			hold   time.Duration
			jumped bool
		}{{0, 0, false}, {47 * time.Hour, 0, false}, {-5 * time.Minute, 0, false}, {49 * time.Hour, 24 * time.Hour, true}, {time.Hour, 23 * time.Hour, false},
			{23 * time.Hour, 0, false}, {-11 * time.Minute, 24 * time.Hour, true}, {-100 * 24 * time.Hour, 24 * time.Hour, true}, {25 * time.Hour, 0, false}} {
			at = at.Add(c.on)
			hold, jumped, err := store.SweepRound(ctx, st.Q(), at)
			if err != nil || jumped != c.jumped || hold.IsZero() != (c.hold == 0) || c.hold > 0 && !hold.Equal(at.Add(c.hold)) {
				t.Fatalf("%+v: %s %v %v", c, hold, jumped, err)
			}
		}
	})
}

// explained keeps the plan of every statement on the table.
type explained struct {
	store.Q
	t     *testing.T
	pg    bool
	plans map[string]string
}

func (e explained) explain(q string, args []any) {
	if !strings.Contains(q, "attachments") {
		return
	}
	ex := "EXPLAIN QUERY PLAN "
	if e.pg {
		ex = "EXPLAIN "
	}
	rows, err := e.Q.Query(ctx, ex+q, args...)
	if err != nil {
		e.t.Fatalf("%v in %s", err, q)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var plan []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		noErr(e.t, rows.Scan(ptrs...))
		plan = append(plan, fmt.Sprint(vals[len(vals)-1]))
	}
	e.plans[q] = strings.Join(plan, "\n")
}

func (e explained) Query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	e.explain(q, args)
	return e.Q.Query(ctx, q, args...)
}

func (e explained) QueryRow(ctx context.Context, q string, args ...any) *sql.Row {
	e.explain(q, args)
	return e.Q.QueryRow(ctx, q, args...)
}

func (e explained) Exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if !strings.HasPrefix(q, "INSERT") {
		e.explain(q, args)
	}
	return e.Q.Exec(ctx, q, args...)
}

// With many files no step reads the whole table.
func TestTheStatementsOnAttachmentsUseTheirIndexes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("makes 20,000 rows")
	}
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const n, spaces = 20000, 200
		ids := make([]string, spaces)
		for i := range ids {
			ids[i] = fmt.Sprintf("S%03d", i)
		}
		bucketSpaces(t, st, ids...)
		// Half are on the disk, as they will be: the bucket's index picks few.
		bulk(t, st, "attachments", "object_id, space_id, path, place, state, bytes, blob_id, sha256, created, removed_at, due", n, 500, func(i int) []any {
			place, state, due := "disk", "live", int64(0)
			if i%2 == 0 {
				place = "bucket"
			}
			if i%100 < 4 {
				state, due = []string{"writing", "removed", "deleting", "removed"}[i%100], attT0.Add(time.Duration(i)*time.Minute).UnixMilli()
			}
			return []any{object(i + 100), ids[i/2%spaces], fmt.Sprintf("p/%05d", i), place, state, 1, "B", "", 0, due, due}
		})
		analyze := `ANALYZE`
		if _, err := st.Q().Exec(ctx, analyze); err != nil {
			t.Fatal(err)
		}
		e := explained{t: t, pg: st.Dialect() == store.Postgres, plans: map[string]string{}}
		err := st.Tx(ctx, func(q store.Q) error {
			e.Q = q
			f := []store.Attachment{file(1, "x", "X")}
			noErr(t, store.WriteAttachments(ctx, e, "S001", store.AttachmentsBucket, f, attT0))
			_, err := store.FinishAttachments(ctx, e, "S001", store.AttachmentsBucket, f, nil, attT0)
			noErr(t, err)
			noErr(t, store.RemoveAttachments(ctx, e, "S001", []string{object(1)}, "", "R", attT0))
			_, err = store.RemovedAttachments(ctx, e, "S001", attT0)
			noErr(t, err)
			_, err = store.RestoreAttachments(ctx, e, "S001", store.AttachmentsBucket, []store.AttachmentUndo{{Path: "x"}})
			noErr(t, err)
			_, err = store.SpaceAttachmentBytes(ctx, e, "S001")
			noErr(t, err)
			_, err = store.DueAttachments(ctx, e, store.AttachmentsBucket, attT0, 100)
			noErr(t, err)
			_, _, err = store.NextAttachmentDue(ctx, e, store.AttachmentsBucket)
			noErr(t, err)
			_, err = store.AttachmentDeletesOwed(ctx, e, store.AttachmentsBucket)
			noErr(t, err)
			_, err = store.BucketHeld(ctx, e)
			noErr(t, err)
			noErr(t, store.PutOffAttachment(ctx, e, object(1), attT0))
			noErr(t, store.AttachmentDeleteFailed(ctx, e, object(1), "", attT0))
			noErr(t, store.AttachmentGone(ctx, e, object(1)))
			noErr(t, store.AttachmentsGone(ctx, e, []string{object(1), object(2)}))
			live, err := store.LiveAttachments(ctx, e, "S002")
			noErr(t, err)
			had := map[string]bool{}
			for _, a := range live {
				had[a.Object] = true
			}
			noErr(t, store.LeaveBucket(ctx, e, "S002", had, attT0))
			for _, place := range []string{store.AttachmentsBucket, store.AttachmentsDisk} {
				_, err = store.DueAttachments(ctx, e, place, attT0, 100)
				noErr(t, err)
				_, _, err = store.NextAttachmentDue(ctx, e, place)
				noErr(t, err)
				_, err = store.AttachmentDeletesOwed(ctx, e, place)
				noErr(t, err)
			}
			noErr(t, store.AttachmentsUnwritten(ctx, e, []string{object(1), object(2)}, attT0))
			_, err = store.HasDiskAttachments(ctx, e, "S001")
			noErr(t, err)
			if _, err = store.AttachmentAt(ctx, e, "S001", "nowhere"); !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
			_, err = store.PurgeAttachments(ctx, e, "S999", attT0)
			noErr(t, err)
			return nil
		})
		noErr(t, err)
		if len(e.plans) < 15 {
			t.Fatalf("only %d statements were looked at", len(e.plans))
		}
		for q, plan := range e.plans {
			if strings.Contains(q, "LIMIT 1)") {
				continue // whether there is any: it stops at the first
			}
			for _, line := range strings.Split(plan, "\n") {
				l := strings.TrimSpace(line)
				if strings.Contains(l, "Seq Scan on attachments") || strings.HasPrefix(l, "SCAN attachments") && !strings.Contains(l, "INDEX") {
					t.Errorf("reads the whole table: %s\n%s", q, plan)
				}
			}
			if strings.Contains(q, "state <> 'live'") && !strings.Contains(plan, "attachments_due") {
				t.Errorf("not by what is due: %s\n%s", q, plan)
			}
		}
	})
}

// holdAfterRead sets the hold of the other place's sweeper once this round has read what
// there is.
type holdAfterRead struct {
	store.Q
	until int64
	done  bool
}

func (h *holdAfterRead) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if !h.done && strings.HasPrefix(query, `UPDATE attachment_sweep`) {
		h.done = true
		if _, err := h.Q.Exec(ctx, `UPDATE attachment_sweep SET hold_until = ? WHERE id = 1`, h.until); err != nil {
			return nil, err
		}
	}
	return h.Q.Exec(ctx, query, args...)
}

// Two sweepers look at the clock at once: the one that saw nothing does not end the
// hold the other has just set.
func TestARoundLeavesTheHoldOfTheOther(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, now := context.Background(), time.UnixMilli(1_800_000_000_000)
		if _, _, err := store.SweepRound(ctx, s.Q(), now); err != nil {
			t.Fatal(err)
		}
		until := now.Add(24 * time.Hour)
		if err := s.Tx(ctx, func(q store.Q) error {
			_, _, err := store.SweepRound(ctx, &holdAfterRead{Q: q, until: until.UnixMilli()}, now.Add(5*time.Minute))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if hold, _, err := store.SweepRound(ctx, s.Q(), now.Add(10*time.Minute)); err != nil || !hold.Equal(until) {
			t.Fatalf("the hold is %v, %v", hold, err)
		}
	})
}
