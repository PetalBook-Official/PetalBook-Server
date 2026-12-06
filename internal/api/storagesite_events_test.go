package api_test

import (
	"testing"
)

// GitHub's events about the site's installation move its target like a
// tenant's: suspended, it is broken (and "site" is missing among the modes);
// unsuspended, it is checked again and works.
func TestGitHubSuspendingTheSitesInstallationBreaksItsTarget(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, inst := siteFx(t, a)
		deliver := func() {
			for _, e := range a.fake.Events() {
				deliverGitHub(t, a, e).want(t, 204, "")
			}
		}
		a.fake.Suspend(inst, "someone")
		deliver()
		if g := targetOf(t, f.root.do("GET", sitePath, nil).want(t, 200, "")); g["state"] != "broken" || g["reason"] != "suspended" {
			t.Fatalf("%v", g)
		}
		mkAtSite(f.memB, "Alpha").want(t, 409, "no_site_storage")
		a.fake.Unsuspend(inst, "someone")
		deliver()
		if g := targetOf(t, f.root.do("GET", sitePath, nil).want(t, 200, "")); g["state"] != "ok" || g["reason"] != "" {
			t.Fatalf("%v", g)
		}
		mkAtSite(f.memB, "Alpha").want(t, 201, "")
		// Both are in the site's audit, with no person.
		a.auth.FlushAudit(t.Context())
		n := 0
		for _, r := range f.root.audit(t, "site_storage_target_changed") {
			if d, _ := r["detail"].(map[string]any); d["by"] == "github" {
				n++
			}
		}
		if n != 2 {
			t.Fatalf("%d rows of GitHub's doing", n)
		}
	})
}
