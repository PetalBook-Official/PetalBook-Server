package api_test

import (
	"os"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The limits of exports are site settings, read when an export is asked for: a change
// applies at once, with no restart (Core's docs/api.md, "Exports and downloads").

func TestTheLimitsOfExportsAreSiteSettingsReadWhenAnExportIsAskedFor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		// Two queued or running are the most by default; one is the most once the site says so.
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "running", 0)
		waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		a.deleteExports(t, f.userA)
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "running", 0)
		f.root.putSetting("exports.activePerPerson", 1).want(t, 200, "")
		f.start(t, f.memA, "", "md").want(t, 409, "export_pending")
		f.root.putSetting("exports.activePerPerson", 2).want(t, 200, "")
		waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		a.deleteExports(t, f.userA)

		// Kept: the default is five.
		f.root.putSetting("exports.keptPerPerson", 1).want(t, 200, "")
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 10)
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
		f.root.putSetting("exports.keptPerPerson", 2).want(t, 200, "")
		waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		a.deleteExports(t, f.userA)
		f.root.putSetting("exports.keptPerPerson", 5).want(t, 200, "")

		// Their size.
		f.root.putSetting("exports.bytesPerPerson", 1<<20).want(t, 200, "")
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 1<<20)
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
		a.deleteExports(t, f.userA)
		f.root.putSetting("exports.bytesPerPerson", 2<<30).want(t, 200, "")

		// The queue of the whole server.
		later := a.clock.Now().Add(time.Hour) // none starts while they are counted
		for i := 0; i < 3; i++ {
			a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "other" + string(rune('a'+i)), Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued, NotBefore: later})
		}
		f.root.putSetting("exports.queueMax", 2).want(t, 200, "")
		f.start(t, f.memA, "", "md").want(t, 429, "rate_limited")
		f.root.putSetting("exports.queueMax", 50).want(t, 200, "")
		f.start(t, f.memA, "", "md").want(t, 202, "")
	})
}

// A site administrator may set the per-person limits for one organisation, as exports.days:
// the organisation's people have them, the others have the site's.
func TestThePerPersonLimitsOfExportsMayBeSetForOneOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.keptPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 10)
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
		// The organisation's administrators may not set it themselves.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.keptPerPerson", map[string]any{"value": 9}).want(t, 409, "setting_locked")
		// The share of the disk and the queue are the server's: no rule for one organisation.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.queueMax", map[string]any{"value": 9}).want(t, 404, "not_found")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.diskShare", map[string]any{"value": 9}).want(t, 404, "not_found")
	})
}

