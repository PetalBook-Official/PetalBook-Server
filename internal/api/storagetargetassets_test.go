package api_test

import (
	"testing"
	"time"
)

// The probe of the review: a member of a space made at the target removes its
// attachment repository and connects another, so the attachments sync off the
// target. The attachment repository follows its space's rules.
func TestTheAttachmentRepositoryOfASpaceAtTheTargetStaysAtIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, target := targetFx(t, a, "")
		id := mkAtTarget(f.memB, "Keep").want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + id + "/remote/assets"
		a.fake.AddRepo("acme-gh", "other-assets", false)
		app := map[string]any{"type": "connection", "provider": "github", "via": "app"}
		f.memB.do("DELETE", base, nil).want(t, 409, "conflict")
		f.memB.do("PUT", base, map[string]any{"url": a.fake.URL + "/acme-gh/other-assets.git", "credential": app}).want(t, 409, "conflict")
		f.memB.do("PUT", base, map[string]any{"url": a.fake.URL + "/acme-gh/keep-assets.git", "credential": map[string]any{"type": "token", "token": "x"}}).want(t, 409, "conflict")
		f.memB.do("PUT", base, map[string]any{"url": a.fake.URL + "/acme-gh/keep-assets.git", "credential": map[string]any{"type": "connection", "provider": "github", "via": "user"}}).want(t, 403, "owner_not_allowed")
		f.memB.do("PUT", base, map[string]any{"sync": map[string]any{"provider": "github", "owner": "acme-gh", "name": "made-now", "create": true}}).want(t, 409, "conflict")
		if a.fake.RepoByName("acme-gh/made-now") != nil {
			t.Fatal("a repository was made for a refused request")
		}
		// The same repository again is fine, and it is still at the target.
		f.memB.do("PUT", base, map[string]any{"url": a.fake.URL + "/acme-gh/keep-assets.git", "credential": app}).want(t, 200, "")
		var tg string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT target_id FROM remotes WHERE space_id = ? AND role = 'assets'`, id).Scan(&tg); err != nil || tg != target {
			t.Fatalf("the attachment repository is at target %q (%v), want %q", tg, err, target)
		}

		// A space made without one may add one on the same target only.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.assets", map[string]any{"value": "space"}).want(t, 200, "")
		a.clock.Advance(time.Hour)
		id2 := mkAtTarget(f.memB, "Plain").want(t, 201, "").body["id"].(string)
		if a.fake.RepoByName("acme-gh/plain-assets") != nil {
			t.Fatal("an attachment repository was made against the tenant's own default")
		}
		base2 := "/api/spaces/" + id2 + "/remote/assets"
		a.fake.AddRepo("acme-gh", "plain-extra", false)
		f.memB.do("PUT", base2, map[string]any{"url": a.fake.URL + "/acme-gh/plain-extra.git", "credential": map[string]any{"type": "token", "token": "x"}}).want(t, 409, "conflict")
		f.memB.do("PUT", base2, map[string]any{"url": a.fake.URL + "/acme-gh/plain-extra.git", "credential": app}).want(t, 200, "")
		if err := a.st.Q().QueryRow(t.Context(), `SELECT target_id FROM remotes WHERE space_id = ? AND role = 'assets'`, id2).Scan(&tg); err != nil || tg != target {
			t.Fatalf("the added attachment repository is at target %q (%v), want %q", tg, err, target)
		}
		f.memB.do("DELETE", base2, nil).want(t, 409, "conflict")
	})
}
