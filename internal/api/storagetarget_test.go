package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/store"
)

type ghInstall = githubapptest.Install

// The storage target of an organisation (3.6, docs/api.md "The tenant's storage
// target"): its administrators pick one of the organisation's own installations
// of the site's App on a GitHub organisation. The fixture is tenant B with the
// installation on "acme-gh" connected to it.

const targetPath = "/api/admin/tenants/%s/storage/target"

func tpath(tenant string) string { return strings.Replace(targetPath, "%s", tenant, 1) }

// connectOrg has tenant B's administrator connect the installation on the
// GitHub organisation, and returns its id.
func connectOrg(t *testing.T, a *acc, f *tenFx, login, org string) int64 {
	t.Helper()
	if a.fake.Account(login) == nil {
		a.fake.AddUser(login)
	}
	if a.fake.Account(org) == nil {
		a.fake.AddOrg(org, login)
		a.fake.Install(org, "all")
	}
	a.fake.AddMember(org, login)
	installGitHub(t, a, f.admB, "/api/admin/github/install", map[string]any{"account": org}, login, org)
	for _, it := range items(t, f.admB.do("GET", "/api/admin/github/installations", nil).want(t, 200, "")) {
		if it["account"] == org {
			return int64(it["id"].(float64))
		}
	}
	t.Fatalf("%s was not connected", org)
	return 0
}

func putTarget(c *client, tenant string, id int64, prefix string) result {
	return c.do("PUT", tpath(tenant), map[string]any{"kind": "github", "installation": id, "prefix": prefix})
}

func targetOf(t *testing.T, r result) map[string]any {
	t.Helper()
	m, _ := r.body["target"].(map[string]any)
	if m == nil {
		t.Fatalf("no target: %s", r.raw)
	}
	return m
}

// spaceAtTarget makes a space of tenant B whose repository was made at the
// target (it names the target, as a space made there will).
func spaceAtTarget(t *testing.T, a *acc, f *tenFx, name, target string, installation int64) string {
	t.Helper()
	id := f.admB.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
	err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: id, URL: "https://github.com/acme-gh/" + id + ".git", Branch: "main", State: "ok", Updated: a.clock.Now(),
		CredType: "connection", Provider: "github", Via: "app", InstallationID: installation, RepoID: 1, TargetID: target})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAnAdministratorSetsShowsAndChecksTheStorageTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		// Nothing yet.
		r := f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")
		if r.body["target"] != nil || len(r.body["old"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		// Members hold no key for it, and the default tenant has no organisation.
		f.memB.do("GET", tpath(f.tenB), nil).want(t, 403, "forbidden")
		f.admA.do("GET", tpath(f.tenB), nil).want(t, 404, "not_found")
		f.admA.do("PUT", tpath("T0000000000"), map[string]any{"kind": "github", "installation": inst}).want(t, 404, "not_found")
		// Set: verified against GitHub, the organisation read from the installation.
		before := a.fake.Minted()
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "n-"))
		if tg["state"] != "ok" || tg["owner"] != "acme-gh" || tg["installation"] != float64(inst) || tg["prefix"] != "n-" || tg["app"] != "site" || tg["kind"] != "github" ||
			tg["reason"] != "" || tg["spaces"] != float64(0) || tg["inUse"] != true || tg["checkedAt"] == nil {
			t.Fatalf("%v", tg)
		}
		if a.fake.Minted() != before+1 {
			t.Fatalf("the check made %d tokens, want 1", a.fake.Minted()-before)
		}
		id := tg["id"]
		// A site administrator reads it too, and the prefix changes in place.
		if g := targetOf(t, f.root.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["id"] != id {
			t.Fatalf("%v", g)
		}
		tg = targetOf(t, putTarget(f.admB, f.tenB, inst, ""))
		if tg["id"] != id || tg["prefix"] != "" {
			t.Fatalf("%v", tg)
		}
		// A check by hand, once a minute for the tenant.
		if g := targetOf(t, f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")); g["state"] != "ok" {
			t.Fatalf("%v", g)
		}
		c := f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 429, "rate_limited")
		if c.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		a.clock.Advance(time.Minute + time.Second)
		f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")
		// Every change is audited, for the organisation's own administrators too.
		a.auth.FlushAudit(t.Context())
		for _, c := range []*client{f.root, f.admB} {
			au := c.do("GET", "/api/admin/audit?kind=storage_target_changed", nil).want(t, 200, "")
			if n := strings.Count(au.raw, `"storage_target_changed"`); n < 4 || !strings.Contains(au.raw, "acme-gh") {
				t.Fatalf("%d rows: %s", n, au.raw)
			}
		}
		// Bad requests.
		for _, b := range []map[string]any{
			{"kind": "gitlab", "installation": inst},
			{"kind": "github"},
			{"kind": "github", "installation": inst, "prefix": "Bad Prefix"},
			{"kind": "github", "installation": inst, "prefix": "-x"},
			{"kind": "github", "installation": inst, "prefix": strings.Repeat("a", 22)},
			{"kind": "github", "installation": inst, "app": "other"},
		} {
			f.admB.do("PUT", tpath(f.tenB), b).want(t, 400, "invalid")
		}
		// The site's App is not the organisation's own.
		f.admB.do("PUT", tpath(f.tenB), map[string]any{"kind": "github", "app": "tenant", "installation": inst}).want(t, 400, "invalid")
	})
}

