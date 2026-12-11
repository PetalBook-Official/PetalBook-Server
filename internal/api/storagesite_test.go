package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The site's storage organisation (3.6, docs/api.md "The site's storage
// organisation"): one GitHub organisation, an installation of the site's App
// connected to the site (the default tenant), where every tenant's spaces may be
// stored (mode "site") and whose repositories the server manages.

const sitePath = "/api/admin/storage/site-target"

// siteInstall is the App installed on a GitHub organisation that nobody here has
// connected: the site's administrator names it, and the server claims it for the
// site.
func siteInstall(t *testing.T, a *acc, org string) int64 {
	t.Helper()
	if a.fake.Account(org) == nil {
		a.fake.AddUser(org + "-owner")
		a.fake.AddOrg(org, org+"-owner")
	}
	return a.fake.Install(org, "all")
}

// heldBy is who holds the installation on this server: "tenant:<id>", "user", or "".
func heldBy(t *testing.T, a *acc, id int64) string {
	t.Helper()
	in, err := store.GetGitHubInstallation(t.Context(), a.st.Q(), "github", id)
	switch {
	case err != nil:
		return ""
	case in.OwnerTenant != "":
		return "tenant:" + in.OwnerTenant
	}
	return "user"
}

func putSite(c *client, inst int64) result {
	return c.do("PUT", sitePath, map[string]any{"kind": "github", "installation": inst})
}

// siteFx is tenant B and the people of the fixture with the site's storage
// organisation on "storage-gh" set by the site administrator.
func siteFx(t *testing.T, a *acc) (*tenFx, string, int64) {
	t.Helper()
	f := ghTenFx(t, a)
	inst := siteInstall(t, a, "storage-gh")
	tg := targetOf(t, putSite(f.root, inst).want(t, 200, ""))
	if tg["state"] != "ok" {
		t.Fatalf("%v", tg)
	}
	return f, tg["id"].(string), inst
}

func mkAtSite(c *client, name string) result {
	return c.do("POST", "/api/spaces", map[string]any{"name": name, "storage": map[string]any{"mode": "site"}})
}

func siteSlug(t *testing.T, f *tenFx) string {
	t.Helper()
	var slug string
	if err := f.a.st.Q().QueryRow(t.Context(), `SELECT slug FROM tenants WHERE id = ?`, f.tenB).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	return slug
}

func TestTheSiteTargetIsSetCheckedAndRemovedBySiteAdministrators(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		inst := siteInstall(t, a, "storage-gh")
		// Nothing yet; only the site's administrators have the key.
		r := f.root.do("GET", sitePath, nil).want(t, 200, "")
		if r.body["target"] != nil || len(r.body["old"].([]any)) != 0 {
			t.Fatalf("%s", r.raw)
		}
		for _, c := range []*client{f.admB, f.memB, f.admA} {
			c.do("GET", sitePath, nil).want(t, 403, "forbidden")
			c.do("PUT", sitePath, map[string]any{"kind": "github", "installation": inst}).want(t, 403, "forbidden")
			c.do("DELETE", sitePath, nil).want(t, 403, "forbidden")
			c.do("POST", sitePath+"/check", nil).want(t, 403, "forbidden")
		}
		f.root.do("DELETE", sitePath, nil).want(t, 404, "not_found")
		f.root.do("POST", sitePath+"/check", nil).want(t, 404, "not_found")
		// Set: verified against GitHub; there is no prefix.
		if heldBy(t, a, inst) != "" {
			t.Fatal("the installation is held before the site took it")
		}
		tg := targetOf(t, putSite(f.root, inst).want(t, 200, ""))
		// Setting the target claimed the installation for the site, with the target.
		if heldBy(t, a, inst) != "tenant:"+store.DefaultTenantID {
			t.Fatalf("held by %q", heldBy(t, a, inst))
		}
		if tg["state"] != "ok" || tg["owner"] != "storage-gh" || tg["installation"] != float64(inst) || tg["app"] != "site" || tg["kind"] != "github" || tg["reason"] != "" ||
			tg["spaces"] != float64(0) || tg["inUse"] != true || tg["checkedAt"] == nil {
			t.Fatalf("%v", tg)
		}
		if _, has := tg["prefix"]; has {
			t.Fatalf("the site's target has a prefix: %v", tg)
		}
		id := tg["id"]
		// The same installation again changes nothing but its state.
		if g := targetOf(t, putSite(f.root, inst).want(t, 200, "")); g["id"] != id {
			t.Fatalf("%v", g)
		}
		// A check by hand, once a minute.
		if g := targetOf(t, f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")); g["state"] != "ok" {
			t.Fatalf("%v", g)
		}
		c := f.root.do("POST", sitePath+"/check", nil).want(t, 429, "rate_limited")
		if c.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// Bad requests.
		for _, b := range []map[string]any{
			{"kind": "gitlab", "installation": inst},
			{"kind": "github"},
			{"kind": "github", "installation": inst, "prefix": "n-"},
			{"kind": "github", "installation": inst, "app": "tenant"},
		} {
			f.root.do("PUT", sitePath, b).want(t, 400, "invalid")
		}
		// Every change is audited, for the site's administrators.
		a.auth.FlushAudit(t.Context())
		rows := f.root.audit(t, "site_storage_target_changed")
		if len(rows) < 3 || !strings.Contains(f.root.do("GET", "/api/admin/audit?kind=site_storage_target_changed", nil).raw, "storage-gh") {
			t.Fatalf("%v", rows)
		}
		if len(f.admB.audit(t, "site_storage_target_changed")) != 0 {
			t.Fatal("a tenant's administrators read the site's storage audit")
		}
		// Removed when no space is in it.
		f.root.do("DELETE", sitePath, nil).want(t, 204, "")
		if r := f.root.do("GET", sitePath, nil).want(t, 200, ""); r.body["target"] != nil {
			t.Fatalf("%s", r.raw)
		}
	})
}

