package store_test

import (
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The queries of the prefetch and of the waits (3.5, part 3), on every database.

func TestPrefetchSpacesAreTheEvictedAndArchivedOnesWithAnOkRemote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := store.InsertUser(ctx, q, store.User{ID: "U1", Username: "u1", Name: "u1", Role: "member", Created: t0}); err != nil {
			t.Fatal(err)
		}
		mk := func(id, cache string) {
			t.Helper()
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.AddMember(ctx, q, id, "U1", "owner", t0); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: id, URL: "https://example.test/" + id + ".git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: t0}); err != nil {
				t.Fatal(err)
			}
			if err := store.SetSpaceSize(ctx, q, id, 1000, t0); err != nil {
				t.Fatal(err)
			}
			if cache != "" {
				if err := store.NoteCloneGone(ctx, q, id, t0); err != nil {
					t.Fatal(err)
				}
				if err := store.SetSpaceCache(ctx, q, id, cache); err != nil {
					t.Fatal(err)
				}
			}
		}
		mk("EV", store.CacheEvicted)
		mk("AR", store.CacheEvicted)
		if err := store.SetSpaceArchived(ctx, q, "AR", t0); err != nil {
			t.Fatal(err)
		}
		mk("FULL", "")
		mk("OFF", store.CacheEvicted)
		mk("PIN", store.CacheEvicted)
		if err := store.UpdateRemoteStatus(ctx, q, "OFF", store.RoleContent, store.RemoteStatus{State: store.RemoteOffline}, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpacePinned(ctx, q, "PIN", true); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `UPDATE spaces SET last_used = ? WHERE id = 'EV'`, t0.Add(48*time.Hour).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `INSERT INTO favorites(user_id, space_id, kind, target, position, created) VALUES ('U1', 'AR', 'page', 'P1', 1, 1)`); err != nil {
			t.Fatal(err)
		}
		// Another person's favourite is not this one's.
		if err := store.InsertUser(ctx, q, store.User{ID: "U2", Username: "u2", Name: "u2", Role: "member", Created: t0}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Exec(ctx, `INSERT INTO favorites(user_id, space_id, kind, target, position, created) VALUES ('U2', 'EV', 'page', 'P1', 1, 1)`); err != nil {
			t.Fatal(err)
		}
		got, err := store.PrefetchSpaces(ctx, q, "U1", []string{"EV", "AR", "FULL", "OFF", "PIN", "NOSUCH"})
		if err != nil {
			t.Fatal(err)
		}
		by := map[string]store.PrefetchSpace{}
		for _, p := range got {
			by[p.ID] = p
		}
		if len(by) != 2 || by["EV"].ID == "" || by["AR"].ID == "" {
			t.Fatalf("%+v", got)
		}
		if ev := by["EV"]; ev.Favourite || ev.RestoreBytes != 1000 || !ev.LastUsed.Equal(t0.Add(48*time.Hour)) || ev.TenantID != store.DefaultTenantID {
			t.Fatalf("%+v", ev)
		}
		if ar := by["AR"]; !ar.Favourite {
			t.Fatalf("%+v", ar)
		}
		// More ids than one query takes: asked in chunks, all found.
		ids := make([]string, 0, 1200)
		for i := 0; i < 1200; i++ {
			ids = append(ids, fmt.Sprintf("NOSUCH%04d", i))
		}
		ids[3], ids[1199] = "EV", "AR"
		if got, err = store.PrefetchSpaces(ctx, q, "U1", ids); err != nil || len(got) != 2 {
			t.Fatalf("%+v %v", got, err)
		}
		if got, err = store.PrefetchSpaces(ctx, q, "U1", nil); err != nil || len(got) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
	})
}

func TestARecordsPrefixAndItsDeletion(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Now()
		for k, v := range map[string]string{"storage.waits.site": "a", "storage.waits.t.X": "b", "storage.pressure": "c", "storage.waitsX": "d"} {
			if _, err := store.PutRecord(ctx, q, k, v, now); err != nil {
				t.Fatal(err)
			}
		}
		got, err := store.ListRecords(ctx, q, "storage.waits.")
		if err != nil || len(got) != 2 || got["storage.waits.site"] != "a" || got["storage.waits.t.X"] != "b" {
			t.Fatalf("%v %v", got, err)
		}
		if err := store.DeleteRecord(ctx, q, "storage.waits.site"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteRecord(ctx, q, "storage.waits.none"); err != nil {
			t.Fatal(err)
		}
		if got, _ = store.ListRecords(ctx, q, "storage.waits."); len(got) != 1 {
			t.Fatalf("%v", got)
		}
	})
}

