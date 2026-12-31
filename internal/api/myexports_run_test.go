package api_test

import (
	"context"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What an export asks again when it runs, how its days are counted, how it is deleted, and how often a
// restart tries it (Core's docs/api.md, "Large exports as jobs").

// insertJob adds an export job as the server would have made it.
func (a *acc) insertJob(t *testing.T, j store.Job) string {
	t.Helper()
	now := a.clock.Now()
	if j.ID == "" {
		j.ID = store.NewNotificationID(now)
	}
	j.Kind, j.Created = store.JobExport, now
	if err := store.InsertJob(context.Background(), a.st.Q(), j); err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func memberParams(space string) []byte {
	return []byte(`{"spaces":[{"space":"` + space + `","spaceId":"` + space + `","name":"Space A"}],"format":"md"}`)
}

func adminParams(space string) []byte {
	return []byte(`{"spaces":[{"space":"` + space + `","spaceId":"` + space + `","name":"Space A"}]}`)
}

// A person who lost the space while their export waited gets it failed, with a plain
// sentence, and no file: the rights are asked again as the job starts.
func TestAPersonsExportAsksAgainWhatTheyMayExportWhenItRuns(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// The rights go first and the job that was asked for before is queued after:
		// the runner cannot take it while the person still has them.
		f.admA.do("DELETE", f.base+"/members/"+f.userA, nil).want(t, 204, "")
		f.admA.do("DELETE", f.base+"/groups/"+f.groupA, nil).want(t, 204, "")
		lost := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		a.restart(t)
		row := waitMine(t, f.memA, lost)
		if row["state"] != "failed" || !strings.Contains(row["error"].(string), "no longer") || row["errorCode"] != "export_forbidden" || row["lacks"] == nil {
			t.Fatalf("%v", row)
		}
		if _, err := os.Stat(a.exportFileOf(lost)); err == nil {
			t.Fatal("a file was made for a person who may not export")
		}
		eventually(t, "the failed notice", func() bool {
			return len(f.memA.do("GET", "/api/notifications?kind=export_failed", nil).want(t, 200, "").body["items"].([]any)) == 1
		})
	})
}

// The policy of the organisation is asked again too: exports.members off, and a queued one fails.
func TestAnExportAsksAgainTheOrganisationsPolicyWhenItRuns(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// The policy changes first and the job is queued after (as above).
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.members", map[string]any{"value": "off"}).want(t, 200, "")
		id := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		a.restart(t)
		if row := waitMine(t, f.memA, id); row["state"] != "failed" {
			t.Fatalf("%v", row)
		}
	})
}

// A tenant administrator's export of a space that was moved to another organisation while it
// waited fails: the administrator reaches their own organisation's spaces only. The site's
// administrator's does not.
func TestAnAdministratorsExportAsksAgainWhereTheSpaceIsWhenItRuns(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// The space moves first and the jobs are queued after (as above).
		admA := f.userAdmA(t, a)
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET tenant_id = ? WHERE id = ?`, f.tenB, f.spaceA); err != nil {
			t.Fatal(err)
		}
		// One the site's administrator made looking at the organisation alone is seen by its administrators.
		narrowed := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: mustUserID(t, a, "root"), MadeByName: "root", Capacity: "site_admin", Params: adminParams(f.spaceA), State: store.JobQueued})
		tenantAdmin := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobQueued})
		siteAdmin := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: mustUserID(t, a, "root"), MadeByName: "root", Capacity: "site_admin", SiteOnly: true, Params: adminParams(f.spaceA), State: store.JobQueued})
		a.restart(t)
		got := waitExport(t, f.root, siteAdmin)
		if got["state"] != "ready" {
			t.Fatalf("the site's administrator reaches every space: %v", got)
		}
		eventually(t, "the export_failed notification with its code", func() bool {
			for _, it := range f.root.do("GET", "/api/notifications?kind=export_failed", nil).want(t, 200, "").body["items"].([]any) {
				if n := it.(map[string]any); n["ref"] == narrowed {
					return n["payload"].(map[string]any)["errorCode"] == "export_forbidden"
				}
			}
			return false
		})
		for _, id := range []string{tenantAdmin, narrowed} {
			row := waitExport(t, f.root, id)
			if row["state"] != "failed" || !strings.Contains(row["error"].(string), "no longer") || row["errorCode"] != "export_forbidden" || row["lacks"] == nil {
				t.Fatalf("%v", row)
			}
			if _, err := os.Stat(a.exportFileOf(id)); err == nil {
				t.Fatal("a file for a space that is not the organisation's")
			}
		}
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE spaces SET tenant_id = ? WHERE id = ?`, f.tenA, f.spaceA); err != nil {
			t.Fatal(err)
		}
	})
}

