package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/backup"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// tableText is every row of a table as text, sorted.
func tableText(t *testing.T, st *store.Store, table string) []string {
	t.Helper()
	rows, err := st.Q().Query(context.Background(), `SELECT * FROM `+table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%#v", vals))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// checkDecided fails for a name in a data directory that internal/backup does not know.
func checkDecided(t *testing.T, data string) {
	t.Helper()
	ents, err := os.ReadDir(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if !backup.Decided(e.Name()) {
			t.Errorf("a server made %s in its data directory: decide in internal/backup/decisions.go whether a backup holds it", e.Name())
		}
	}
}

// The whole of it on made-up data: what the backup brings is there again, table by table;
// a server on it lets people in and does nothing of what waited, over a restart too, until
// it is released, and then goes on.
func TestARestoredServerWaitsForTheRelease(t *testing.T) {
	needGit(t)
	t.Parallel()
	ctx := context.Background()
	for _, backend := range storetest.Backends() {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			s := startSite(t, backend)
			page := s.addPage("Kept", "kept text\n")
			waitCommitted(t, filepath.Join(s.data, "spaces", s.sid), 1)
			checkDecided(t, s.data)
			if err := s.srv.stop(); err != nil {
				t.Fatal(err)
			}
			target := s.db
			if target == "" {
				target = filepath.Join(s.data, "petalbook.db")
			}
			src, err := store.Open(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			var admin string
			if err := src.Q().QueryRow(ctx, `SELECT id FROM users WHERE username = ?`, s.name).Scan(&admin); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			ago := now.Add(-time.Hour).UnixMilli()
			image := "00112233445566778899aabbccddeeff"
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO users(id, username, name, created) VALUES ('BO', 'bo', 'Bo', ?)`, []any{ago}},
				{`INSERT INTO account_deletions(user_id, asked, due, next) VALUES ('BO', ?, ?, ?)`, []any{ago, ago, ago}},
				{`INSERT INTO users(id, username, name, created) VALUES ('CY', 'cy', 'Cy', ?)`, []any{ago}},
				{`INSERT INTO person_blocks(user_id, blocked, created) VALUES (?, 'CY', ?)`, []any{admin, ago}},
				{`INSERT INTO invites(id, token_hash, role, created_by, created, expires, email, email_key) VALUES ('IN1', 'hash', 'member', ?, ?, ?, 'di@example.test', 'di@example.test')`, []any{admin, ago, now.Add(24 * time.Hour).UnixMilli()}},
				{`INSERT INTO space_invites(space_id, user_id, role, invited_by, created) VALUES (?, 'CY', 'viewer', ?, ?)`, []any{s.sid, admin, ago}},
				{`INSERT INTO layered_settings(layer, layer_id, key, value, updated) VALUES ('site', '', 'moderation.words', '{"refuse":["badword"],"flag":[],"allow":[]}', ?)`, []any{ago}},
				{`INSERT INTO reports(id, to_kind, tenant_id, kind, person, target_key, category, last_at, due_at, created) VALUES ('RP1', 'site', '0000000000', 'person', 'CY', 'person:CY', 'spam', ?, ?, ?)`, []any{ago, ago, ago}},
				{`INSERT INTO report_copies(report_id, n, format, body, files, created) VALUES ('RP1', 1, 'markdown', 'as it was', '[{"name":"a.png","type":"image/png","bytes":3,"file":"` + image + `"}]', ?)`, []any{ago}},
				{`INSERT INTO announcements(id, state, kind, color, audience, conditions, mail, lang, publish_at, made_by, created, updated) VALUES ('AN1', 'scheduled', 'general', 'blue', 'all', '{}', 1, 'en', ?, ?, ?, ?)`, []any{ago, admin, ago, ago}},
				{`INSERT INTO announcement_texts(announcement_id, lang, title, body) VALUES ('AN1', 'en', 'Soon', 'text')`, nil},
				{`INSERT INTO mail_outbox(id, kind, route, owner, security, to_addr, subject, body_text, body_html, from_name, queued) VALUES ('M1', 'email_changed', '', '', 1, 'a@example.test', 's', 't', 'h', '', ?)`, []any{ago}},
				{`INSERT INTO todos(id, user_id, title, next_fire, remind_at, sort_key, tz, channels, created, updated) VALUES ('T1', ?, 'call', ?, ?, 1, 'UTC', 1, ?, ?)`, []any{admin, ago, ago, ago, ago}},
				{`INSERT INTO jobs(id, tenant_id, kind, state, params, created, updated) VALUES ('J1', '0000000000', 'storage.move', 'queued', '{}', ?, ?)`, []any{ago, ago}},
				{`INSERT INTO drafts(space_id, page_id, user_id, base_rev, version, created, updated, due, meta, body) VALUES (?, ?, ?, 'old', 'v1', ?, ?, ?, '{"title":"Kept"}', 'left alone')`, []any{s.sid, page, admin, ago, ago, ago}},
				{`INSERT INTO daily_cache(api_key, lang, period, skip, body, fetched) VALUES ('', 'en', '2026-12-01', 0, 'a sentence', ?)`, []any{ago}},
			} {
				if _, err := src.Q().Exec(ctx, q.sql, q.args...); err != nil {
					t.Fatalf("%s: %v", q.sql, err)
				}
			}
			for name, text := range map[string]string{"reports/" + image: "img", "ip-places/places.mmdb": "places", "device-blobs/x": "ahead"} {
				p := filepath.Join(s.data, filepath.FromSlash(name))
				os.MkdirAll(filepath.Dir(p), 0o755)
				if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			file := filepath.Join(tempDir(t), "site.zip")
			data2 := filepath.Join(tempDir(t), "restored")
			create := []string{"backup", "create", "--data", s.data, "-o", file, "--fast", "--offline", "--lock-wait", "10s"}
			restore := []string{"backup", "restore", file, "--data", data2}
			held := []string{"backup", "held", "--data", data2}
			release := []string{"backup", "release", "--data", data2}
			db2, target2 := "", filepath.Join(data2, "petalbook.db")
			if backend == "postgres" {
				db2 = storetest.PostgresDSN(t, false)
				target2 = db2
				create = append(create, "--database", s.db)
				restore, held, release = append(restore, "--database", db2), append(held, "--database", db2), append(release, "--database", db2)
			}
			for _, args := range [][]string{create, restore} {
				if out, err := run(t, args...); err != nil {
					t.Fatalf("%v: %v\n%s", args[:2], err, out)
				} else if args[1] == "restore" && !strings.Contains(out, "backup release") {
					t.Errorf("the restore does not say what is held:\n%s", out)
				}
			}
			dst, err := store.Open(ctx, target2)
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			tables, err := store.DumpTables()
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range tables {
				// Left out; the hold is a row of the other; a restore makes what was scheduled a draft.
				if n == "daily_cache" || n == "site_records" || n == "announcements" {
					continue
				}
				if a, b := tableText(t, src, n), tableText(t, dst, n); !slices.Equal(a, b) {
					t.Errorf("table %s: %v, restored %v", n, a, b)
				}
			}
			if b, err := os.ReadFile(filepath.Join(data2, "reports", image)); err != nil || string(b) != "img" {
				t.Errorf("the image of a report: %q %v", b, err)
			}
			for _, n := range []string{"ip-places", "device-blobs"} {
				if _, err := os.Stat(filepath.Join(data2, n)); err == nil {
					t.Errorf("%s is in the backup", n)
				}
			}

			count := func(query string) int {
				t.Helper()
				var n int
				if err := dst.Q().QueryRow(ctx, query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if count(`SELECT COUNT(*) FROM announcements WHERE id = 'AN1' AND state = 'draft' AND sent_by = ''`) != 1 {
				t.Error("what was scheduled is not a draft after the restore")
			}
			waits := func(when string) {
				t.Helper()
				for what, query := range map[string]string{
					"the mail":     `SELECT COUNT(*) FROM mail_outbox WHERE id = 'M1'`,
					"the reminder": `SELECT COUNT(*) FROM todos WHERE id = 'T1' AND next_fire IS NOT NULL`,
					"the job":      `SELECT COUNT(*) FROM jobs WHERE id = 'J1' AND state = 'queued'`,
					"the draft":    `SELECT COUNT(*) FROM drafts WHERE base_rev = 'old' AND held = 0`,
					"the deletion": `SELECT COUNT(*) FROM users WHERE id = 'BO' AND deleted_at IS NULL`,
				} {
					if count(query) != 1 {
						t.Errorf("%s of the backup did not wait (%s)", what, when)
					}
				}
			}
			var srv *running
			for _, when := range []string{"first start", "second start"} {
				srv = start(t, serveConfig{data: data2, database: db2, commitIdle: 30 * time.Millisecond, commitMax: 100 * time.Millisecond, draftIdle: time.Hour, draftMax: 2 * time.Hour, draftTick: 100 * time.Millisecond})
				b := &browser{t: t, base: srv.base}
				if code, r := b.do("POST", "/api/login", map[string]any{"identifier": s.name, "password": backupPassword}); code != 200 {
					t.Fatalf("sign in: %d %v", code, r)
				}
				if code, r := b.do("GET", "/api/spaces/"+s.sid+"/pages/"+page, nil); code != 200 || !strings.Contains(fmt.Sprint(r["body"]), "kept text") {
					t.Errorf("the page: %d %v", code, r)
				}
				if code, r := b.do("POST", "/api/spaces/"+s.sid+"/pages", map[string]any{"meta": map[string]any{"title": when}, "body": "x\n"}); code != 201 {
					t.Errorf("writing on a held server: %d %v", code, r)
				}
				if !strings.Contains(srv.log.String(), "this is a restored site") {
					t.Error("the log does not say that the site is held")
				}
				time.Sleep(700 * time.Millisecond)
				waits(when)
				if when == "first start" {
					if err := srv.stop(); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, err := run(t, held...)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"1  messages", "1  reminders", "1  drafts", "1  jobs", "1  accounts"} {
				if !strings.Contains(out, want) {
					t.Errorf("what is held lacks %q:\n%s", want, out)
				}
			}
			if out, err := run(t, release...); err != nil || !strings.HasPrefix(out, "released") {
				t.Fatalf("%v %s", err, out)
			}
			for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				left := count(`SELECT COUNT(*) FROM users WHERE id = 'BO' AND deleted_at IS NULL`) + count(`SELECT COUNT(*) FROM jobs WHERE id = 'J1' AND state = 'queued'`) +
					count(`SELECT COUNT(*) FROM drafts WHERE base_rev = 'old' AND held = 0`) + count(`SELECT COUNT(*) FROM todos WHERE id = 'T1' AND next_fire IS NOT NULL`) + count(`SELECT COUNT(*) FROM mail_outbox`)
				if left == 0 {
					break
				}
				if time.Now().After(end) {
					t.Fatalf("%d of what waited did not go on after the release\n%s", left, srv.log)
				}
			}
			checkDecided(t, data2)
			if out, err := run(t, held...); err != nil || !strings.Contains(out, "nothing is held") {
				t.Errorf("%v %s", err, out)
			}
		})
	}
}
