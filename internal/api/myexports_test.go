package api_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// A person's exports of spaces made in the background (Core's docs/api.md, "Large
// exports as jobs").

type myExFx struct {
	*tenFx
	base string
	page string
}

// newMyExFx has a space of A with two pages (one in a folder), and memA, a reader of it.
func newMyExFx(t *testing.T, a *acc) *myExFx {
	t.Helper()
	f := &myExFx{tenFx: newTenFx(t, a)}
	f.base = "/api/spaces/" + f.spaceA
	f.page = f.admA.do("POST", f.base+"/pages", map[string]any{"meta": map[string]any{"title": "Plan"}, "body": "hello\n"}).want(t, 201, "").body["id"].(string)
	f.admA.do("POST", f.base+"/pages", map[string]any{"folder": "Docs", "meta": map[string]any{"title": "Inner"}, "body": "inner text\n"}).want(t, 201, "")
	f.admA.do("PATCH", f.base+"/members/"+f.userA, map[string]any{"role": "viewer"}).want(t, 200, "")
	return f
}

func (f *myExFx) start(t *testing.T, c *client, folder, format string) result {
	t.Helper()
	return c.do("POST", f.base+"/exports", map[string]any{"folder": folder, "format": format})
}

func jobIDOf(r result) string { return r.body["job"].(map[string]any)["id"].(string) }

// myExport is the person's export as GET /api/exports/{id} has it.
func myExport(t *testing.T, c *client, id string) map[string]any {
	t.Helper()
	return c.do("GET", "/api/exports/"+id, nil).want(t, 200, "").body
}

// waitMine waits for the person's export to end.
func waitMine(t *testing.T, c *client, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		row := myExport(t, c, id)
		switch row["state"] {
		case "ready", "failed", "expired":
			return row
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the export did not finish")
	return nil
}

func TestAnExportOfASpaceRunsAsAJobAndIsDownloadedByItsPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		r := f.start(t, f.memA, "", "md").want(t, 202, "")
		job := r.body["job"].(map[string]any)
		id := job["id"].(string)
		if job["state"] != "queued" || job["format"] != "md" || job["folder"] != "" || job["space"].(map[string]any)["id"] != f.spaceA || job["space"].(map[string]any)["open"] != true {
			t.Fatalf("%v", job)
		}
		done := waitMine(t, f.memA, id)
		if done["state"] != "ready" || done["bytes"].(float64) <= 0 || done["finished"] == nil || done["error"] != "" {
			t.Fatalf("%v", done)
		}
		list := f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body
		items := list["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != id {
			t.Fatalf("%v", list)
		}
		if lim := list["limits"].(map[string]any); lim["active"] != float64(2) || lim["kept"] != float64(5) || lim["bytes"] != float64(2<<30) || lim["usedBytes"] != done["bytes"] {
			t.Fatalf("%v", lim)
		}
		// The file: the pages of the space, as a download of the space has them.
		dl := f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
		if ct := dl.resp.Header.Get("Content-Type"); ct != "application/zip" {
			t.Fatalf("Content-Type %q", ct)
		}
		if cd := dl.resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "filename*=UTF-8''") {
			t.Fatalf("Content-Disposition %q", cd)
		}
		files := unzipped(t, []byte(dl.raw))
		var plan, inner bool
		for name, body := range files {
			plan = plan || strings.HasSuffix(name, "Plan.md") && strings.Contains(body, "hello")
			inner = inner || strings.Contains(name, "Docs/") && strings.Contains(body, "inner text")
		}
		if !plan || !inner {
			t.Fatalf("the zip: %v", files)
		}
		// Range is served.
		part := f.memA.do("GET", "/api/exports/"+id+"/download", nil, "Range", "bytes=0-9")
		if part.code != 206 || len(part.raw) != 10 || part.raw != dl.raw[:10] {
			t.Fatalf("range: %d %q", part.code, part.raw)
		}

		// A folder as a site.
		sid := jobIDOf(f.start(t, f.memA, "Docs", "site").want(t, 202, ""))
		if d := waitMine(t, f.memA, sid); d["state"] != "ready" || d["folder"] != "Docs" || d["format"] != "site" {
			t.Fatalf("%v", d)
		}
		site := unzipped(t, []byte(f.memA.do("GET", "/api/exports/"+sid+"/download", nil).want(t, 200, "").raw))
		hasIndex := false
		for name := range site {
			hasIndex = hasIndex || strings.HasSuffix(name, "index.html")
		}
		if !hasIndex {
			t.Fatalf("the site: %v", site)
		}

		// It is told, and audited.
		// (written just after the job's end: look for a moment)
		var notes []any
		eventually(t, "two export_ready notifications", func() bool {
			notes = f.memA.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any)
			return len(notes) == 2
		})
		var mine map[string]any
		for _, n := range notes {
			if n.(map[string]any)["ref"] == id {
				mine = n.(map[string]any)
			}
		}
		if mine == nil {
			t.Fatalf("no notification for %s: %v", id, notes)
		}
		if p := mine["payload"].(map[string]any); p["export"] != id || p["name"] != "Space A" && p["name"] == "" || p["format"] != "md" || p["bytes"] != done["bytes"] {
			t.Fatalf("payload %v", p)
		}
		a.auth.FlushAudit(context.Background())
		created := f.admA.audit(t, "export_created")
		var found bool
		for _, row := range created {
			d := row["detail"].(map[string]any)
			if d["export"] == id {
				found = true
				if row["category"] != "data" || row["actor"] != f.userA || d["scope"] != "space" || d["format"] != "md" || d["streamed"] != false || d["space"] != f.spaceA {
					t.Fatalf("export_created: %v", row)
				}
			}
		}
		if !found {
			t.Fatalf("no export_created row for the job: %v", created)
		}
		a.auth.FlushAudit(context.Background())
		if n := len(f.admA.audit(t, "export_ready")); n != 2 {
			t.Fatalf("export_ready rows: %d", n)
		}
		// One download row for the plain request and the first range; the second range adds none.
		if n := len(f.admA.audit(t, "export_downloaded")); n != 3 {
			t.Fatalf("export_downloaded rows: %d", n)
		}

		// Delete: the file and the row go, and it is audited.
		f.memA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		f.memA.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
		if _, err := os.Stat(a.exportFileOf(id)); err == nil {
			t.Fatal("the file is still there")
		}
		a.auth.FlushAudit(context.Background())
		if n := len(f.admA.audit(t, "export_deleted")); n != 1 {
			t.Fatalf("export_deleted rows: %d", n)
		}
		if n := len(f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)); n != 1 {
			t.Fatalf("one export left: %d", n)
		}
	})
}