// A restart takes up an administrator's export that ran, three times at most, as it does a
// person's. It is the same export: the audit has it asked for once.
func TestARestartTakesUpAnAdministratorsExport(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.root.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, ""))
		waitExport(t, f.root, id)
		// As a server that stopped in the middle of it leaves it.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE jobs SET state = 'running', attempt = 1, result = '{}' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(a.exportFileOf(id)); err != nil {
			t.Fatal(err)
		}
		admA := f.userAdmA(t, a)
		tenants := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobRunning, Attempt: 2})
		enough := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobRunning, Attempt: 3})
		a.restart(t)
		for _, again := range []string{id, tenants} {
			if row := waitExport(t, f.root, again); row["state"] != "ready" {
				t.Fatalf("%v", row)
			}
			if _, err := os.Stat(a.exportFileOf(again)); err != nil {
				t.Fatal(err)
			}
		}
		if row := waitExport(t, f.root, enough); row["state"] != "failed" || row["errorCode"] != "interrupted" {
			t.Fatalf("the fourth try is not made: %v", row)
		}
		n := 0
		for _, row := range f.root.audit(t, "export_created") {
			if row["detail"].(map[string]any)["export"] == id {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("asked for %d times in the audit", n)
		}
	})
}

// Whoever asked for an administration's export must still be allowed to when it runs, also when
// a restart runs it again: one who is switched off or no longer an administrator gets no file.
func TestAnAdministratorsExportAsksAgainWhoAskedWhenItRuns(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		admA := f.userAdmA(t, a)
		mk := func(by, name, capacity string, site bool) string {
			return a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: by, MadeByName: name, Capacity: capacity, SiteOnly: site, Params: adminParams(f.spaceA), State: store.JobRunning, Attempt: 1})
		}
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := a.st.Q().Exec(context.Background(), q, args...); err != nil {
				t.Fatal(err)
			}
		}
		refused := func(what, id string) {
			t.Helper()
			row := waitExport(t, f.root, id)
			if row["state"] != "failed" || !strings.Contains(row["error"].(string), "no longer") || row["errorCode"] != "export_forbidden" || row["lacks"] == nil {
				t.Fatalf("%s: %v", what, row)
			}
			if _, err := os.Stat(a.exportFileOf(id)); err == nil {
				t.Fatalf("%s: a file was made", what)
			}
		}
		// An administrator of the organisation asked for the site's: they were the site's then.
		demoted, member, own := mk(admA, "adm-a", "site_admin", true), mk(f.userA, "mem-a", "tenant_admin", false), mk(admA, "adm-a", "tenant_admin", false)
		a.restart(t)
		refused("no longer the site's administrator", demoted)
		refused("no longer an administrator", member)
		if row := waitExport(t, f.root, own); row["state"] != "ready" {
			t.Fatalf("still an administrator: %v", row)
		}
		exec(`UPDATE users SET disabled = 1 WHERE id = ?`, admA)
		off := mk(admA, "adm-a", "tenant_admin", false)
		a.restart(t)
		refused("switched off", off)

		// Somebody who exports across the site with a role of their own, and was the built-in
		// administrator before: other people's personal spaces are not theirs any more.
		grantRole(t, a, "RX", store.RoleScopeSite, "", store.GrantToUser, f.userA, "tenant.data.export")
		personal := f.memB.personalSpace()
		theirs := a.insertJob(t, store.Job{TenantID: store.DefaultTenantID, MadeBy: f.userA, MadeByName: "mem-a", Capacity: "site_admin", SiteOnly: true, Params: adminParams(personal), State: store.JobRunning, Attempt: 1})
		shared := mk(f.userA, "mem-a", "site_admin", true)
		a.restart(t)
		refused("a personal space", theirs)
		if row := waitExport(t, f.root, shared); row["state"] != "ready" {
			t.Fatalf("a role that exports across the site: %v", row)
		}
	})
}

