package api_test

import (
	"testing"
	"time"
)

// A repository is one space's remote: no other space, in either role, through
// any credential, may take it, so attachments and content of one space are
// never read or written through another's.
func TestARepositoryAnotherSpaceUsesCannotBeConnected(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		app := map[string]any{"type": "connection", "provider": "github", "via": "app"}
		put := func(id, path, repo string) result {
			return f.memB.do("PUT", "/api/spaces/"+id+path, map[string]any{"url": a.fake.URL + "/acme-gh/" + repo + ".git", "credential": app})
		}
		alpha := mkAtTarget(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		// Tenant B keeps attachments in the space from here on, so Beta has no repository of them.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.assets", map[string]any{"value": "space"}).want(t, 200, "")
		a.clock.Advance(time.Hour)
		beta := mkAtTarget(f.memB, "Beta").want(t, 201, "").body["id"].(string)
		a.clock.Advance(time.Hour)
		gamma := mkAtTarget(f.memB, "Gamma").want(t, 201, "").body["id"].(string)
		// Beta takes Alpha's attachments, Gamma Alpha's content.
		put(beta, "/remote/assets", "alpha-assets").want(t, 409, "repo_in_use")
		put(gamma, "/remote/assets", "alpha").want(t, 409, "repo_in_use")
		// A space's attachments are not its own content either.
		put(beta, "/remote/assets", "beta").want(t, 409, "repo_in_use")
		// A local space cannot attach to Alpha's repository through the App.
		local := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Local", "storage": map[string]any{"mode": "server"}}).want(t, 201, "").body["id"].(string)
		put(local, "/remote", "alpha").want(t, 409, "repo_in_use")
		// Neither can a new space with a repository that is there.
		f.memB.do("POST", "/api/spaces", map[string]any{"name": "Fourth", "storage": ghSync(map[string]any{"owner": "acme-gh", "name": "alpha", "create": false})}).want(t, 409, "repo_in_use")
		// A repository nobody uses is fine, and so is a space's own again.
		a.fake.AddRepo("acme-gh", "free-assets", false)
		put(beta, "/remote/assets", "free-assets").want(t, 200, "")
		put(beta, "/remote/assets", "free-assets").want(t, 200, "")
		put(alpha, "/remote/assets", "alpha-assets").want(t, 200, "")
		put(alpha, "/remote", "alpha").want(t, 200, "")
		// A purged space's repository is kept, and is still not free for another space.
		item := f.root.do("DELETE", "/api/admin/spaces/"+gamma, nil).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, f.root, "purge", "items", item)
		f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		put(local, "/remote", "gamma").want(t, 409, "repo_in_use")
	})
}