func TestAnExportOfASpaceIsRefusedWhereTheDownloadIs(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// Not in the space: it is not there. Not a format; no such folder; nothing to export.
		f.start(t, f.memB, "", "md").want(t, 404, "")
		f.start(t, f.memA, "", "zip").want(t, 400, "invalid")
		f.start(t, f.memA, "", "").want(t, 400, "invalid")
		f.start(t, f.memA, "Nowhere", "md").want(t, 404, "not_found")
		// The policy: managers only, then nobody.
		set := "/api/admin/tenants/" + f.tenA + "/settings/exports.members"
		f.admA.do("PUT", set, map[string]any{"value": "managers"}).want(t, 200, "")
		f.start(t, f.memA, "", "md").want(t, 403, "export_forbidden")
		f.start(t, f.admA, "", "md").want(t, 202, "")
		f.admA.do("PUT", set, map[string]any{"value": "off"}).want(t, 200, "")
		f.start(t, f.admA, "", "md").want(t, 403, "export_forbidden")
		f.admA.do("PUT", set, map[string]any{"value": "readers"}).want(t, 200, "")
		// A view as a person never makes one; a token neither.
		f.admA.do("POST", f.base+"/exports", map[string]any{"format": "md"}, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA)
		a.bearer(secret, "").do("POST", f.base+"/exports", `{"format":"md"}`, "Content-Type", "application/json").want(t, 403, "token_scope")
		a.bearer(secret, "").do("GET", "/api/exports", nil).want(t, 403, "token_scope")
	})
}

func TestAPersonsExportsAreTheirsAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		waitMine(t, f.memA, id)
		// Another person, another organisation, a tenant administrator and a site administrator: 404 everywhere.
		for _, c := range []*client{f.memB, f.admB, f.admA, f.root} {
			c.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
			c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 404, "not_found")
			c.do("DELETE", "/api/exports/"+id, nil).want(t, 404, "not_found")
			if n := len(c.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)); n != 0 {
				t.Fatalf("another person lists %d", n)
			}
		}
		// The administration's own routes leave it out: not listed, not downloaded, not deleted.
		for _, c := range []*client{f.admA, f.root} {
			if exportRow(t, c, id) != nil {
				t.Fatal("the administration lists a person's export")
			}
			c.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 404, "not_found")
			c.do("DELETE", "/api/admin/exports/"+id, nil).want(t, 404, "not_found")
		}
		// A token cannot download, even the person's own.
		_, secret := mkToken(t, f.memA, "read", nil, f.spaceA)
		a.bearer(secret, "").do("GET", "/api/exports/"+id+"/download", nil).want(t, 403, "token_scope")
		// Still there for its person.
		f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
	})
}

func TestADownloadAsksAgainWhatThePersonMayRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		waitMine(t, f.memA, id)
		dl := "/api/exports/" + id + "/download"
		f.memA.do("GET", dl, nil).want(t, 200, "")
		// The organisation tightens the rule: the file already made is not handed out either.
		set := "/api/admin/tenants/" + f.tenA + "/settings/exports.members"
		f.admA.do("PUT", set, map[string]any{"value": "managers"}).want(t, 200, "")
		f.memA.do("GET", dl, nil).want(t, 403, "export_forbidden")
		f.admA.do("PUT", set, map[string]any{"value": "readers"}).want(t, 200, "")
		f.memA.do("GET", dl, nil).want(t, 200, "")
		// The person leaves the space: forbidden, and the list says it cannot be opened.
		f.admA.do("DELETE", f.base+"/members/"+f.userA, nil).want(t, 204, "")
		f.admA.do("DELETE", f.base+"/groups/"+f.groupA, nil).want(t, 204, "") // the fixture's group of theirs is a way in too
		f.memA.do("GET", dl, nil).want(t, 403, "forbidden")
		row := myExport(t, f.memA, id)
		if row["space"].(map[string]any)["open"] != false {
			t.Fatalf("%v", row)
		}
		// They can still delete it.
		f.memA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
	})
}

func TestExportsExpireAndAreSweptAndAnEndedOneIsNotDownloadable(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		done := waitMine(t, f.memA, id)
		// The expiry is 7 days after it was made.
		made, _ := time.Parse(time.RFC3339, done["created"].(string))
		exp, _ := time.Parse(time.RFC3339, done["expires"].(string))
		if d := exp.Sub(made); d < 7*24*time.Hour-time.Minute || d > 7*24*time.Hour+time.Minute {
			t.Fatalf("expires %v after it was made", d)
		}
		if _, err := os.Stat(a.exportFileOf(id)); err != nil {
			t.Fatalf("the file is not there: %v", err)
		}
		// It is ready before its end is told, and one whose days are over by then goes at once, as one that was
		// deleted while it ran does: the runner is waited for.
		if err := a.mgr.WaitPurges(t.Context()); err != nil {
			t.Fatal(err)
		}
		a.setExpires(t, id, a.clock.Now().Add(-time.Hour))
		if row := myExport(t, f.memA, id); row["state"] != "expired" {
			t.Fatalf("%v", row)
		}
		f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 404, "not_found")
		// The sweeper removes the file and the row.
		if err := a.mgr.ExpireExports(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.memA.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
		if _, err := os.Stat(a.exportFileOf(id)); err == nil {
			t.Fatal("the file is still there")
		}
	})
}

// exportFileOf is where the file of an export is on the disk.
func (a *acc) exportFileOf(id string) string {
	return filepath.Join(a.mgr.DataDir(), "exports", id+".zip")
}

