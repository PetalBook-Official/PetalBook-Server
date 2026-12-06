package api_test

import (
	"sort"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
)

// Milestone 3.5, part 3: what people come back to (a sign-in or an open of the
// app restores what was archived), the waits, and the tenant's own page of
// storage figures.

func storageCache(t *testing.T, c *client, sid string) string {
	t.Helper()
	return c.do("GET", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"].(string)
}

func TestSigningInAndOpeningTheAppRestoreWhatThePersonComesBackToAtMostOnceInSixHours(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 2)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		if c := storageCache(t, admin, sid); c != "archived" {
			t.Fatalf("cache %q", c)
		}
		waitCache := func(want func(string) bool) bool {
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if want(storageCache(t, admin, sid)) {
					return true
				}
				time.Sleep(50 * time.Millisecond)
			}
			return false
		}
		// Signing in queues it, and it is restored without anyone opening it.
		a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		if !waitCache(func(c string) bool { return c != "archived" && c != "restoring" }) {
			t.Fatalf("not prefetched after a sign-in: %s", storageCache(t, admin, sid))
		}
		// The app opened with a session within six hours of that: not counted.
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		a.clock.Advance(5 * time.Hour)
		admin.do("GET", "/api/session", nil).want(t, 200, "")
		time.Sleep(300 * time.Millisecond)
		if c := storageCache(t, admin, sid); c != "archived" {
			t.Fatalf("a visit within six hours restored it: %s", c)
		}
		// After six hours the session itself counts.
		a.clock.Advance(2 * time.Hour)
		admin.do("GET", "/api/session", nil).want(t, 200, "")
		if !waitCache(func(c string) bool { return c != "archived" && c != "restoring" }) {
			t.Fatalf("not prefetched when the app was opened: %s", storageCache(t, admin, sid))
		}
		// A prefetch is no open: nothing in the waits.
		w := admin.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "").body["waits"].(map[string]any)
		if w["opens"] != float64(0) || w["restoreShare"] != float64(0) {
			t.Fatalf("%v", w)
		}
	})
}

func TestThePressureEndpointShowsTheWaitsAndWhetherReclaimingIsSlowed(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		pid := admin.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, "").body["items"].([]any)[0].(map[string]any)["id"].(string)
		w := func() map[string]any {
			return admin.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "").body["waits"].(map[string]any)
		}
		// Opened once: one open, no restore.
		admin.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, "")
		if got := w(); got["opens"] != float64(1) || got["restoreShare"] != float64(0) || got["restoreP95Seconds"] != float64(0) {
			t.Fatalf("%v", got)
		}
		// Opened after it was evicted: the restore is in the share and the wait in the p95.
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+sid+"/evict", nil).want(t, 204, "")
		admin.do("GET", "/api/spaces/"+sid+"/pages/"+pid, nil).want(t, 200, "") // a page's text is a file: restored first
		got := w()
		if got["opens"] != float64(2) || got["restoreShare"] != 0.5 || got["restoreP95Seconds"].(float64) <= 0 {
			t.Fatalf("%v", got)
		}
		// Too few opens to say anything: not slowed, however high the share (the rule of the hour is in the
		// controller's own tests).
		a.clock.Advance(2 * time.Hour)
		if err := a.mgr.PressureRound(ctxBG); err != nil {
			t.Fatal(err)
		}
		if admin.do("GET", "/api/admin/storage/pressure", nil).want(t, 200, "").body["slowed"] != false {
			t.Fatal("slowed by two opens")
		}
	})
}