func TestWhenAPersonWasLastActiveBeforeTheirLatestVisit(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		t0 := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		for _, id := range []string{"NEW", "OLD"} {
			if err := store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: t0.Add(-100 * 24 * time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		if at, err := store.UserLastActive(ctx, q, "OLD"); err != nil || !at.IsZero() {
			t.Fatalf("never active: %v %v", at, err)
		}
		if at, err := store.UserLastActive(ctx, q, "NOBODY"); err != nil || !at.IsZero() {
			t.Fatalf("nobody: %v %v", at, err)
		}
		old := t0.Add(-60 * 24 * time.Hour)
		if _, err := q.Exec(ctx, `UPDATE users SET last_active = ? WHERE id = 'OLD'`, old.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if at, err := store.UserLastActive(ctx, q, "OLD"); err != nil || !at.Equal(old) {
			t.Fatalf("%v %v", at, err)
		}
		if _, ok := st.PriorActive("OLD"); ok {
			t.Fatal("known before anything was written")
		}
		// The first request of a visit overwrites last_active; the one before it is what the store remembers.
		if err := st.NoteActive(ctx, "OLD", "", t0); err != nil {
			t.Fatal(err)
		}
		if at, err := store.UserLastActive(ctx, q, "OLD"); err != nil || !at.Equal(t0) {
			t.Fatalf("%v %v", at, err)
		}
		if at, ok := st.PriorActive("OLD"); !ok || !at.Equal(old) {
			t.Fatalf("prior %v %v", at, ok)
		}
		// A request later in the visit (nothing is written within the hour) leaves it.
		if err := st.NoteActive(ctx, "OLD", "", t0.Add(10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if at, _ := st.PriorActive("OLD"); !at.Equal(old) {
			t.Fatalf("prior %v", at)
		}
		// A person never active before has a prior of nothing, which is known.
		if err := st.NoteActive(ctx, "NEW", "", t0); err != nil {
			t.Fatal(err)
		}
		if at, ok := st.PriorActive("NEW"); !ok || !at.IsZero() {
			t.Fatalf("prior %v %v", at, ok)
		}
		// A restart forgets it.
		st.ForgetNotedActive()
		if _, ok := st.PriorActive("OLD"); ok {
			t.Fatal("remembered after a restart")
		}
	})
}

func TestTheIdleCandidatesOfOneTenant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "TEN1", Slug: "ten1", Name: "Ten1", Created: t0, Updated: t0}); err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"A1", "A2", "B1", "B2"} {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: id, URL: "https://example.test/" + id + ".git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: t0}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Exec(ctx, `UPDATE spaces SET last_used = ? WHERE id = ?`, t0.Add(time.Duration(i)*time.Hour).UnixMilli(), id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := q.Exec(ctx, `UPDATE spaces SET tenant_id = 'TEN1' WHERE id IN ('B1', 'B2')`); err != nil {
			t.Fatal(err)
		}
		f := store.IdleQuery{Before: t0.Add(100 * time.Hour), ProtectBefore: t0.Add(100 * time.Hour), Limit: 10}
		ids := func(f store.IdleQuery) []string {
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
		if got := ids(f); fmt.Sprint(got) != "[A1 A2 B1 B2]" {
			t.Fatalf("every tenant: %v", got)
		}
		f.TenantID = "TEN1"
		if got := ids(f); fmt.Sprint(got) != "[B1 B2]" {
			t.Fatalf("one tenant: %v", got)
		}
		f.Limit = 1
		if got := ids(f); fmt.Sprint(got) != "[B1]" {
			t.Fatalf("one tenant, one: %v", got)
		}
		f.TenantID = store.DefaultTenantID
		f.Archive = true // none is evicted
		if got := ids(f); len(got) != 0 {
			t.Fatalf("%v", got)
		}
	})
}
