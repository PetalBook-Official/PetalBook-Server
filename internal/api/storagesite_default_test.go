package api_test

import (
	"strings"
	"testing"
	"time"
)

// The site may make "site" the default of every tenant, or force it: a space
// made with no mode lands in the organisation, and the others are refused.
func TestTheSiteMayMakeSiteModeTheDefaultOrForceIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		slug := siteSlug(t, f)
		putMode(t, f.root, "/api/admin/settings/storage.mode", map[string]any{"value": "site"})
		if m := modeOf(t, f.memB); m["effective"] != "site" || m["locked"] != false {
			t.Fatal(m)
		}
		f.memB.do("POST", "/api/spaces", map[string]any{"name": "Default"}).want(t, 201, "")
		if !repoNamed(a, "storage-gh", slug+"-default") {
			t.Fatal("a space made with no mode is not in the site's organization")
		}
		putMode(t, f.root, "/api/admin/settings/storage.mode", map[string]any{"value": "site", "lower": map[string]any{"mode": "lock"}})
		if m := modeOf(t, f.memB); m["effective"] != "site" || m["locked"] != true || strings.Join(strs(m["allowed"]), ",") != "site" {
			t.Fatal(m)
		}
		a.clock.Advance(time.Hour)
		f.memB.do("POST", "/api/spaces", map[string]any{"name": "Elsewhere", "storage": map[string]any{"mode": "server"}}).want(t, 409, "setting_restricted")
		mkAtSite(f.memB, "Forced").want(t, 201, "")
	})
}
