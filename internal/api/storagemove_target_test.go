package api_test

import (
	"strings"
	"testing"
	"time"
)

// The organisation changes its target: the spaces made at the old one are offered a
// move, and moving one makes its repositories at the new one while the old stay as
// they were.
func TestASpaceMovesFromTheOldTargetToTheNewOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, oldTarget := targetFx(t, a, "")
		sid := mkAtTarget(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		addPage(t, f.memB, sid, "One", "one\n")
		oldHead := rg(t, a.fake.BareDir("acme-gh/alpha"), "rev-parse", "main")
		inst2 := connectOrg(t, a, f, "adm-b-gh2", "other-gh")
		nt := targetOf(t, putTarget(f.admB, f.tenB, inst2, "").want(t, 200, ""))
		newTarget := nt["id"].(string)
		if newTarget == oldTarget {
			t.Fatal("the target did not change")
		}
		putMode(t, f.admB, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"value": "tenant"})
		list := f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/moves?mode=tenant", nil).want(t, 200, "")
		got := items(t, list)
		if len(got) != 1 || got[0]["space"].(map[string]any)["id"] != sid || got[0]["target"] != oldTarget || list.body["effective"].(map[string]any)["target"] != newTarget {
			t.Fatalf("%s", list.raw)
		}
		a.clock.Advance(time.Hour)
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" || j["error"] != "" {
			t.Fatalf("%v", j)
		}
		rm := f.memB.do("GET", "/api/spaces/"+sid+"/remote", nil).want(t, 200, "")
		if c := rm.body["credential"].(map[string]any); c["target"] != newTarget || !strings.HasSuffix(rm.body["url"].(string), "/other-gh/alpha.git") {
			t.Fatalf("%s", rm.raw)
		}
		as := f.memB.do("GET", "/api/spaces/"+sid+"/remote/assets", nil).want(t, 200, "")
		if !strings.HasSuffix(as.body["url"].(string), "/other-gh/alpha-assets.git") {
			t.Fatalf("%s", as.raw)
		}
		if got, want := rg(t, a.fake.BareDir("other-gh/alpha"), "rev-parse", "main"), rg(t, cloneDir(a, sid), "rev-parse", "HEAD"); got != want {
			t.Fatalf("the new repository is at %s, the space at %s", got, want)
		}
		// The old repositories are as they were; nothing is offered any more.
		if got := rg(t, a.fake.BareDir("acme-gh/alpha"), "rev-parse", "main"); got != oldHead {
			t.Fatalf("the old repository moved: %s", got)
		}
		if a.fake.RepoByName("acme-gh/alpha-assets") == nil {
			t.Fatal("the old attachment repository is gone")
		}
		for _, it := range items(t, f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/moves", nil).want(t, 200, "")) {
			if it["space"].(map[string]any)["id"] == sid {
				t.Fatalf("a space that moved is offered again: %v", it)
			}
		}
	})
}
