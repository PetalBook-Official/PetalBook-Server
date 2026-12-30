package api_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

const attachmentsAdminPath = "/api/admin/storage/attachments"

// The administration's view of the attachments on the server's disk, from the rows.
func TestAdminAttachmentsOnTheDisk(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.NewSpacesOnDisk = true }}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		root := a.setup("kazuha", pw)
		want := func(expect string) {
			t.Helper()
			r := root.do("GET", attachmentsAdminPath, nil).want(t, 200, "")
			var got, exp map[string]any
			if err := json.Unmarshal([]byte(r.raw), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(expect), &exp); err != nil {
				t.Fatal(err)
			}
			g, _ := json.Marshal(got)
			e, _ := json.Marshal(exp)
			if string(g) != string(e) {
				t.Errorf("got  %s\nwant %s", g, e)
			}
		}
		// Before the first attachment there is no folder, and that is no fault.
		want(`{"state":"ok","files":0,"bytes":0,"removedFiles":0,"removedBytes":0,"owed":0,"owedError":"","holdUntil":null,"missing":0,"missingFiles":[]}`)

		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Films"}).want(t, 201, "").body["id"].(string)
		base := spacePath(sid)
		pid := newPage(t, root, sid, "Watch")["id"].(string)
		var paths []string
		for name, content := range map[string]string{"a.png": "aaaaa", "b.png": "bbbbbbb", "c.png": "ccc", "d.png": "d"} {
			up := root.upload(base, pid, name, []byte(content)).want(t, 201, "").body["path"].(string)
			paths = append(paths, strings.TrimPrefix(strings.TrimPrefix(up, "/"), "assets/"))
		}
		at := func(name string) store.Attachment {
			t.Helper()
			for _, p := range paths {
				// The server names a file after its own name and contents: "b.png" is "b-….png".
				if strings.Contains(p, "/"+strings.TrimSuffix(name, ".png")+"-") {
					r, err := store.AttachmentAt(ctx, a.st.Q(), sid, p)
					if err != nil {
						t.Fatal(err)
					}
					return *r
				}
			}
			t.Fatalf("no %s in %v", name, paths)
			return store.Attachment{}
		}
		file := func(r store.Attachment) string { return filepath.Join(a.mgr.DataDir(), "attachments", sid, r.Object) }
		want(`{"state":"ok","files":4,"bytes":16,"removedFiles":0,"removedBytes":0,"owed":0,"owedError":"","holdUntil":null,"missing":0,"missingFiles":[]}`)

		// One is removed, and two wait to be deleted; a delete of one failed.
		b, c, d := at("b.png"), at("c.png"), at("d.png")
		if err := store.RemoveAttachments(ctx, a.st.Q(), sid, []string{b.Object}, "u", "r", a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		far := a.clock.Now().Add(1000 * time.Hour).UnixMilli()
		for i, r := range []store.Attachment{c, d} {
			why := []string{"", "The server's disk did not answer."}[i]
			if _, err := a.st.Q().Exec(ctx, `UPDATE attachments SET state = 'deleting', due = ?, last_error = ? WHERE object_id = ?`, far, why, r.Object); err != nil {
				t.Fatal(err)
			}
		}
		// A row being written is in none of the numbers.
		if _, err := a.st.Q().Exec(ctx, `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES ('00112233445566778899aabbccddeeff', ?, 'w', 'disk', 'writing', 100, 'b', '', 1, ?)`, sid, far); err != nil {
			t.Fatal(err)
		}
		hold := a.clock.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
		if _, err := a.st.Q().Exec(ctx, `INSERT INTO attachment_sweep(id, seen_at, hold_until) VALUES (1, ?, ?) ON CONFLICT (id) DO UPDATE SET seen_at = excluded.seen_at, hold_until = excluded.hold_until`,
			a.clock.Now().UnixMilli(), hold.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		held := `"holdUntil":"` + hold.Format(time.RFC3339) + `"`
		rest := `"removedFiles":1,"removedBytes":7,"owed":2,"owedError":"The server's disk did not answer.",` + held
		want(`{"state":"ok","files":1,"bytes":5,` + rest + `,"missing":0,"missingFiles":[]}`)

		// A hold that is over is none.
		a.clock.Advance(6 * time.Hour)
		rest = `"removedFiles":1,"removedBytes":7,"owed":2,"owedError":"The server's disk did not answer.","holdUntil":null`
		want(`{"state":"ok","files":1,"bytes":5,` + rest + `,"missing":0,"missingFiles":[]}`)

		// A file that was asked for and not found.
		kept := at("a.png")
		if err := os.Remove(file(kept)); err != nil {
			t.Fatal(err)
		}
		// The numbers are the rows': the disk is not walked.
		want(`{"state":"ok","files":1,"bytes":5,` + rest + `,"missing":0,"missingFiles":[]}`)
		if code, _, _ := fileGet(root, base+"/files/assets/"+kept.Path); code != 503 {
			t.Fatalf("%d", code)
		}
		missing := `,"missing":1,"missingFiles":[{"space":"` + sid + `","path":"` + kept.Path + `"}]}`
		want(`{"state":"ok","files":1,"bytes":5,` + rest + missing)

		// The folder is not there.
		dir := filepath.Join(a.mgr.DataDir(), "attachments")
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		want(`{"state":"unavailable","files":1,"bytes":5,` + rest + missing)
		if _, err := os.Lstat(dir); err == nil {
			t.Error("the folder was made")
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
		if _, err := a.st.Q().Exec(ctx, `UPDATE attachment_store SET store_id = 'ffffffffffffffffffffffffffffffff'`); err != nil {
			t.Fatal(err)
		}
		want(`{"state":"unavailable","files":1,"bytes":5,` + rest + missing)

		// Site administrators only.
		a.newClient("").do("GET", attachmentsAdminPath, nil).want(t, 401, "unauthenticated")
		member := a.addUser("mio", pw, "member")
		member.do("GET", attachmentsAdminPath, nil).want(t, 403, "forbidden")
		if r := root.do("GET", attachmentsAdminPath, nil); r.resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control %q", r.resp.Header.Get("Cache-Control"))
		}
	})
}