// Another organisation's installation, a person's, and one that does not exist
// answer the same, so the route is no way to find out about installations.
func TestTheStorageTargetTellsNothingOfOtherInstallations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		// A person's installation, and one an organisation C connected.
		a.fake.AddUser("mem-a-gh")
		a.fake.AddRepo("mem-a-gh", "notes", true)
		installGitHub(t, a, f.memA, "/api/account/github/install", map[string]any{}, "mem-a-gh", "mem-a-gh")
		mine := a.fake.InstallationOn("mem-a-gh")
		rc := f.root.do("POST", "/api/admin/tenants", map[string]any{"slug": "beta", "name": "Beta Corp", "admin": map[string]any{"username": "adm-c"}}).want(t, 201, "")
		admC := a.newClient("")
		admC.do("POST", "/api/invites/accept", map[string]any{"token": rc.body["invite"].(map[string]any)["token"], "username": "adm-c", "name": "Admin C", "password": pw}).want(t, 201, "")
		a.fake.AddUser("adm-c-gh")
		a.fake.AddOrg("beta-gh", "adm-c-gh")
		a.fake.Install("beta-gh", "all")
		installGitHub(t, a, admC, "/api/admin/github/install", map[string]any{"account": "beta-gh"}, "adm-c-gh", "beta-gh")
		theirs := a.fake.InstallationOn("beta-gh")
		var first string
		for _, id := range []int64{theirs, mine, 987654321} {
			r := putTarget(f.admB, f.tenB, id, "").want(t, 400, "invalid")
			if r.body["reason"] != "installation_not_yours" {
				t.Fatalf("%s", r.raw)
			}
			if first == "" {
				first = r.raw
			} else if r.raw != first {
				t.Fatalf("the answers differ:\n%s\n%s", first, r.raw)
			}
		}
		if r := f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""); r.body["target"] != nil {
			t.Fatalf("a target was made: %s", r.raw)
		}
	})
}

func TestTheStorageTargetNeedsTenantToBeAnAllowedMode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		putMode(t, f.admB, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"value": "own", "lower": map[string]any{"mode": "restrict", "options": []string{"server", "own"}}})
		r := putTarget(f.admB, f.tenB, inst, "").want(t, 403, "feature_off")
		if r.body["feature"] != "storage.mode" {
			t.Fatalf("%s", r.raw)
		}
		f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 403, "feature_off")
		// What is there stays visible, and removable.
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["id"] != tg["id"] {
			t.Fatalf("%v", g)
		}
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 204, "")
	})
}