// The days of an export count from its end, not from when it was asked for: one that waited
// longer than its days is not swept, and runs.
func TestAnExportsDaysStartWhenItEnds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		a.clock.Advance(30 * 24 * time.Hour)
		if err := a.mgr.ExpireExports(context.Background()); err != nil {
			t.Fatal(err)
		}
		a.restart(t)
		row := waitMine(t, f.memA, id)
		if row["state"] != "ready" {
			t.Fatalf("a queued export is not swept before it runs: %v", row)
		}
		exp, err := time.Parse(time.RFC3339, row["expires"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if d := exp.Sub(a.clock.Now()); d < 6*24*time.Hour+23*time.Hour || d > 7*24*time.Hour+time.Minute {
			t.Fatalf("its days run from the end: %v left", d)
		}
		f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
	})
}

// As many exports wait on the server as it may hold: the next is refused with 429.
func TestTheServerRefusesAnExportWhenManyWait(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps.QueuedOnServer = 2 }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// Many wait: the member lane takes one at a time and rests between them,
		// so more than two still wait when the person asks, also on a slow machine.
		for i := range 40 {
			a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "other" + strconv.Itoa(i), Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		}
		r := f.start(t, f.memA, "", "md").want(t, 429, "rate_limited")
		if !strings.Contains(r.body["message"].(string), "waiting") {
			t.Fatalf("%s", r.raw)
		}
	})
}

// An administrator's console archive is not counted against the per-person caps, neither their own
// exports in the way of it nor it in the way of theirs: it has the organisation's cap (see exportcaps_settings_test.go).
func TestAnAdministratorsExportsDoNotCountAgainstThePerPersonCaps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = spaces.ExportCaps{KeptPerPerson: 1} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userAdmA(t, a), MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobDone, BytesDone: 10, Expires: a.clock.Now().Add(time.Hour)})
		f.admA.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		// The console's archive is held by its organisation's cap, not by the person's.
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 409, "export_limit")
		// Their own export is not held by the administration's.
		f.start(t, f.admA, "", "md").want(t, 202, "")
	})
}

// An administration's export still counts against the server's queue.
func TestAnAdministratorsExportCountsAgainstTheServersQueue(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps.QueuedOnServer = 2 }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		for i := range 40 { // as above
			a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "other" + strconv.Itoa(i), Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		}
		f.admA.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 429, "rate_limited")
	})
}

// The administration's export ends quietly when it is ready (the owner, 12-18):
// the audit row is written, no notice is sent; the console shows it.
func TestTheAdministratorIsNotToldWhenTheirExportIsReady(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		r := f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")
		waitExport(t, f.admA, exportJob(r))
		eventually(t, "the export_ready row", func() bool { return len(f.admA.audit(t, "export_ready")) == 1 })
		if items := f.admA.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any); len(items) != 0 {
			t.Fatalf("notices: %v", items)
		}
	})
}

