package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
)

// Milestone 3.5, the archive, through the API: archiving and restoring a space,
// what an archived space answers, who may keep one, and the days a tenant may
// tighten.

func TestArchiveAndRestoreThroughTheAPI(t *testing.T) {
	t.Parallel()
	n := &fetchHold{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.RestoreWait = 100 * time.Millisecond
		o.EvictEvery = -1
	}), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 3)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		pid := admin.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		// A local space has no remote: it is the only copy of its pages.
		local := admin.personalSpace()
		admin.do("POST", "/api/admin/spaces/"+local+"/archive", nil).want(t, 409, "archive_needs_remote")
		admin.do("POST", "/api/admin/spaces/NOSUCHSPACE/archive", nil).want(t, 404, "not_found")
		admin.do("POST", "/api/admin/spaces/NOSUCHSPACE/restore", nil).want(t, 404, "not_found")
		// A space that has its files has nothing to restore.
		admin.do("POST", "/api/admin/spaces/"+sid+"/restore", nil).want(t, 409, "conflict")
		// A draft keeps it: busy, and the reason is in the answer.
		pg := admin.do("GET", base+"/pages/"+pid, nil).want(t, 200, "")
		admin.draft(base+"/pages/"+pid, pg.body["rev"], "Snow", "typing\n").want(t, 200, "")
		r := admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 409, "busy")
		if why, _ := r.body["reason"].(string); !strings.Contains(why, "draft") {
			t.Fatalf("a refused archive says why: %s", r.raw)
		}
		admin.do("DELETE", base+"/pages/"+pid+"/draft", nil).want(t, 204, "")
		otto := a.addUser("otto", pw, "member")
		link, key := linkOf(t, admin.do("PUT", base+"/sharing", byLinkPair("read")).want(t, 200, ""))
		otto.openLink(link, key).want(t, 200, "")
		// Archived: 202, and the space says so.
		a.clock.Advance(48 * time.Hour)
		ans := admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		if ans.body["space"] != sid || ans.body["cache"] != "archived" {
			t.Fatal(ans.raw)
		}
		st := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)
		if st["cache"] != "archived" || st["archivedAt"] == nil || st["kept"] != false || st["indexBytes"] != float64(0) || st["cloneBytes"] != float64(0) {
			t.Fatalf("%v", st)
		}
		mine := spaceOf(t, admin, sid)
		if ms := mine["storage"].(map[string]any); ms["cache"] != "archived" || ms["archivedAt"] == nil {
			t.Fatalf("the member's list says when it was archived: %v", mine)
		}
		stat := admin.do("GET", "/api/admin/status", nil).want(t, 200, "")
		if sp := stat.body["storage"].(map[string]any)["spaces"].(map[string]any); sp["archived"] != float64(1) {
			t.Fatal(stat.raw)
		}
		a.auth.FlushAudit(ctxBG)
		if rows := admin.do("GET", "/api/admin/audit?kind=space_archived", nil).want(t, 200, ""); !strings.Contains(rows.raw, sid) || !strings.Contains(rows.raw, `"by"`) {
			t.Fatal(rows.raw)
		}
		// Who has it by its link is told that it is away, and not where it is kept.
		theirs := theSpace(t, otto.do("GET", base, nil))
		if got := fmt.Sprint(theirs["storage"]); theirs["sync"] != "local" || got != "map[assets:space assetsRemote:<nil> cache:archived remote:<nil>]" {
			t.Fatalf("by the link: %v %v", theirs["sync"], got)
		}
		// It cannot be archived twice.
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 409, "conflict")
		// Opening it, or asking the index of it, starts the restore: 503 restoring with the phase, the estimate and Retry-After.
		n.mu2.Lock()
		n.hold = make(chan struct{})
		hold := n.hold
		n.mu2.Unlock()
		for _, path := range []string{base + "/pages/" + pid, base + "/tree", base + "/pages"} {
			r := admin.do("GET", path, nil).want(t, 503, "restoring")
			if eta, _ := r.body["eta"].(float64); eta < 1 || r.body["phase"] == nil || r.resp.Header.Get("Retry-After") == "" {
				t.Fatalf("%s: %s %v", path, r.raw, r.resp.Header)
			}
		}
		item := admin.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)
		if rs, _ := item["restore"].(map[string]any); item["cache"] != "restoring" || rs == nil || rs["phase"] == nil || rs["eta"] == nil {
			t.Fatalf("an item of the list while it restores: %v", item)
		}
		if ms := spaceOf(t, admin, sid)["storage"].(map[string]any); ms["cache"] != "restoring" || ms["restore"] == nil {
			t.Fatalf("the member's list while it restores: %v", ms)
		}
		close(hold)
		n.mu2.Lock()
		n.hold = nil
		n.mu2.Unlock()
		deadline := time.Now().Add(10 * time.Second)
		for {
			if got := admin.do("GET", base+"/pages/"+pid, nil); got.code == 200 {
				if !strings.Contains(got.body["body"].(string), "version 3") {
					t.Fatal(got.raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the restore did not finish")
			}
			time.Sleep(50 * time.Millisecond)
		}
		a.auth.FlushAudit(ctxBG)
		if rows := admin.do("GET", "/api/admin/audit?kind=space_unarchived", nil).want(t, 200, ""); !strings.Contains(rows.raw, sid) {
			t.Fatal(rows.raw)
		}
		// POST …/restore starts the restore of an archived space and answers at once.
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		r = admin.do("POST", "/api/admin/spaces/"+sid+"/restore", nil).want(t, 202, "")
		if r.body["space"] != sid || r.body["cache"] != "restoring" {
			t.Fatal(r.raw)
		}
		deadline = time.Now().Add(10 * time.Second)
		for admin.do("GET", "/api/admin/spaces/"+sid, nil).body["storage"].(map[string]any)["cache"] != "partial" {
			if time.Now().After(deadline) {
				t.Fatal("the restore did not finish")
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

// spaceOf is the space with the id in the person's list.
func spaceOf(t *testing.T, c *client, id string) map[string]any {
	t.Helper()
	for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		if s.(map[string]any)["id"] == id {
			return s.(map[string]any)
		}
	}
	t.Fatalf("no space %s in the list", id)
	return nil
}

func TestATenantAdministratorArchivesAndKeepsOnlyTheirTenantsSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// A plain member of the tenant may not.
		f.memB.do("POST", "/api/admin/spaces/"+f.spaceB+"/archive", nil).want(t, 403, "forbidden")
		f.memB.do("POST", "/api/admin/spaces/"+f.spaceB+"/restore", nil).want(t, 403, "forbidden")
		f.memB.do("PUT", "/api/admin/spaces/"+f.spaceB+"/storage", map[string]any{"keep": true}).want(t, 403, "forbidden")
		// Their own tenant's space: reached (the space has no remote here, which is the answer a local space gets).
		f.admB.do("POST", "/api/admin/spaces/"+f.spaceB+"/archive", nil).want(t, 409, "archive_needs_remote")
		// Another tenant's space is not there for them.
		f.admB.do("POST", "/api/admin/spaces/"+f.spaceA+"/archive", nil).want(t, 404, "not_found")
		f.admB.do("POST", "/api/admin/spaces/"+f.spaceA+"/restore", nil).want(t, 404, "not_found")
		// Keeping: the tenant's administrators keep their tenant's spaces from the archive, and nobody else's.
		r := f.admB.do("PUT", "/api/admin/spaces/"+f.spaceB+"/storage", map[string]any{"keep": true}).want(t, 200, "")
		if r.body["storage"].(map[string]any)["kept"] != true {
			t.Fatal(r.raw)
		}
		f.admB.do("PUT", "/api/admin/spaces/"+f.spaceA+"/storage", map[string]any{"keep": true}).want(t, 404, "not_found")
		if f.root.do("GET", "/api/admin/spaces/"+f.spaceB, nil).want(t, 200, "").body["storage"].(map[string]any)["kept"] != true {
			t.Fatal("the site's administrators do not see that the space is kept")
		}
		r = f.root.do("PUT", "/api/admin/spaces/"+f.spaceB+"/storage", map[string]any{"keep": false}).want(t, 200, "")
		if r.body["storage"].(map[string]any)["kept"] != false {
			t.Fatal(r.raw)
		}
	})
}

