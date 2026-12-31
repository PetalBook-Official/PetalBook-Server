package api_test

import (
	"testing"

	"petalbook.app/server/internal/forge/forgetest"
)

// PUT /api/admin/storage/rules writes several of the site's storage rules at
// once: the end state is checked, and all or nothing is written.
func TestTheStorageRulesAreWrittenTogether(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, forge *forgetest.Fake) {
		root, _, _ := fgSetupOrg(t, a, kind, forge, true)
		const path = "/api/admin/storage/rules"
		site := func(key string) any {
			return settingOf(t, root.do("GET", "/api/admin/settings", nil).want(t, 200, ""), key)["site"].(map[string]any)["value"]
		}
		written := func() int {
			a.auth.FlushAudit(ctxBG)
			return len(root.do("GET", "/api/admin/audit?kind=setting_changed", nil).want(t, 200, "").body["items"].([]any))
		}
		before := written()
		root.do("PUT", path, map[string]any{"assets": map[string]any{"colour": 1}}).want(t, 400, "invalid")
		root.do("PUT", path, map[string]any{"assets": map[string]any{"scope": "sometimes"}}).want(t, 400, "invalid")

		// Refused as a whole: no bucket for attachments kept apart at off.
		r := root.do("PUT", path, map[string]any{"remotes": map[string]any{"scope": "new", "graceDays": 7}, "assets": map[string]any{"separate": true, "scope": "off"}}).want(t, 409, "conflict")
		if cur, _ := r.body["current"].(map[string]any); cur["setting"] != "storage.bucket" {
			t.Fatalf("%s", r.raw)
		}
		if site("storage.remotes.scope") != "suggest" || site("storage.assets.separate") != false || site("storage.remotes.graceDays") != float64(30) {
			t.Fatalf("something was written: %v %v", site("storage.remotes.scope"), site("storage.assets.separate"))
		}

		// The preview says what the write would refuse for attachments: no bucket,
		// then storage.assets locked to the bucket.
		refused := func(query string) any {
			return root.do("GET", "/api/admin/storage?"+query, nil).want(t, 200, "").body["preview"].(map[string]any)["refused"]
		}
		if got := refused("level=new&assetsSeparate=true&assetsLevel=off"); got != "conflict" {
			t.Fatalf("the preview without a bucket: %v", got)
		}
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "space", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if got := refused("level=off&assetsSeparate=true&assetsLevel=new"); got != "conflict" {
			t.Fatalf("the preview with storage.assets locked: %v", got)
		}
		root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "space", "lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
		before = written()

		// The preview takes the values as the write would: `separate` turned on
		// brings the notes' level along.
		pv := root.do("GET", "/api/admin/storage?level=new&graceDays=7&assetsSeparate=true", nil).want(t, 200, "").body["preview"].(map[string]any)
		if _, ok := pv["assets"]; !ok {
			t.Fatalf("the attachments of the preview: %v", pv)
		}
		// Turning `separate` on takes the notes' values along, but what is given holds.
		r = root.do("PUT", path, map[string]any{"remotes": map[string]any{"scope": "new", "graceDays": 7}, "assets": map[string]any{"separate": true, "graceDays": 40}}).want(t, 200, "")
		if _, ok := r.body["remotes"]; !ok {
			t.Fatalf("not the body of GET /api/admin/storage: %s", r.raw)
		}
		for key, want := range map[string]any{"storage.remotes.scope": "new", "storage.remotes.graceDays": float64(7),
			"storage.assets.separate": true, "storage.assets.scope": "new", "storage.assets.graceDays": float64(40)} {
			if got := site(key); got != want {
				t.Errorf("%s: %v, want %v", key, got, want)
			}
		}
		if n := written() - before; n != 5 {
			t.Fatalf("%d rows in the audit log", n)
		}
		// The same again changes nothing.
		root.do("PUT", path, map[string]any{"remotes": map[string]any{"scope": "new"}}).want(t, 200, "")
		if n := written() - before; n != 5 {
			t.Fatalf("%d rows", n)
		}
	})
}