// setExpires moves the end of an export's days.
func (a *acc) setExpires(t *testing.T, id string, at time.Time) {
	t.Helper()
	if _, err := a.st.Q().Exec(context.Background(), `UPDATE jobs SET expires = ? WHERE id = ?`, at.UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
}

// insertExport adds a job of a person's, in a state, as the server would have made it.
func (a *acc) insertExport(t *testing.T, tenant, user, space, state string, bytes int64) string {
	t.Helper()
	now := a.clock.Now()
	id := store.NewNotificationID(now) // any unique sortable id
	params := `{"spaces":[{"space":"` + space + `","spaceId":"` + space + `","name":"S"}],"format":"md"}`
	j := store.Job{ID: id, TenantID: tenant, Kind: store.JobExport, MadeBy: user, Capacity: store.MemberCapacity, Params: []byte(params), State: state,
		BytesDone: bytes, Created: now, Expires: now.Add(7 * 24 * time.Hour)}
	if err := store.InsertJob(context.Background(), a.st.Q(), j); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestTheLimitsOfAPersonsExports(t *testing.T) {
	t.Parallel()
	caps := spaces.ExportCaps{ActivePerPerson: 2, KeptPerPerson: 3, BytesPerPerson: 1000}
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = caps }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// Two queued or running are the most (rows the runner has no handle on, so they never end).
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "running", 0)
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "queued", 0)
		f.start(t, f.memA, "", "md").want(t, 409, "export_pending")
		// Another person is not held by it.
		waitMine(t, f.admA, jobIDOf(f.start(t, f.admA, "", "md").want(t, 202, "")))
		a.deleteExports(t, f.userA)
		// Kept: three ready ones are the most.
		for i := 0; i < 3; i++ {
			a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 10)
		}
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
		a.deleteExports(t, f.userA)
		// Their size: ready exports that take the room.
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 1000)
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
		// Deleting one gives room again.
		a.deleteExports(t, f.userA)
		f.start(t, f.memA, "", "md").want(t, 202, "")
	})
}

func TestTheServerRefusesAnExportWhenItsRoomForThemIsUsed(t *testing.T) {
	t.Parallel()
	free := uint64(1 << 40)
	caps := spaces.ExportCaps{ServerBytes: 5000, FreeShare: 0.5, Free: func() (uint64, bool) { return free, true }}
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = caps }}, func(t *testing.T, a *acc) {
		// The disk's free room is set again for each database: the run before shrank it.
		free = 1 << 40
		f := newMyExFx(t, a)
		// The fixture's archive of B ends in the background and its bytes would count:
		// it is waited for and removed, so the room is what this test makes.
		waitExport(t, f.admB, f.exportB)
		if _, err := a.st.Q().Exec(t.Context(), `DELETE FROM jobs WHERE id = ?`, f.exportB); err != nil {
			t.Fatal(err)
		}
		// Room: the first goes in.
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		waitMine(t, f.memA, id)
		// What exports take together reaches the server's cap: 507 insufficient_storage, for everybody.
		a.insertExport(t, f.tenA, f.userB, f.spaceB, "done", 6000)
		f.start(t, f.admA, "", "md").want(t, 507, "insufficient_storage")
		f.start(t, f.memA, "", "md").want(t, 507, "insufficient_storage")
		a.deleteExports(t, f.userB)
		f.start(t, f.admA, "", "md").want(t, 202, "")
		// A tenth of the disk's free room, counted with what exports take: with almost none free, no new one.
		waitNoneActive(t, f.admA)
		free = 100
		f.start(t, f.memA, "", "md").want(t, 507, "insufficient_storage")
	})
}

// waitNoneActive waits until the person has no export queued or running.
func waitNoneActive(t *testing.T, c *client) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		active := false
		for _, it := range c.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any) {
			if st := it.(map[string]any)["state"]; st == "queued" || st == "running" {
				active = true
			}
		}
		if !active {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("exports are still being made")
}