func TestTheDiskShareOfExportsIsASiteSetting(t *testing.T) {
	t.Parallel()
	var free atomic.Uint64
	free.Store(1 << 40)
	eachAccounts(t, accOpts{api: nil}, func(t *testing.T, a *acc) {
		a.apiOpts.ExportCaps.Free = func() (uint64, bool) { return free.Load(), true }
		a.restart(t)
		f := newMyExFx(t, a)
		// What exports take is a tenth of the room by default and the free room twice what they take:
		// a tenth of the three is under what they take, so no new one.
		a.insertExport(t, f.tenA, f.userB, f.spaceB, "done", 1000)
		// The archives the fixture asked for have ended, so what exports take stays as it is read here.
		for until := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			var n int
			if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM jobs WHERE kind = 'export' AND state IN ('queued', 'running')`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the fixture's archives did not end")
			}
		}
		used, err := store.ExportBytes(t.Context(), a.st.Q())
		if err != nil {
			t.Fatal(err)
		}
		free.Store(uint64(2 * used))
		f.start(t, f.memA, "", "md").want(t, 507, "insufficient_storage")
		// Half of the three is over what they take: room again, with no restart.
		f.root.putSetting("exports.diskShare", 50).want(t, 200, "")
		f.start(t, f.memA, "", "md").want(t, 202, "")
		f.root.putSetting("exports.diskShare", 0).want(t, 400, "")
		f.root.putSetting("exports.diskShare", 51).want(t, 400, "")
	})
}

// disk is a disk of 100 GiB whose free room a test changes; the storage reserve is then 4 GiB.
type exportDisk struct{ free atomic.Int64 }

func (d *exportDisk) usage(string) (total, free uint64, ok bool) {
	return 100 << 30, uint64(d.free.Load()), true
}

func (d *exportDisk) set(t *testing.T, a *acc, gib int64) {
	t.Helper()
	d.free.Store(gib << 30)
	if err := a.mgr.MeasurePressure(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Below the emergency reserve of the storage, a new export is refused as when the disk has no
// room for it (507 insufficient_storage), for the administration's too, and is taken again when
// room is back.
func TestExportsArePausedWhenTheDisksFreeRoomIsBelowTheReserve(t *testing.T) {
	t.Parallel()
	d := &exportDisk{}
	d.free.Store(50 << 30)
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.DiskUsage = d.usage }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		d.set(t, a, 50)
		if a.mgr.ExportsPaused() {
			t.Fatal("paused with room")
		}
		waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		d.set(t, a, 3)
		if !a.mgr.ExportsPaused() {
			t.Fatal("not paused below the reserve")
		}
		f.start(t, f.memA, "", "md").want(t, 507, "insufficient_storage")
		f.admA.do("POST", "/api/session/reverify/password", map[string]any{"password": pw}).want(t, 200, "")
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 507, "insufficient_storage")
		d.set(t, a, 50)
		f.start(t, f.memA, "", "md").want(t, 202, "")
	})
}

// A job that is queued or running when the room falls below the reserve writes nothing until
// the room is back, and then goes on.
func TestAnExportWaitsWhileTheDiskIsBelowTheReserve(t *testing.T) {
	t.Parallel()
	d := &exportDisk{}
	d.free.Store(50 << 30)
	eachAccounts(t, accOpts{spaces: func(o *spaces.Options) { o.DiskUsage = d.usage }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		d.set(t, a, 3)
		id := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued})
		a.restart(t)
		time.Sleep(400 * time.Millisecond)
		if st := myExport(t, f.memA, id)["state"]; st != "queued" && st != "running" {
			t.Fatalf("the export went on while the room was short: %v", st)
		}
		if _, err := os.Stat(a.exportFileOf(id)); err == nil {
			t.Fatal("it wrote a file")
		}
		d.set(t, a, 50)
		if row := waitMine(t, f.memA, id); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}
	})
}

// A console archive is held by a cap of its own for each organisation: the organisation's
// values of exports.activePerPerson and exports.keptPerPerson, counting the archives of all
// its administrators together. Another organisation's administrators, and the organisation's
// members, are not held by it.
func TestAnOrganisationsConsoleArchivesHaveACapOfTheirOwn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		f.admB.reverify(t)
		f.root.putSetting("exports.keptPerPerson", 1).want(t, 200, "")
		f.root.putSetting("exports.activePerPerson", 1).want(t, 200, "")
		// B has its own values (and an archive of its own from the fixture).
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/exports.keptPerPerson", map[string]any{"value": 5}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/exports.activePerPerson", map[string]any{"value": 5}).want(t, 200, "")
		a.deleteExportsOfCapacity(t, f.tenA, "tenant_admin")
		// One archive that another administrator of A made is kept: A's cap of kept ones is reached.
		a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "another-admin", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobDone, BytesDone: 10, Expires: a.clock.Now().Add(time.Hour)})
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 409, "export_limit")
		f.admB.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceB}}).want(t, 202, "")
		// The members of A, and the administrator's own export of a space, are not held by it.
		waitMine(t, f.memA, jobIDOf(f.start(t, f.memA, "", "md").want(t, 202, "")))
		waitMine(t, f.admA, jobIDOf(f.start(t, f.admA, "", "md").want(t, 202, "")))
		// Queued or running ones count too, the cap of active ones.
		a.deleteExportsOfCapacity(t, f.tenA, "tenant_admin")
		a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "another-admin", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobRunning})
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 409, "export_pending")
		// The organisation's own values of the setting apply.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.activePerPerson", map[string]any{"value": 2}).want(t, 200, "")
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")
	})
}

// The site's administrator runs the server: their archives are held by the server-wide caps
// only. They neither fill an organisation's cap nor are held by it.
func TestTheSitesArchivesAreNotAnOrganisationsCap(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		f.root.putSetting("exports.keptPerPerson", 1).want(t, 200, "")
		f.root.putSetting("exports.activePerPerson", 1).want(t, 200, "")
		a.deleteExportsOfCapacity(t, f.tenA, "tenant_admin")
		// The site's archive of A is kept: A's administrators may still make theirs.
		a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: mustUserID(t, a, "root"), Capacity: "site_admin", Params: adminParams(f.spaceA), State: store.JobDone, BytesDone: 10, Expires: a.clock.Now().Add(time.Hour)})
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")
		// A's cap is now reached by its own administrator: the site's administrator is not held by it.
		a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: "another-admin", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobDone, BytesDone: 10, Expires: a.clock.Now().Add(time.Hour)})
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 409, "")
		f.root.reverify(t)
		f.root.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, "")
	})
}

func (a *acc) deleteExportsOfCapacity(t *testing.T, tenant, capacity string) {
	t.Helper()
	if _, err := a.st.Q().Exec(t.Context(), `DELETE FROM jobs WHERE kind = 'export' AND tenant_id = ? AND capacity = ?`, tenant, capacity); err != nil {
		t.Fatal(err)
	}
}

// The export of recycled spaces and of spaces that an administrator confirms in the console
// (POST /api/admin/bulk) is a console archive: it has the administrator's capacity and is
// counted by the organisation's cap, not by the person's.
func TestABulkExportIsAConsoleArchive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = spaces.ExportCaps{KeptPerPerson: 1} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		tok := f.admA.do("POST", "/api/admin/confirm", map[string]any{"action": "export", "spaces": []string{f.spaceA}}).want(t, 200, "").body["confirm"].(string)
		f.admA.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok}).want(t, 202, "")
		eventually(t, "the archive is ready", func() bool {
			var n int
			if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM jobs WHERE kind = 'export' AND tenant_id = ? AND capacity = 'tenant_admin' AND state = 'done'`, f.tenA).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1
		})
		f.admA.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 409, "export_limit")
		f.start(t, f.admA, "", "md").want(t, 202, "")
	})
}