func TestATenantMayOnlyTightenTheEvictAndArchiveDays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		path := func(key string) string { return "/api/admin/tenants/" + f.tenB + "/settings/" + key }
		// The site's own values are the fields of storage.advanced, and the tenant's keys show them.
		s := settingOf(t, f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/settings", nil).want(t, 200, ""), "storage.advanced.archiveDays")
		if s["effective"] != float64(180) || s["site"].(map[string]any)["lower"].(map[string]any)["mode"] != "tighten" || s["strictness"] != "lower" {
			t.Fatalf("%v", s)
		}
		// More days than the site's are refused; fewer are kept and in effect.
		f.admB.do("PUT", path("storage.advanced.archiveDays"), map[string]any{"value": 365}).want(t, 409, "setting_restricted")
		f.admB.do("PUT", path("storage.advanced.evictDays"), map[string]any{"value": 31}).want(t, 409, "setting_restricted")
		f.admB.do("PUT", path("storage.advanced.evictDaysElevated"), map[string]any{"value": 15}).want(t, 409, "setting_restricted")
		f.admB.do("PUT", path("storage.advanced.archiveDaysHigh"), map[string]any{"value": 91}).want(t, 409, "setting_restricted")
		f.admB.do("PUT", path("storage.advanced.archiveDays"), map[string]any{"value": 0}).want(t, 400, "invalid")
		r := f.admB.do("PUT", path("storage.advanced.archiveDays"), map[string]any{"value": 60}).want(t, 200, "")
		if r.body["effective"] != float64(60) {
			t.Fatal(r.raw)
		}
		f.admB.do("PUT", path("storage.advanced.evictDays"), map[string]any{"value": 7}).want(t, 200, "")
		// Prefetch is reserved: stored and held to the site's (off, and for fewer people, are the stricter).
		f.admB.do("PUT", path("storage.advanced.prefetch.enabled"), map[string]any{"value": false}).want(t, 200, "")
		f.admB.do("PUT", path("storage.advanced.prefetch.activeDays"), map[string]any{"value": 30}).want(t, 200, "")
		// Another organisation's administrators cannot set them, and the site's own value is untouched by a tenant's.
		f.admA.do("PUT", path("storage.advanced.archiveDays"), map[string]any{"value": 10}).want(t, 404, "not_found")
		if v := f.root.siteValue("storage.advanced.archiveDays"); v != nil {
			t.Fatalf("a tenant's value became the site's: %v", v)
		}
		// The site decides what is looser: when it lowers its days, a tenant's higher value is held to them.
		f.root.putSetting("storage.advanced.archiveDays", 40).want(t, 200, "")
		s = settingOf(t, f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/settings", nil).want(t, 200, ""), "storage.advanced.archiveDays")
		if s["effective"] != float64(40) {
			t.Fatalf("the tenant's 60 days under the site's 40: %v", s)
		}
	})
}
