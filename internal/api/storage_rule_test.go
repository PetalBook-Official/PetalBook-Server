package api_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/spaces"
)

// GET /api/admin/storage?level= says what a level would do, and does nothing.
func TestALevelIsPreviewedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin, member, org := fgSetupOrg(t, a, kind, f, true)
		mk := func(name string, storage map[string]any) {
			body := map[string]any{"name": name}
			if storage != nil {
				body["storage"] = storage
			}
			member.do("POST", "/api/spaces", body).want(t, 201, "")
		}
		mk("Local", nil)
		mk("Own", fgSync(kind, map[string]any{"owner": "acme", "name": "own", "create": true, "assets": false}))
		a.clock.Advance(time.Minute) // they were there before the level
		look := func(query string) map[string]any {
			return admin.do("GET", "/api/admin/storage?"+query, nil).want(t, 200, "").body["preview"].(map[string]any)
		}
		num := func(v map[string]any, key string) int { return int(v[key].(float64)) }
		all := look("level=all&graceDays=5")
		if all["refused"] != "" || num(all, "own") != 1 || num(all, "due") == 0 || num(all, "stay") != 0 || num(all, "organizations") != 1 || all["deadline"] == nil || all["graceDays"] != float64(5) {
			t.Fatalf("%v", all)
		}
		if v := look("level=new"); num(v, "due") != 0 || num(v, "own") != 1 || num(v, "stay") != num(all, "due") || v["deadline"] != nil {
			t.Fatalf("%v", v)
		}
		if g := admin.do("GET", "/api/admin/storage", nil).want(t, 200, ""); g.body["affected"].(map[string]any)["inGrace"] != float64(0) || admin.siteValue("storage.remotes.scope") != "suggest" {
			t.Fatalf("a preview changed something: %s", g.raw)
		}
		r := admin.putSetting("storage.remotes.scope", "all").want(t, 200, "")
		if r.body["remotes"].(map[string]any)["inGrace"] != all["due"] {
			t.Fatalf("saved: %s, foretold: %v", r.raw, all)
		}
		if v := look("level=off"); v["released"] != all["due"] || v["stay"] != all["due"] {
			t.Fatalf("%v", v)
		}
		// What a write would be refused with.
		admin.do("PUT", "/api/admin/settings/storage.remotes.scope", map[string]any{"value": "off"}).want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.mode", map[string]any{"value": "server", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if v := look("level=new"); v["refused"] != "conflict" {
			t.Fatalf("%v", v)
		}
		for _, q := range []string{"level=most", "level=", "level=new&graceDays=x", "level=new&graceDays=900", "level=new&require=nowhere"} {
			admin.do("GET", "/api/admin/storage?"+q, nil).want(t, 400, "invalid")
		}
		member.do("GET", "/api/admin/storage?level=all", nil).want(t, 403, "forbidden")
		_ = org
	})
}

// The two settings hold each other: neither write takes the other's way.
func TestTheLevelAndTheModesAreNotSetAgainstEachOther(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin, _, org := fgSetupOrg(t, a, kind, f, true)
		only := func(mode string) map[string]any {
			return map[string]any{"value": mode, "lower": map[string]any{"mode": "restrict", "options": []string{mode}}}
		}
		admin.putSetting("storage.remotes.scope", "new").want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.mode", only("server")).want(t, 409, "conflict")
		admin.do("PUT", "/api/admin/tenants/"+org+"/settings/storage.mode", only("server")).want(t, 409, "conflict")
		admin.do("PUT", "/api/admin/settings/storage.mode", only("own")).want(t, 200, "")
		admin.putSetting("storage.remotes.scope", "suggest").want(t, 200, "")
		admin.do("PUT", "/api/admin/settings/storage.mode", only("server")).want(t, 200, "")
		admin.putSetting("storage.remotes.scope", "new").want(t, 409, "conflict")
	})
}

// An organization's own level: only "all", a repository from the start for new
// spaces, no way back, and no last day for what is there.
func TestAnOrganizationAsksForARepositoryFromTheStart(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin, member, org := fgSetupOrg(t, a, kind, f, true)
		key := "/api/admin/tenants/" + org + "/settings/storage.remotes.scope"
		member.do("POST", "/api/spaces", map[string]any{"name": "Before"}).want(t, 201, "")
		own := member.do("POST", "/api/spaces", map[string]any{"name": "Own", "storage": fgSync(kind, map[string]any{"owner": "acme", "name": "own", "create": true, "assets": false})}).want(t, 201, "").body["id"].(string)
		for _, v := range []string{"off", "suggest", "new"} {
			admin.do("PUT", key, map[string]any{"value": v}).want(t, 409, "setting_restricted")
		}
		admin.do("PUT", key, map[string]any{"value": "all"}).want(t, 200, "")
		if s := settingOf(t, member.do("GET", "/api/settings", nil).want(t, 200, ""), "storage.remotes.scope"); s["effective"] != "all" {
			t.Fatal(s)
		}
		r := member.do("POST", "/api/spaces", map[string]any{"name": "Local"}).want(t, 409, "remote_required")
		if r.body["reason"] != "new_space" {
			t.Fatal(r.raw)
		}
		if r = member.do("DELETE", "/api/spaces/"+own+"/remote", nil).want(t, 409, "remote_required"); r.body["reason"] != "one_way" {
			t.Fatal(r.raw)
		}
		// The last days are the site's alone.
		if v := admin.do("GET", "/api/admin/storage", nil).want(t, 200, ""); v.body["affected"].(map[string]any)["inGrace"] != float64(0) {
			t.Fatal(v.raw)
		}
	})
}

