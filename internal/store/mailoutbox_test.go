package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A kept notice reads back as it was written, oldest first; the ones before a
// time go in one statement, and deleting one that is not there is no error.
func TestMailOutbox(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
		rows := []store.MailOutboxRow{
			{ID: "b", Kind: "email_changed", Route: "t1", Owner: "t1", Security: true, To: "b@example.test", Subject: "s é", Text: "t", HTML: "<p>t</p>", FromName: "Acme via Site", Queued: now.Add(-time.Hour)},
			{ID: "a", Kind: "account_notice", To: "a@example.test", Subject: "s", Text: "t", HTML: "h", Queued: now.Add(-30 * time.Hour)},
			{ID: "c", Kind: "join_denied", To: "c@example.test", Subject: "s", Text: "t", HTML: "h", Queued: now},
		}
		for _, r := range rows {
			if err := store.InsertMailOutbox(ctx, st.Q(), r); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertMailOutbox(ctx, st.Q(), rows[0]); err == nil {
			t.Fatal("an id was kept twice")
		}
		got, err := store.ListMailOutbox(ctx, st.Q())
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" {
			t.Fatalf("%+v", got)
		}
		if b := got[1]; b != rows[0] {
			t.Fatalf("read back %+v, wrote %+v", b, rows[0])
		}
		// b is handed over, refused, handed over again; c is handed over and refused.
		for _, h := range []struct {
			id     string
			handed bool
		}{{"b", true}, {"b", false}, {"b", true}, {"c", true}, {"c", false}, {"gone", true}} {
			if err := store.SetMailOutboxHanded(ctx, st.Q(), h.id, h.handed); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ = store.ListMailOutbox(ctx, st.Q()); len(got) != 3 || got[0].Handed || !got[1].Handed || got[2].Handed {
			t.Fatalf("%+v", got)
		}
		if n, err := store.DeleteMailOutboxBefore(ctx, st.Q(), now.Add(-24*time.Hour)); err != nil || n != 1 {
			t.Fatalf("deleted %d, %v", n, err)
		}
		if n, err := store.DeleteMailOutboxHanded(ctx, st.Q()); err != nil || n != 1 {
			t.Fatalf("deleted %d that were handed over, %v", n, err)
		}
		if err := store.DeleteMailOutbox(ctx, st.Q(), "b"); err != nil {
			t.Fatal(err)
		}
		got, _ = store.ListMailOutbox(ctx, st.Q())
		if len(got) != 1 || got[0].ID != "c" {
			t.Fatalf("%+v", got)
		}
	})
}

// Deleting a tenant deletes the notices that go by its sender or are charged to it.
func TestDeletingATenantDeletesItsOutboxRows(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T000000009", Slug: "tmp", Name: "Tmp", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for _, r := range []store.MailOutboxRow{
			{ID: "route", Route: "T000000009", Owner: "T000000009"}, {ID: "owner", Owner: "T000000009"}, {ID: "other", Owner: store.DefaultTenantID},
		} {
			r.Kind, r.To, r.Subject, r.Text, r.HTML, r.Queued = "email_changed", "a@example.test", "s", "t", "h", now
			if err := store.InsertMailOutbox(ctx, st.Q(), r); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.DeleteTenant(ctx, "T000000009"); err != nil {
			t.Fatal(err)
		}
		got, _ := store.ListMailOutbox(ctx, st.Q())
		if len(got) != 1 || got[0].ID != "other" {
			t.Fatalf("%+v", got)
		}
	})
}

// Purging a person deletes the notices to any address they held, however it is written.
func TestPurgingAPersonDeletesTheNoticesToTheirAddresses(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		addPerson(t, q, "GONE", store.DefaultTenantID, "Gone@Example.test", true)
		addPerson(t, q, "STAYS", store.DefaultTenantID, "stays@example.test", true)
		now := time.Now()
		for id, to := range map[string]string{"g1": "gone@example.test", "g2": "GONE@example.test", "s1": "stays@example.test"} {
			err := store.InsertMailOutbox(ctx, q, store.MailOutboxRow{ID: id, Kind: "email_changed", To: to, Subject: "s", Text: "t", HTML: "h", Queued: now})
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := q.Exec(ctx, `UPDATE users SET deleted_at = ?, recycle_item = 'R1' WHERE id = 'GONE'`, now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.PurgeUserData(ctx, q, "GONE", "R1", now) }); err != nil {
			t.Fatal(err)
		}
		got, _ := store.ListMailOutbox(ctx, q)
		if len(got) != 1 || got[0].ID != "s1" {
			t.Fatalf("%+v", got)
		}
	})
}