func TestATenantAdministratorsStoragePageHasTheTenantsFiguresAndNothingOfTheSite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pressureOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		path := "/api/admin/tenants/" + f.tenB + "/storage/usage"
		// The tenant's allocation, and what its spaces hold.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.bytes", map[string]any{"siteLock": true, "value": 500 << 20}).want(t, 200, "")
		if _, err := a.st.Q().Exec(ctxBG, `UPDATE spaces SET size_bytes = ?, index_bytes = 1000 WHERE id = ?`, 200<<20, f.spaceB); err != nil {
			t.Fatal(err)
		}
		if _, err := a.st.RecountUsage(ctxBG); err != nil {
			t.Fatal(err)
		}
		r := f.admB.do("GET", path, nil).want(t, 200, "")
		keys := func(m map[string]any) string {
			var ks []string
			for k := range m {
				ks = append(ks, k)
			}
			sort.Strings(ks)
			return strings.Join(ks, ",")
		}
		if got := keys(r.body); got != "allocatedBytes,next,overAllocation,usedBytes,waits" {
			t.Fatalf("keys %s: %s", got, r.raw)
		}
		if keys(r.body["waits"].(map[string]any)) != "opens,restoreP95Seconds,restoreShare" {
			t.Fatal(r.raw)
		}
		if r.body["allocatedBytes"] != float64(500<<20) || r.body["usedBytes"].(float64) != float64(200<<20+1000) || r.body["overAllocation"] != false {
			t.Fatal(r.raw)
		}
		// Nothing of the server: no band, no pressure, no budget, no disk, no reclaims.
		for _, w := range []string{`"band"`, `"pressure"`, `"budget"`, `"reserve`, `"diskFree`, `"recent"`, `"slowed"`, `"allocated"`, `"top"`, `"since"`, `"mode"`, `"used":`, `"overcommitted"`, "tenants"} {
			if strings.Contains(r.raw, w) {
				t.Errorf("a tenant's page has %s: %s", w, r.raw)
			}
		}
		// Over its allocation.
		if _, err := a.st.Q().Exec(ctxBG, `UPDATE spaces SET size_bytes = ? WHERE id = ?`, 600<<20, f.spaceB); err != nil {
			t.Fatal(err)
		}
		if _, err := a.st.RecountUsage(ctxBG); err != nil {
			t.Fatal(err)
		}
		if r = f.admB.do("GET", path, nil).want(t, 200, ""); r.body["overAllocation"] != true {
			t.Fatal(r.raw)
		}
		// A site administrator reads any tenant's; a tenant's member and an anonymous caller may not.
		f.root.do("GET", path, nil).want(t, 200, "")
		f.memB.do("GET", path, nil).want(t, 403, "forbidden")
		a.newClient("").do("GET", path, nil).want(t, 401, "")
		// Another tenant's administrator is told there is no such tenant, as for a tenant that does not exist:
		// the answer is the one of an id that is nobody's.
		other := f.admA.do("GET", path, nil)
		fake := f.admA.do("GET", "/api/admin/tenants/"+fakeID+"/storage/usage", nil)
		if other.code != fake.code || other.raw != fake.raw || other.code != 404 {
			t.Fatalf("another tenant's administrator: %d %s, a made-up tenant: %d %s", other.code, other.raw, fake.code, fake.raw)
		}
		// A tenant with no allocation says so.
		r = f.admA.do("GET", "/api/admin/tenants/"+f.tenA+"/storage/usage", nil).want(t, 200, "")
		if r.body["allocatedBytes"] != nil || r.body["overAllocation"] != false {
			t.Fatal(r.raw)
		}
	})
}

func TestATenantsNextCandidatesAreItsOwnSpacesOnly(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, storageOpts(n, func(o *spaces.Options) { o.EvictEvery = -1 }), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		// A space of tenant A that follows a remote, and a local one of B's.
		sa := f.admA.do("POST", "/api/spaces", map[string]any{"name": "A followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		// Tenant A tightens its days to 3: the space is idle past them after four.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/storage.advanced.evictDays", map[string]any{"value": 3}).want(t, 200, "")
		a.clock.Advance(4 * 24 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		f.root.putSetting("storage.advanced.mode", "manual").want(t, 200, "") // the controller only lists what it would do
		if err := a.mgr.PressureRound(ctxBG); err != nil {
			t.Fatal(err)
		}
		// It is idle past the days: A's page lists it as the next to evict; B's lists nothing of A's.
		ra := f.admA.do("GET", "/api/admin/tenants/"+f.tenA+"/storage/usage", nil).want(t, 200, "")
		rb := f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/storage/usage", nil).want(t, 200, "")
		if strings.Contains(rb.raw, sa) {
			t.Fatalf("tenant B's page lists a space of A: %s", rb.raw)
		}
		next, _ := ra.body["next"].([]any)
		found := false
		for _, it := range next {
			m := it.(map[string]any)
			if m["space"].(map[string]any)["id"] == sa && m["step"] == "evict" {
				found = true
			}
		}
		// The controller in auto mode may have evicted it in its round already: then it is archive that is next or nothing.
		if !found && storageCache(t, f.root, sa) != "evicted" {
			t.Fatalf("A's space is not among its next candidates: %s", ra.raw)
		}
	})
}