// DELETE of a queued export cancels it, and the file and row are gone.
func TestDeletingAQueuedExportCancelsIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		f.memA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		f.memA.do("GET", "/api/exports/"+id, nil).want(t, 404, "not_found")
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM jobs WHERE id = ?`, id).Scan(&n); err != nil || n != 0 {
			t.Fatalf("the row is left: %d %v", n, err)
		}
		if rows := f.admA.audit(t, "export_deleted"); len(rows) != 1 {
			t.Fatalf("export_deleted rows: %d", len(rows))
		}
	})
}

// eachAccountsOnce is eachAccounts on SQLite alone, for a test that holds a job with channels it makes once.
func eachAccountsOnce(t *testing.T, o accOpts, fn func(t *testing.T, a *acc)) {
	t.Helper()
	needGit(t)
	fn(t, newAcc(t, storetest.Open(t, "sqlite"), o))
}

// blockedFree is an ExportCaps.Free that holds the call of a running job (not the one that checks a
// request) until release is closed, to keep a job running.
func blockedFree() (free func() (uint64, bool), started, release chan struct{}) {
	var once sync.Once
	started, release = make(chan struct{}), make(chan struct{})
	return func() (uint64, bool) {
		if strings.Contains(string(debug.Stack()), "spaceExport") {
			once.Do(func() { close(started) })
			<-release
		}
		return 0, false
	}, started, release
}

// DELETE of a running export cancels it; the job ends cancelled and leaves no file, row or notice.
func TestDeletingARunningExportCancelsIt(t *testing.T) {
	t.Parallel()
	free, started, release := blockedFree()
	eachAccountsOnce(t, accOpts{api: func(o *api.Options) { o.ExportCaps.Free = free }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		<-started
		if st := myExport(t, f.memA, id)["state"]; st != "running" {
			t.Fatalf("state %v", st)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.memA.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")
		}()
		time.Sleep(100 * time.Millisecond)
		close(release)
		<-done
		eventually(t, "the job to be gone", func() bool {
			a.mgr.ExpireExports(context.Background())
			return f.memA.do("GET", "/api/exports/"+id, nil).code == 404
		})
		if _, err := os.Stat(a.exportFileOf(id)); err == nil {
			t.Fatal("a file is left")
		}
		if n := len(f.memA.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any)); n != 0 {
			t.Fatalf("%d notices for a deleted export", n)
		}
	})
}

// A job that was deleted and finished all the same (it was past the point of stopping) leaves no file or
// row, and sends no notice.
func TestAnExportDeletedWhileItFinishesIsRemovedAndNotAnnounced(t *testing.T) {
	t.Parallel()
	free, started, release := blockedFree()
	eachAccountsOnce(t, accOpts{api: func(o *api.Options) { o.ExportCaps.Free = free }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		<-started
		a.setExpires(t, id, a.clock.Now()) // what a DELETE that could not stop it leaves
		close(release)
		eventually(t, "the row to be gone", func() bool {
			var n int
			_ = a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM jobs WHERE id = ?`, id).Scan(&n)
			return n == 0
		})
		if _, err := os.Stat(a.exportFileOf(id)); err == nil {
			t.Fatal("a file is left")
		}
		if n := len(f.memA.do("GET", "/api/notifications?kind=export_ready", nil).want(t, 200, "").body["items"].([]any)); n != 0 {
			t.Fatalf("%d notices for a deleted export", n)
		}
	})
}

// A restart tries an export three times: one that has been started that often (and so took the
// process down, or was killed) is failed, with no file.
func TestARestartTriesAnExportThreeTimesAtMost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		again := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobRunning, Attempt: 2})
		enough := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobRunning, Attempt: 3})
		a.restart(t)
		if row := waitMine(t, f.memA, again); row["state"] != "ready" {
			t.Fatalf("the second try: %v", row)
		}
		row := waitMine(t, f.memA, enough)
		if row["state"] != "failed" {
			t.Fatalf("the fourth try is not made: %v", row)
		}
		if _, err := os.Stat(a.exportFileOf(enough)); err == nil {
			t.Fatal("a file for a failed export")
		}
	})
}

// The download enters the organisation of the space as its own routes do: terms it changed since
// the export was asked for are asked first (and the sign-in rules with them).
func TestADownloadEntersTheOrganisationOfTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, ""))
		waitMine(t, f.memA, id)
		f.root.putSetting("legal.termsUrl", "https://example.test/terms").want(t, 200, "")
		f.root.putSetting("legal.privacyUrl", "https://example.test/privacy").want(t, 200, "")
		f.setTenantVersion(t, f.admA, f.tenA, "a1").want(t, 200, "")
		mustTerms(t, f.memA.do("GET", "/api/exports/"+id+"/download", nil), f.tenA, "a1")
		agree(f.memA, f.tenA, "a1").want(t, 200, "")
		f.memA.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
	})
}

// manyExports lets a test make several of the administration's exports one after another without
// waiting for each: it is about what they hold, not about the person's limit of exports at a time.
var manyExports = accOpts{api: func(o *api.Options) { o.ExportCaps.ActivePerPerson = 50 }}