func TestAnInstallationWithoutThePermissionMakesABrokenTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		a.fake.SetInstall(inst, func(in *ghInstall) { in.Perms = map[string]string{"contents": "write", "metadata": "read"} })
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		if tg["state"] != "broken" || tg["reason"] != "missing_permission:repository_creation" {
			t.Fatalf("%v", tg)
		}
		// The organisation accepts the permission: GitHub says so, and the target works again.
		a.fake.AcceptPermissions(inst, "adm-b-gh", nil)
		for _, e := range a.fake.Events() {
			deliverGitHub(t, a, e).want(t, 204, "")
		}
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["state"] != "ok" || g["reason"] != "" {
			t.Fatalf("%v", g)
		}
		// Selected repositories only is a warning, not a failure.
		a.fake.SetInstall(inst, func(in *ghInstall) { in.Selection = "selected" })
		r := putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		if w, _ := targetOf(t, r)["warnings"].([]any); len(w) != 1 || w[0] != "repository_selection_selected" || targetOf(t, r)["state"] != "ok" {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestASuspendedInstallationBreaksTheTargetAndItsSpacesUntilItIsLifted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		sp := realSpaceAtTarget(t, a, f, "At target", tg["id"].(string))
		deliver := func() {
			for _, e := range a.fake.Events() {
				deliverGitHub(t, a, e).want(t, 204, "")
			}
		}
		a.fake.Suspend(inst, "adm-b-gh")
		deliver()
		g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		if g["state"] != "broken" || g["reason"] != "suspended" || g["spaces"] != float64(1) {
			t.Fatalf("%v", g)
		}
		rem, err := store.GetRemote(t.Context(), a.st.Q(), sp, store.RoleContent)
		if err != nil || rem.State != store.RemoteError || rem.ErrorKind != store.AccessLost {
			t.Fatalf("%+v %v", rem, err)
		}
		// The claim is kept: the organisation's console still lists it.
		if l := items(t, f.admB.do("GET", "/api/admin/github/installations", nil).want(t, 200, "")); len(l) != 1 {
			t.Fatalf("%v", l)
		}
		// A check by hand while it is suspended finds the same.
		if c := targetOf(t, f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")); c["state"] != "broken" || c["reason"] != "suspended" {
			t.Fatalf("%v", c)
		}
		a.fake.Unsuspend(inst, "adm-b-gh")
		deliver()
		if g = targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["state"] != "ok" || g["reason"] != "" {
			t.Fatalf("%v", g)
		}
		// Its space works again: the remote leaves access_lost.
		deadline := time.Now().Add(10 * time.Second)
		for {
			rem, err = store.GetRemote(t.Context(), a.st.Q(), sp, store.RoleContent)
			if err == nil && rem.State != store.RemoteError {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the space is still %+v %v", rem, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		// GitHub's doing is audited, with no one to blame.
		a.auth.FlushAudit(t.Context())
		au := f.admB.do("GET", "/api/admin/audit?kind=storage_target_changed", nil).want(t, 200, "")
		if !strings.Contains(au.raw, `"github"`) || !strings.Contains(au.raw, "suspended") {
			t.Fatalf("%s", au.raw)
		}
	})
}

func TestTheTargetCannotBeRemovedWhileSpacesAreAtIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 204, "")
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 404, "not_found")
		tg = targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		spaceAtTarget(t, a, f, "One", tg["id"].(string), inst)
		spaceAtTarget(t, a, f, "Two", tg["id"].(string), inst)
		r := f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 409, "conflict")
		if r.body["spaces"] != float64(2) {
			t.Fatalf("%s", r.raw)
		}
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(2) {
			t.Fatalf("%v", g)
		}
	})
}