// Another organisation's installation, a person's, and one that does not exist
// answer the same: it is not the site's.
func TestTheSiteTargetIsRefusedOnAnInstallationThatIsNotTheSites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		// A tenant's own installation on an organisation: held, so not the site's.
		own := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		// A person's own installation on their account.
		pers := a.addUser("pers", pw, "member")
		a.fake.AddUser("pers-gh")
		a.fake.AddRepo("pers-gh", "x", true)
		installGitHub(t, a, pers, "/api/account/github/install", map[string]any{}, "pers-gh", "pers-gh")
		var person int64
		if err := a.st.Q().QueryRow(t.Context(), `SELECT id FROM provider_installations WHERE owner_user IS NOT NULL LIMIT 1`).Scan(&person); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{own, person, 987654} {
			r := putSite(f.root, id).want(t, 400, "invalid")
			if r.body["reason"] != "not_site" {
				t.Fatalf("installation %d: %s", id, r.raw)
			}
		}
		if r := f.root.do("GET", sitePath, nil).want(t, 200, ""); r.body["target"] != nil {
			t.Fatalf("%s", r.raw)
		}
		// An installation on a person's account is not an organisation, as for a tenant's.
		a.fake.AddUser("lone")
		li := a.fake.Install("lone", "all")
		if r := putSite(f.root, li).want(t, 400, "invalid"); r.body["reason"] != "not_organization" {
			t.Fatalf("%s", r.raw)
		}
		if heldBy(t, a, li) != "" || heldBy(t, a, own) != "tenant:"+f.tenB {
			t.Fatal("a refused installation was claimed, or a tenant's changed hands")
		}
	})
}

func TestSiteModeIsAvailableWhileTheSiteTargetWorks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f := ghTenFx(t, a)
		// The layered storage.mode lists it like the others; with no target it is missing.
		m := modeOf(t, f.memB)
		if !strings.Contains(strings.Join(strs(m["allowed"]), ","), "site") || !strings.Contains(strings.Join(strs(m["missing"]), ","), "site") {
			t.Fatal(m)
		}
		mkAtSite(f.memB, "Alpha").want(t, 409, "no_site_storage")
		inst := siteInstall(t, a, "storage-gh")
		putSite(f.root, inst).want(t, 200, "")
		if m := modeOf(t, f.memB); strings.Contains(strings.Join(strs(m["missing"]), ","), "site") {
			t.Fatal(m)
		}
		mkAtSite(f.memB, "Alpha").want(t, 201, "")
		// The site may leave it out for a tenant: setting_restricted, whatever the target.
		putMode(t, f.root, "/api/admin/tenants/"+f.tenB+"/settings/storage.mode", map[string]any{"siteRule": map[string]any{"lower": map[string]any{"mode": "restrict", "options": []string{"server", "own", "tenant"}}}})
		mkAtSite(f.memB, "Beta").want(t, 409, "setting_restricted")
		mkAtSite(f.memA, "Gamma").want(t, 201, "") // tenant A has its rules as before
		// The target stops working (GitHub suspends the installation): it is missing again.
		a.fake.Suspend(inst, "someone")
		a.clock.Advance(2 * time.Minute)
		if g := targetOf(t, f.root.do("POST", sitePath+"/check", nil).want(t, 200, "")); g["state"] != "broken" || g["reason"] != "suspended" {
			t.Fatalf("%v", g)
		}
		if m := modeOf(t, f.memA); !strings.Contains(strings.Join(strs(m["missing"]), ","), "site") {
			t.Fatal(m)
		}
		mkAtSite(f.memA, "Delta").want(t, 409, "no_site_storage")
	})
}

func TestTheSiteTargetStaysWhileSpacesAreInItAndANewOneCanBeSet(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, first, _ := siteFx(t, a)
		mkAtSite(f.memB, "Alpha").want(t, 201, "")
		// In use: 409 with how many.
		r := f.root.do("DELETE", sitePath, nil).want(t, 409, "conflict")
		if r.body["spaces"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// A new target meanwhile; the old one is listed until no space is on it.
		inst2 := siteInstall(t, a, "second-gh")
		g := putSite(f.root, inst2).want(t, 200, "")
		cur, old := targetOf(t, g), g.body["old"].([]any)
		if cur["id"] == first || cur["owner"] != "second-gh" || len(old) != 1 || old[0].(map[string]any)["id"] != first || old[0].(map[string]any)["spaces"] != float64(1) || old[0].(map[string]any)["inUse"] != false {
			t.Fatalf("%s", g.raw)
		}
		// A space made now is at the new one; the first is left where it is.
		a.clock.Advance(time.Hour)
		mkAtSite(f.memB, "Beta").want(t, 201, "")
		if a.fake.RepoByName("second-gh/"+siteSlug(t, f)+"-beta") == nil || a.fake.RepoByName("storage-gh/"+siteSlug(t, f)+"-alpha") == nil {
			t.Fatal("the repositories are not where the targets say")
		}
		// The new one is held while a space is on it, too.
		f.root.do("DELETE", sitePath, nil).want(t, 409, "conflict")
	})
}