// A person's data is theirs to have: exports.bytesPerPerson does not hold it back.
func TestAccountDataIsNotHeldByThePersonsBytes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = spaces.ExportCaps{BytesPerPerson: 1} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.admA.reverify(t)
		a.insertExport(t, f.tenA, f.userAdmA(t, a), f.spaceA, "done", 100)
		id := jobIDOf(f.admA.do("POST", "/api/account/export", nil).want(t, 202, ""))
		if row := waitMine(t, f.admA, id); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}
		// A space export is held by it, as before.
		f.start(t, f.admA, "", "md").want(t, 409, "export_limit")
	})
}

// The limits that GET /api/exports shows are the organisation's of the session, the ones the
// export of a space of that organisation is held by.
func TestTheLimitsOfTheExportListAreTheOnesEnforced(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.keptPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		f.root.do("PUT", "/api/admin/settings/exports.activePerPerson", map[string]any{"value": 3}).want(t, 200, "")
		lim := f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body["limits"].(map[string]any)
		if lim["kept"] != float64(1) || lim["active"] != float64(3) {
			t.Fatalf("%v", lim)
		}
		a.insertExport(t, f.tenA, f.userA, f.spaceA, "done", 10)
		f.start(t, f.memA, "", "md").want(t, 409, "export_limit")
	})
}
