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
		if n, err := store.DeleteMailOutboxBefore(ctx, st.Q(), now.Add(-24*time.Hour)); err != nil || n != 1 {
			t.Fatalf("deleted %d, %v", n, err)
		}
		if err := store.DeleteMailOutbox(ctx, st.Q(), "b"); err != nil {
			t.Fatal(err)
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