// A space that waits on the server names who can connect the organization, to
// its maker alone and never in the default organization.
func TestANewSpaceInAnOrganizationSaysWhoCanConnect(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin, member, _ := fgSetupOrg(t, a, kind, f, true)
		admin.putSetting("storage.remotes.scope", "new").want(t, 200, "")
		note := func(m map[string]any) map[string]any {
			n, _ := m["storage"].(map[string]any)["remote"].(map[string]any)
			return n
		}
		made := member.do("POST", "/api/spaces", map[string]any{"name": "Waiting"}).want(t, 201, "")
		n := note(made.body)
		if n == nil || n["deadline"] == nil {
			t.Fatal(made.raw)
		}
		l, _ := n["administrators"].([]any)
		for _, p := range l {
			if m := p.(map[string]any); m["id"] == nil || m["name"] == nil || len(m) != 2 {
				t.Fatalf("an administrator is an id and a name: %v", m)
			}
		}
		if len(l) == 0 || len(l) > 3 {
			t.Fatal(made.raw)
		}
		for _, s := range member.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
			if m := note(s.(map[string]any)); m != nil && m["administrators"] != nil {
				t.Fatalf("the list names them: %v", m)
			}
		}
		if r := admin.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, ""); note(r.body)["administrators"] != nil {
			t.Fatal(r.raw)
		}
	})
}

// Another organization is no way out of a repository of one's own: a space whose
// place the target does not have stays where it is, and the dry run says so.
func TestASpaceDoesNotLeaveItsRepositoryByWayOfAnotherOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Notes")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		f.root.putSetting("storage.remotes.scope", "all").want(t, 200, "")
		path := "/api/admin/spaces/" + sid + "/move-tenant"
		d := f.root.do("POST", path, map[string]any{"tenant": f.tenA, "owner": f.userA, "dryRun": true}).want(t, 200, "")
		if st := d.body["storage"].(map[string]any); st["blocked"] != true || st["reason"] != "one_way" || st["message"] == "" {
			t.Fatal(d.raw)
		}
		r := f.root.do("POST", path, map[string]any{"tenant": f.tenA, "owner": f.userA}).want(t, 409, "remote_required")
		if r.body["reason"] != "one_way" {
			t.Fatal(r.raw)
		}
		if got := tenantOfSpace(t, a, sid); got != f.tenB {
			t.Fatalf("it went to %s", got)
		}
		f.root.putSetting("storage.remotes.scope", "off").want(t, 200, "")
		if d := f.root.do("POST", path, map[string]any{"tenant": f.tenA, "owner": f.userA, "dryRun": true}).want(t, 200, ""); d.body["storage"].(map[string]any)["reason"] != nil {
			t.Fatal(d.raw)
		}
	})
}

// A merge does not take a space out of its own repository either: it says which
// spaces keep it from being made, and starts with none of them.
func TestAMergeSaysWhichSpacesWouldLeaveTheirRepository(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Notes")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		f.root.putSetting("storage.remotes.scope", "new").want(t, 200, "")
		path := "/api/admin/tenants/" + f.tenB + "/merge-into"
		d := f.root.do("POST", path, map[string]any{"target": f.tenA, "dryRun": true}).want(t, 200, "")
		bs := d.body["blockers"].([]any)
		if len(bs) != 1 || d.body["blockerCount"] != float64(1) {
			t.Fatal(d.raw)
		}
		if b := bs[0].(map[string]any); b["space"] != sid || b["name"] != "Notes" || b["reason"] != "one_way" || b["message"] == "" {
			t.Fatal(d.raw)
		}
		r := f.root.do("POST", path, map[string]any{"target": f.tenA}).want(t, 409, "remote_required")
		if r.body["reason"] != "one_way" {
			t.Fatal(r.raw)
		}
		if got := tenantOfSpace(t, a, sid); got != f.tenB {
			t.Fatalf("it went to %s", got)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM jobs WHERE kind = 'tenant.merge'`); n != 0 {
			t.Fatalf("%d merges were begun", n)
		}
	})
}

// A level set while a merge is under way does not stop it in the middle.
func TestALevelSetDuringAMergeDoesNotStopIt(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"tenant:after", "merge:space"} {
		t.Run(step, func(t *testing.T) {
			p := &moveProbe{}
			o := ghOpts
			o.spaces = func(o *spaces.Options) { o.MoveHook = p.hook }
			eachAccounts(t, o, func(t *testing.T, a *acc) {
				f, _ := targetFx(t, a, "")
				var ids []string
				for _, n := range []string{"One", "Two"} {
					sid := mkServerSpace(t, f.memB, n)
					if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
						t.Fatalf("%v", j)
					}
					ids = append(ids, sid)
				}
				var once atomic.Bool
				p.set(func(_ context.Context, _, s string) error {
					if s == step && once.CompareAndSwap(false, true) {
						f.root.putSetting("storage.remotes.scope", "new").want(t, 200, "")
					}
					return nil
				})
				r := f.root.do("POST", "/api/admin/tenants/"+f.tenB+"/merge-into", map[string]any{"target": f.tenA}).want(t, 202, "")
				if j := waitJob(t, f.root, r.body["job"].(map[string]any)["id"].(string)); j["state"] != "done" || !once.Load() {
					t.Fatalf("%v", j)
				}
				for _, id := range ids {
					if got := tenantOfSpace(t, a, id); got != f.tenA {
						t.Fatalf("%s is in %s", id, got)
					}
				}
				if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_move_after`); n != 0 {
					t.Fatalf("%d spaces are left halfway", n)
				}
			})
		})
	}
}
