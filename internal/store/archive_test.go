package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The queries of the archive (3.5), on every database: the cache state, the
// sizes the archive keeps, the candidates of the controller's steps and what a
// restore notes.
func TestTheArchiveRecordsAndItsCandidates(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		day := 24 * time.Hour
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := store.InsertUser(ctx, q, store.User{ID: "U1", Username: "u1", Name: "u1", Role: "member", Created: t0}); err != nil {
			t.Fatal(err)
		}
		// Five spaces that follow a remote and one that does not.
		ids := []string{"S1", "S2", "S3", "S4", "S5"}
		for _, id := range append(ids, "L1") {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, q, id, "U1", "owner", t0); err != nil {
				t.Fatal(err)
			}
			if id != "L1" {
				if err := store.PutRemote(ctx, q, store.Remote{SpaceID: id, URL: "https://example.test/" + id + ".git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: t0}); err != nil {
					t.Fatal(err)
				}
			}
		}
		// Each was measured (a clone of 1000 bytes) and evicted, so its index weighs 10.
		for _, id := range ids {
			if err := store.SetSpaceSize(ctx, q, id, 1000, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.NoteCloneGone(ctx, q, id, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.SetSpaceIndexBytes(ctx, q, id, 10); err != nil {
				t.Fatal(err)
			}
			if err := store.SetSpaceCache(ctx, q, id, store.CacheEvicted); err != nil {
				t.Fatal(err)
			}
		}
		// What a restore fetches is what the clone held, and a second eviction never forgets it.
		got, err := store.GetSpaceStorage(ctx, q, "S1")
		if err != nil || got.RestoreBytes != 1000 || got.SizeBytes != 0 || got.Kept || !got.ArchivedAt.IsZero() || !got.RestoredAt.IsZero() {
			t.Fatalf("%+v %v", got, err)
		}
		if err := store.NoteCloneGone(ctx, q, "S1", t0); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetSpaceStorage(ctx, q, "S1"); got.RestoreBytes != 1000 {
			t.Fatalf("a clone that is gone already forgot its size: %+v", got)
		}
		// All of them are used a day apart, S1 the longest ago.
		for i, id := range ids {
			if err := store.TouchSpaceUsed(ctx, q, id, t0.Add(time.Duration(i+1)*day)); err != nil {
				t.Fatal(err)
			}
		}
		query := func(mod func(*store.IdleQuery)) []string {
			t.Helper()
			f := store.IdleQuery{Archive: true, Before: t0.Add(100 * day), ProtectBefore: t0.Add(100 * day), Limit: 10}
			if mod != nil {
				mod(&f)
			}
			cs, err := store.IdleSpaces(ctx, q, f)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, c := range cs {
				out = append(out, c.ID)
			}
			return out
		}
		eq := func(got []string, want ...string) {
			t.Helper()
			if len(got) != len(want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for i := range got {
				if got[i] != want[i] {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
		}
		// The least recently used first; a local space is never a candidate.
		eq(query(nil), "S1", "S2", "S3", "S4", "S5")
		eq(query(func(f *store.IdleQuery) { f.Limit = 2 }), "S1", "S2")
		// Not idle for the days: the cut is on the last use.
		eq(query(func(f *store.IdleQuery) { f.Before = t0.Add(2*day + time.Hour) }), "S1", "S2")
		// A tenant with fewer days has its later cutoff.
		if err := st.CreateTenant(ctx, store.Tenant{ID: "TEN1", Slug: "ten1", Name: "Ten1", Created: t0, Updated: t0}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `UPDATE spaces SET tenant_id = 'TEN1' WHERE id IN ('S4', 'S5')`); err != nil {
			t.Fatal(err)
		}
		eq(query(func(f *store.IdleQuery) {
			f.Before = t0.Add(2*day + time.Hour)
			f.TenantBefore = map[string]time.Time{"TEN1": t0.Add(4*day + time.Hour)}
		}), "S1", "S2", "S4")
		// Kept: not archived (but evictable); pinned and exempt: neither.
		if err := store.SetSpaceKept(ctx, q, "S1", true); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpacePinned(ctx, q, "S2", true); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceExempt(ctx, q, "S3", true); err != nil {
			t.Fatal(err)
		}
		eq(query(nil), "S4", "S5")
		if got, _ = store.GetSpaceStorage(ctx, q, "S1"); !got.Kept {
			t.Fatal("the keep was not stored")
		}
		// Restored within the protection: not a candidate whatever its last use.
		if _, err := q.Exec(ctx, `UPDATE spaces SET restored_at = ? WHERE id = 'S4'`, t0.Add(99*day).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		eq(query(func(f *store.IdleQuery) { f.ProtectBefore = t0.Add(50 * day) }), "S5")
		// A remote that is not ok: not a candidate.
		if err := store.UpdateRemoteStatus(ctx, q, "S5", store.RoleContent, store.RemoteStatus{State: store.RemoteOffline}, t0); err != nil {
			t.Fatal(err)
		}
		eq(query(nil), "S4")
		// A space that has its clone is a candidate of the eviction, not of the archive; an archived one of neither.
		if err := store.SetSpaceCache(ctx, q, "S4", store.CacheFull); err != nil {
			t.Fatal(err)
		}
		eq(query(nil))
		eq(query(func(f *store.IdleQuery) { f.Archive = false }), "S4")
		// What the score looks at: the favourites and the members' last sign-in, from the same query.
		if _, err := q.Exec(ctx, `INSERT INTO favorites(user_id, space_id, kind, target, position, created) VALUES ('U1', 'S4', 'page', 'P1', 1, 1)`); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `UPDATE users SET last_active = ? WHERE id = 'U1'`, t0.Add(50*day).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		cs, err := store.IdleSpaces(ctx, q, store.IdleQuery{Before: t0.Add(100 * day), ProtectBefore: t0.Add(100 * day), Limit: 10})
		if err != nil || len(cs) != 1 || cs[0].Favourites != 1 || !cs[0].MembersActive.Equal(t0.Add(50*day)) || cs[0].TenantID != "TEN1" || cs[0].RestoreBytes != 1000 {
			t.Fatalf("%+v %v", cs, err)
		}
	})
}

func TestArchivingAndRestoringASpaceInTheStateDatabase(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://example.test/x.git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: t0}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceSize(ctx, q, "S1", 4000, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceIndexBytes(ctx, q, "S1", 300); err != nil {
			t.Fatal(err)
		}
		sum, err := store.SumStorage(ctx, q)
		if err != nil || sum.CloneBytes != 4000 || sum.IndexBytes != 300 || sum.Archived != 0 || sum.Full != 1 {
			t.Fatalf("%+v %v", sum, err)
		}
		// Evicting and archiving it: the clone and the index weigh nothing, and the size is kept for the restore.
		if err := store.NoteCloneGone(ctx, q, "S1", t0); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceCache(ctx, q, "S1", store.CacheArchiving); err != nil {
			t.Fatal(err)
		}
		at := t0.Add(time.Hour)
		if err := store.SetSpaceArchived(ctx, q, "S1", at); err != nil {
			t.Fatal(err)
		}
		got, err := store.GetSpaceStorage(ctx, q, "S1")
		if err != nil || got.Cache != store.CacheArchived || !got.ArchivedAt.Equal(at) || got.IndexBytes != 0 || got.SizeBytes != 0 || got.RestoreBytes != 4000 {
			t.Fatalf("%+v %v", got, err)
		}
		sum, err = store.SumStorage(ctx, q)
		if err != nil || sum.CloneBytes != 0 || sum.IndexBytes != 0 || sum.Archived != 1 || sum.Full != 0 || sum.Evicted != 0 {
			t.Fatalf("%+v %v", sum, err)
		}
		times, err := store.ArchivedAt(ctx, q)
		if err != nil || len(times) != 1 || !times["S1"].Equal(at) {
			t.Fatalf("%v %v", times, err)
		}
		// The recording of a clone never undoes an archive.
		if wrote, err := store.SetSpaceCacheKept(ctx, q, "S1", store.CachePartial); err != nil || wrote {
			t.Fatalf("an archive was undone by the record of a clone: %v %v", wrote, err)
		}
		// Archived spaces are what the list's filter says, and the tenant's usage counts them.
		rows, _, err := store.ListAllSpaces(ctx, q, store.AllTenants(), store.SpaceFilter{Cache: "archived", Limit: 10})
		if err != nil || len(rows) != 1 || rows[0].Storage.ArchivedAt.IsZero() || rows[0].Storage.Kept {
			t.Fatalf("%+v %v", rows, err)
		}
		held, err := store.TenantHeldBytes(ctx, q, []string{store.DefaultTenantID})
		if err != nil || held[store.DefaultTenantID] != 0 {
			t.Fatalf("an archived space holds bytes: %v %v", held, err)
		}
		// Restored: the text is back, and the controller leaves it alone from then on.
		if err := store.SetSpaceCache(ctx, q, "S1", store.CachePartial); err != nil {
			t.Fatal(err)
		}
		rt := t0.Add(2 * time.Hour)
		if err := store.NoteRestored(ctx, q, "S1", rt); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.GetSpaceStorage(ctx, q, "S1"); !got.ArchivedAt.IsZero() || !got.RestoredAt.Equal(rt) || got.Cache != store.CachePartial {
			t.Fatalf("%+v", got)
		}
		if times, _ = store.ArchivedAt(ctx, q); len(times) != 0 {
			t.Fatalf("%v", times)
		}
	})
}
