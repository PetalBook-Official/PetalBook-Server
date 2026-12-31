package store_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// restoredCopy is a database a dump of st was loaded into, opened again.
func restoredCopy(t *testing.T, backend string, d *dumped, made, now time.Time) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	target := storetest.Target(t, backend, false)
	st, err := store.OpenForRestore(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Load(ctx, d.baseline, d.tables, d.open, made, now); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st, err = store.Open(ctx, target); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, target
}

func TestARestoredSiteIsHeldUntilItIsReleased(t *testing.T) {
	t.Parallel()
	for _, backend := range storetest.Backends() {
		for _, send := range []bool{false, true} {
			name := backend + " drops the mail"
			if send {
				name = backend + " sends the mail"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				from := storetest.Target(t, backend, true)
				src, err := store.Open(ctx, from)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				if _, held := src.Held(); held {
					t.Fatal("a new site is held")
				}
				if !src.WaitReleased(ctx) {
					t.Fatal("a new site waits for a release")
				}
				now := time.Now().Truncate(time.Millisecond)
				ms := func(t time.Time) int64 { return t.UnixMilli() }
				for _, q := range []struct {
					sql  string
					args []any
				}{
					{`INSERT INTO users(id, username, name, created) VALUES ('U1', 'ada', 'Ada', 1)`, nil},
					{`INSERT INTO mail_outbox(id, kind, route, owner, security, to_addr, subject, body_text, body_html, from_name, queued) VALUES ('M1', 'email_changed', '', '', 1, 'a@example.test', 's', 't', 'h', '', ?)`, []any{ms(now.Add(-time.Hour))}},
					{`INSERT INTO todos(id, user_id, title, next_fire, remind_at, sort_key, tz, channels, created, updated) VALUES ('T1', 'U1', 'due', ?, ?, 1, 'UTC', 3, 1, 1)`, []any{ms(now.Add(-time.Minute)), ms(now.Add(-time.Minute))}},
					{`INSERT INTO todos(id, user_id, title, next_fire, remind_at, sort_key, tz, channels, created, updated) VALUES ('T2', 'U1', 'later', ?, ?, 1, 'UTC', 3, 1, 1)`, []any{ms(now.Add(time.Hour)), ms(now.Add(time.Hour))}},
					{`INSERT INTO todos(id, user_id, title, mail_at, sort_key, tz, channels, created, updated) VALUES ('T3', 'U1', 'told', ?, 1, 'UTC', 3, 1, 1)`, []any{ms(now.Add(-time.Minute))}},
					{`INSERT INTO jobs(id, tenant_id, kind, state, created, updated) VALUES ('J1', '0000000000', 'storage.move', 'queued', 1, 1)`, nil},
				} {
					if _, err := src.Q().Exec(ctx, q.sql, q.args...); err != nil {
						t.Fatalf("%s: %v", q.sql, err)
					}
				}
				// Attachments: given up, due while the site was held, and not due yet.
				for i, a := range []struct {
					place, state string
					due          time.Time
				}{
					{"disk", "deleting", now.Add(time.Hour)}, {"disk", "removed", now.Add(-time.Hour)}, {"disk", "removed", now.Add(time.Hour)}, {"disk", "live", time.UnixMilli(0)},
					{"bucket", "deleting", now}, {"bucket", "removed", now.Add(time.Hour)}, {"bucket", "live", time.UnixMilli(0)},
				} {
					if _, err := src.Q().Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES (?, 'S', ?, ?, ?, 1, 'b', 's', 1, ?)`,
						fmt.Sprintf("%032d", i), fmt.Sprint(i), a.place, a.state, ms(a.due)); err != nil {
						t.Fatal(err)
					}
				}
				st, target := restoredCopy(t, backend, dumpAll(t, from), now.Add(-time.Second), now)
				h, held := st.Held()
				if !held || !h.Since.Equal(now) {
					t.Fatalf("%+v, held %v", h, held)
				}
				w, err := store.ReadHeldWork(ctx, st.Q(), h, now)
				if err != nil || w.Mails != 1 || w.Reminders != 2 || w.Jobs != 1 || w.DiskDeletes != 2 || w.BucketDeletes != 1 {
					t.Fatalf("%+v, %v", w, err)
				}
				// What the restored site itself queued is not the backup's.
				if err := store.InsertMailOutbox(ctx, st.Q(), store.MailOutboxRow{ID: "M2", Kind: "email_changed", To: "b@example.test", Subject: "s", Text: "t", HTML: "h", Queued: now.Add(time.Second)}); err != nil {
					t.Fatal(err)
				}
				short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
				if st.WaitReleased(short) {
					t.Fatal("a held site does not wait")
				}
				// Another process releases it; the serving one sees it.
				other, err := store.Open(ctx, target)
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if ok, err := other.ReleaseHold(ctx, send, now); err != nil || !ok {
					t.Fatalf("released %v, %v", ok, err)
				}
				st.WatchHold(ctx)
				if _, held := st.Held(); held || !st.WaitReleased(ctx) {
					t.Fatal("still held")
				}
				if ok, err := st.ReleaseHold(ctx, send, now); err != nil || ok {
					t.Fatalf("released twice: %v, %v", ok, err)
				}
				var ids []string
				rows, err := store.ListMailOutbox(ctx, st.Q())
				if err != nil {
					t.Fatal(err)
				}
				for _, r := range rows {
					ids = append(ids, r.ID)
				}
				want := "M2"
				if send {
					want = "M1 M2"
				}
				if got := strings.Join(ids, " "); got != want {
					t.Errorf("the outbox holds %s, want %s", got, want)
				}
				var due, later int64
				var mails int
				st.Q().QueryRow(ctx, `SELECT next_fire FROM todos WHERE id = 'T1'`).Scan(&due)
				st.Q().QueryRow(ctx, `SELECT next_fire FROM todos WHERE id = 'T2'`).Scan(&later)
				st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM todos WHERE mail_at IS NOT NULL`).Scan(&mails)
				if send && (due != ms(now.Add(-time.Minute)) || mails != 1) {
					t.Errorf("the reminders changed: due %d, %d mails", due, mails)
				}
				if !send && (due > ms(now.Add(-time.Hour-time.Minute)) || mails != 0) {
					t.Errorf("a reminder that came due would still be mailed: due %d, %d mails", due, mails)
				}
				if later != ms(now.Add(time.Hour)) {
					t.Errorf("a reminder of later moved to %d", later)
				}
			})
		}
	}
}