func (a *acc) deleteExports(t *testing.T, user string) {
	t.Helper()
	if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM jobs WHERE made_by = ?`, user); err != nil {
		t.Fatal(err)
	}
}

// A job that cannot finish within the room it was given ends failed, tells its person, and leaves no file.
func TestAnExportThatOutgrowsItsRoomFailsAndSaysSo(t *testing.T) {
	t.Parallel()
	caps := spaces.ExportCaps{BytesPerPerson: 40}
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = caps }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		row := waitMine(t, f.memA, id)
		if row["state"] != "failed" || row["error"] == "" || strings.Contains(row["error"].(string), "/") ||
			row["errorCode"] != "exports_full" || len(anyList(row["lacks"])) != 0 || row["lacks"] == nil {
			t.Fatalf("%v", row)
		}
		for _, it := range f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any) {
			if got := it.(map[string]any); got["id"] == id && (got["errorCode"] != "exports_full" || got["lacks"] == nil) {
				t.Fatalf("in the list: %v", got)
			}
		}
		f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 404, "not_found")
		for _, name := range []string{a.exportFileOf(id), a.exportFileOf(id) + ".tmp"} {
			if _, err := os.Stat(name); err == nil {
				t.Fatalf("%s is left", name)
			}
		}
		var notes []any
		eventually(t, "the export_failed notification", func() bool {
			notes = f.memA.do("GET", "/api/notifications?kind=export_failed", nil).want(t, 200, "").body["items"].([]any)
			return len(notes) == 1
		})
		if len(notes) != 1 || notes[0].(map[string]any)["ref"] != id || notes[0].(map[string]any)["payload"].(map[string]any)["error"] != row["error"] ||
			notes[0].(map[string]any)["payload"].(map[string]any)["errorCode"] != "exports_full" {
			t.Fatalf("%v", notes)
		}
		a.auth.FlushAudit(context.Background())
		eventually(t, "the export_failed row", func() bool {
			a.auth.FlushAudit(context.Background())
			return len(f.admA.audit(t, "export_failed")) == 1
		})
		if n := len(f.admA.audit(t, "export_failed")); n != 1 {
			t.Fatalf("export_failed rows: %d", n)
		}
		if n := len(f.admA.audit(t, "export_ready")); n != 0 {
			t.Fatalf("export_ready rows: %d", n)
		}
	})
}

// A job found running at the start goes back to the queue and its partial file is removed.
func TestARunningExportIsQueuedAgainAtTheNextStart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// It had written 777 MiB of a file that is removed: that is not counted again.
		id := a.insertExport(t, f.tenA, f.userA, f.spaceA, "running", 777<<20)
		if err := os.MkdirAll(filepath.Dir(a.exportFileOf(id)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.exportFileOf(id)+".tmp", []byte("half a zip"), 0o600); err != nil {
			t.Fatal(err)
		}
		a.restart(t)
		row := waitMine(t, f.memA, id)
		if row["state"] != "ready" {
			t.Fatalf("%v", row)
		}
		if _, err := os.Stat(a.exportFileOf(id) + ".tmp"); err == nil {
			t.Fatal("the partial file is left")
		}
		files := unzipped(t, []byte(f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw))
		if len(files) == 0 {
			t.Fatal("an empty zip")
		}
		if b, _ := row["bytes"].(float64); b <= 0 || b > 1<<20 {
			t.Fatalf("the size of the second run only: %v", row["bytes"])
		}
	})
}

// The administration exports several spaces in one job: a folder for each, audited by name, only
// from a fresh session, a tenant administrator only their own tenant's, and under the same limits.
func TestTheAdministrationExportsSeveralSpacesInOneJob(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = spaces.ExportCaps{ActivePerPerson: 2} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admB.do("POST", "/api/spaces/"+f.spaceB+"/pages", map[string]any{"meta": map[string]any{"title": "Beta"}, "body": "beta text\n"}).want(t, 201, "")
		both := map[string]any{"spaces": []string{f.spaceA, f.spaceB}}
		// A tenant administrator reaches their own tenant's spaces only: a list with another's is not found.
		f.admA.do("POST", "/api/admin/exports", both).want(t, 404, "not_found")
		// A member is no administrator.
		f.memA.do("POST", "/api/admin/exports", both).want(t, 403, "forbidden")
		// A session that is not fresh is asked to verify again, before anything is made.
		stale(a)
		f.root.do("POST", "/api/admin/exports", both).want(t, 403, "reverify_required")
		f.root.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		r := f.root.do("POST", "/api/admin/exports", both).want(t, 202, "")
		id := jobOfExport(r)
		if done := waitExport(t, f.root, id); done["state"] != "ready" {
			t.Fatalf("%v", done)
		}
		files := unzipped(t, []byte(f.root.do("GET", "/api/admin/exports/"+id+"/download", nil).want(t, 200, "").raw))
		var a1, b1 bool
		for name, body := range files {
			a1 = a1 || strings.HasPrefix(name, "Space A-") && strings.Contains(body, "inner text")
			b1 = b1 || strings.Contains(name, "-"+f.spaceB+"/") && strings.Contains(body, "beta text")
		}
		if !a1 || !b1 {
			t.Fatalf("a folder for each space: %v", files)
		}
		// The row names the spaces, in the data category.
		a.auth.FlushAudit(context.Background())
		var row map[string]any
		for _, rw := range f.root.audit(t, "export_created") {
			if rw["detail"].(map[string]any)["export"] == id {
				row = rw
			}
		}
		if row == nil || row["category"] != "data" {
			t.Fatalf("export_created: %v", row)
		}
		d := row["detail"].(map[string]any)
		if len(d["spaces"].([]any)) != 2 || len(d["names"].([]any)) != 2 || !strings.Contains(strings.Join(anyStrings(d["names"]), ","), "Space A") {
			t.Fatalf("detail: %v", d)
		}
		// It is the administration's: a person's own list does not hold it, and the tenant's administrator of A does not
		// see an export the site made of two tenants.
		if n := len(f.root.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)); n != 0 {
			t.Fatalf("the site administrator's own list holds %d", n)
		}
		if exportRow(t, f.admA, id) != nil {
			t.Fatal("a tenant administrator sees the site's export")
		}
		// A tenant administrator's own exports of spaces (two queued or running, the most) are no hold on the
		// administration's: the per-person caps are not the console's.
		a.insertExport(t, f.tenA, f.userAdmA(t, a), f.spaceA, "running", 0)
		a.insertExport(t, f.tenA, f.userAdmA(t, a), f.spaceA, "running", 0)
		f.admA.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")
	})
}

// userAdmA is the id of adm-a.
func (f *myExFx) userAdmA(t *testing.T, a *acc) string {
	t.Helper()
	var id string
	if err := a.st.Q().QueryRow(context.Background(), `SELECT id FROM users WHERE username = 'adm-a'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The plan of an export that must be made in the background says how many days
// the file is kept: exports.days of the organization the space is in, which is
// what the job made of it is kept for.
func TestThePlanOfABackgroundExportSaysHowLongTheFileIsKept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportLimits = api.ExportLimits{Files: 2} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		plan := f.base + "/export/plan?folder=&format=md"
		days := func(c *client, path string) any {
			t.Helper()
			r := c.do("GET", path, nil).want(t, 200, "")
			return r.body["days"]
		}
		// The space has two pages: it is sent now, and says nothing of keeping.
		if d := days(f.memA, plan); d != nil {
			t.Fatalf("a download sent now says days %v", d)
		}
		for _, c := range []struct {
			client *client
			space  string
		}{{f.admA, f.spaceA}, {f.admB, f.spaceB}} {
			for _, n := range []string{"one", "two", "three"} {
				c.client.do("POST", "/api/spaces/"+c.space+"/pages", map[string]any{"meta": map[string]any{"title": n}, "body": n + "\n"}).want(t, 201, "")
			}
		}
		r := f.memA.do("GET", plan, nil).want(t, 200, "")
		if r.body["mode"] != "job" || r.body["days"] != float64(spaces.DefaultExportDays) {
			t.Fatal(r.raw)
		}
		// The site sets them for one organisation: its spaces' plans say so, the other's do not.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.days", map[string]any{"value": 3}).want(t, 200, "")
		if d := days(f.memA, plan); d != float64(3) {
			t.Fatalf("days in the organisation: %v", d)
		}
		if d := days(f.admB, "/api/spaces/"+f.spaceB+"/export/plan?folder=&format=md"); d != float64(spaces.DefaultExportDays) {
			t.Fatalf("days in the other organisation: %v", d)
		}
		// And the job made of it is kept as long as was said.
		row := waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		expires, err := time.Parse(time.RFC3339, row["expires"].(string))
		if err != nil || expires.Sub(a.clock.Now()).Round(time.Hour) != 3*24*time.Hour {
			t.Fatalf("expires %v (now %v): %v", row["expires"], a.clock.Now(), err)
		}
	})
}
