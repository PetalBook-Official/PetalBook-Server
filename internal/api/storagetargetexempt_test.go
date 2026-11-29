package api_test

import "testing"

// A tenant that stores at a target of its own is not held to the site's value of
// storage.assets (storage.assets.ownStorageExempt), and is again when it has none.
func TestATenantWithATargetIsExemptFromTheSitesAttachmentRule(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		f.root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "space", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		get := func() map[string]any {
			return settingOf(t, f.memB.do("GET", "/api/settings", nil).want(t, 200, ""), "storage.assets")
		}
		if s := get(); s["effective"] != "repository" || s["locked"] != false {
			t.Fatalf("with a target: %v", s)
		}
		// A space made now has its attachment repository, whatever the site's lock says.
		mkAtTarget(f.memB, "Own").want(t, 201, "")
		if a.fake.RepoByName("acme-gh/own-assets") == nil {
			t.Fatal("no attachment repository for a tenant that stores at its target")
		}
		// Without a target the site's lock holds again.
		f.root.do("DELETE", "/api/admin/tenants/"+f.tenB+"/settings/storage.assets", nil)
		a.st.Q().Exec(t.Context(), `UPDATE remotes SET target_id = ''`)
		f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 204, "")
		if s := get(); s["effective"] != "space" || s["locked"] != true {
			t.Fatalf("without a target: %v", s)
		}
	})
}

// A rule written for one tenant that takes "tenant" away from its storage.mode is
// confirmed too, and the tenant's own administrators write their own layer freely.
func TestARuleForOneTenantThatEndsItsTargetSpacesIsConfirmed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		mkAtTarget(f.memB, "One").want(t, 201, "")
		path := "/api/admin/tenants/" + f.tenB + "/settings/storage.mode"
		rule := map[string]any{"siteRule": map[string]any{"value": "server", "lower": map[string]any{"mode": "restrict", "options": []string{"server", "own"}}}}
		r := f.root.do("PUT", path, rule).want(t, 409, "confirm_required")
		if p := r.body["plan"].([]any); len(p) != 1 || p[0].(map[string]any)["spaces"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		rule["confirm"] = confirmToken(t, f.root, "storage.mode", f.tenB)
		f.root.do("PUT", path, rule).want(t, 200, "")
		// A change that leaves "tenant" in asks nothing, and so does one of a tenant that has no spaces at a target.
		f.root.do("PUT", "/api/admin/settings/storage.mode", map[string]any{"value": "server", "lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
	})
}