// A new installation makes a new target, and the old one stays, read only, while
// spaces are on it; with none on it, it goes.
func TestChangingTheInstallationKeepsTheOldTargetForItsSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		one := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		two := connectOrg(t, a, f, "adm-b-gh", "acme-two")
		t1 := targetOf(t, putTarget(f.admB, f.tenB, one, "").want(t, 200, ""))
		// No space on the first: it goes.
		t2 := targetOf(t, putTarget(f.admB, f.tenB, two, "").want(t, 200, ""))
		if t2["id"] == t1["id"] || t2["owner"] != "acme-two" {
			t.Fatalf("%v", t2)
		}
		if r := f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""); len(r.body["old"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM storage_targets WHERE owner = '`+f.tenB+`'`); n != 1 {
			t.Fatalf("%d targets", n)
		}
		// A space on the second: it stays when the target moves back.
		spaceAtTarget(t, a, f, "On two", t2["id"].(string), two)
		r := putTarget(f.admB, f.tenB, one, "").want(t, 200, "")
		cur, old := targetOf(t, r), r.body["old"].([]any)
		if cur["owner"] != "acme-gh" || cur["inUse"] != true || len(old) != 1 {
			t.Fatalf("%s", r.raw)
		}
		o := old[0].(map[string]any)
		if o["id"] != t2["id"] || o["inUse"] != false || o["spaces"] != float64(1) {
			t.Fatalf("%v", o)
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM storage_targets WHERE owner = '`+f.tenB+`' AND in_use <> 0`); n != 1 {
			t.Fatalf("%d targets in use", n)
		}
	})
}

// The organisation uninstalls the App and installs it again: the target is
// rebound to the new installation, its spaces with it.
func TestReinstallingTheAppRebindsTheTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "p-").want(t, 200, ""))
		sp := spaceAtTarget(t, a, f, "At target", tg["id"].(string), inst)
		a.fake.Uninstall(inst, "adm-b-gh")
		for _, e := range a.fake.Events() {
			deliverGitHub(t, a, e).want(t, 204, "")
		}
		g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		if g["state"] != "broken" || g["reason"] != "not_installed" || g["installation"] != float64(inst) {
			t.Fatalf("%v", g)
		}
		// The App is installed on the same organisation again.
		a.fake.Install("acme-gh", "all")
		installGitHub(t, a, f.admB, "/api/admin/github/install", map[string]any{"account": "acme-gh"}, "adm-b-gh", "acme-gh")
		now := a.fake.InstallationOn("acme-gh")
		if now == 0 || now == inst {
			t.Fatalf("installation %d", now)
		}
		g = targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		if g["id"] != tg["id"] || g["installation"] != float64(now) || g["state"] != "ok" || g["prefix"] != "p-" || g["spaces"] != float64(1) {
			t.Fatalf("%v", g)
		}
		rem, err := store.GetRemote(t.Context(), a.st.Q(), sp, store.RoleContent)
		if err != nil || rem.InstallationID != now {
			t.Fatalf("%+v %v", rem, err)
		}
	})
}

// Disconnecting the installation in the console is allowed, and breaks the target.
func TestDisconnectingTheInstallationBreaksTheTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		tg := targetOf(t, putTarget(f.admB, f.tenB, inst, "").want(t, 200, ""))
		spaceAtTarget(t, a, f, "At target", tg["id"].(string), inst)
		f.admB.do("DELETE", "/api/admin/github/installations/"+itoa(inst), nil).want(t, 200, "")
		g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))
		if g["state"] != "broken" || g["reason"] != "not_installed" {
			t.Fatalf("%v", g)
		}
		// A check by hand says the same: the installation is no longer one of the organisation's.
		a.clock.Advance(time.Minute)
		if c := targetOf(t, f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")); c["state"] != "broken" || c["reason"] != "not_installed" {
			t.Fatalf("%v", c)
		}
	})
}

// A check spends the tenant's outbound share (rate.outboundPerMinute).
func TestACheckOfTheTargetSpendsTheOutboundShare(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/rate.outboundPerMinute", map[string]any{"siteRule": map[string]any{"value": 1}}).want(t, 200, "")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		r := putTarget(f.admB, f.tenB, inst, "x").want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// The refused request changed nothing.
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["prefix"] != "" {
			t.Fatalf("%v", g)
		}
	})
}
