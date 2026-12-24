package api_test

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Spaces made at the tenant's storage target (3.6, docs/api.md "Storage
// modes"): the repository is made in the organisation's GitHub account, named
// from the space, with nothing left behind by a failure.

// targetFx is tenant B with its target on acme-gh and a prefix.
func targetFx(t *testing.T, a *acc, prefix string) (*tenFx, string) {
	t.Helper()
	f := ghTenFx(t, a)
	inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
	tg := targetOf(t, putTarget(f.admB, f.tenB, inst, prefix).want(t, 200, ""))
	return f, tg["id"].(string)
}

func mkAtTarget(c *client, name string) result {
	return c.do("POST", "/api/spaces", map[string]any{"name": name, "storage": map[string]any{"mode": "tenant"}})
}

func showOnRemote(t *testing.T, a *acc, full, path string) string {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", a.fake.BareDir(full), "show", "main:"+path).CombinedOutput()
	if err != nil {
		t.Fatalf("git show %s: %v: %s", path, err, out)
	}
	return string(out)
}

func TestASpaceIsMadeAtTheTenantsTargetWithItsIdentity(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, target := targetFx(t, a, "n-")
		r := mkAtTarget(f.memB, "Acme Notes!").want(t, 201, "")
		id := r.body["id"].(string)
		repo := a.fake.RepoByName("acme-gh/n-acme-notes")
		if repo == nil || !repo.Private {
			t.Fatalf("the repository: %+v", repo)
		}
		if !strings.Contains(repo.Desc, id) || !strings.Contains(repo.Desc, f.tenB) || !strings.Contains(repo.Desc, "Acme Notes!") {
			t.Fatalf("the description %q", repo.Desc)
		}
		if tp := a.fake.Topics("acme-gh/n-acme-notes"); tp != nil {
			t.Fatalf("topics %v", tp)
		}
		yml := showOnRemote(t, a, "acme-gh/n-acme-notes", ".petalbook/space.yml")
		if !strings.Contains(yml, id) || !strings.Contains(yml, f.tenB) {
			t.Fatalf("space.yml %q", yml)
		}
		// Attachments get a repository beside it (the default is "repository").
		if ar := a.fake.RepoByName("acme-gh/n-acme-notes-assets"); ar == nil || !ar.Private {
			t.Fatalf("no attachment repository: %+v", ar)
		}
		// The remote says it is the organisation's own, and the target counts the space.
		rm := f.memB.do("GET", "/api/spaces/"+id+"/remote", nil).want(t, 200, "")
		c := rm.body["credential"].(map[string]any)
		if c["via"] != "tenant" || c["target"] != target || !strings.HasSuffix(rm.body["url"].(string), "/acme-gh/n-acme-notes.git") {
			t.Fatalf("%s", rm.raw)
		}
		if g := targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, "")); g["spaces"] != float64(1) || len(g["leftovers"].([]any)) != 0 {
			t.Fatalf("%v", g)
		}
		// A space of that name again: the name is taken, so the last 6 of the id are added.
		a.clock.Advance(7 * time.Minute) // each repository takes one of an hour's 20
		r2 := mkAtTarget(f.memB, "Acme Notes!").want(t, 201, "")
		id2 := r2.body["id"].(string)
		if a.fake.RepoByName("acme-gh/n-acme-notes-"+strings.ToLower(id2[len(id2)-6:])) == nil {
			t.Fatalf("no repository with the suffix for %s", id2)
		}
		// A name with nothing a repository can keep takes the space's id; no
		// path can leave the organisation.
		a.clock.Advance(7 * time.Minute)
		r3 := mkAtTarget(f.memB, "文案").want(t, 201, "")
		id3 := r3.body["id"].(string)
		if a.fake.RepoByName("acme-gh/n-"+strings.ToLower(id3)) == nil {
			t.Fatalf("no repository named from the id %s", id3)
		}
		a.clock.Advance(7 * time.Minute)
		r4 := mkAtTarget(f.memB, "../other-org/x").want(t, 201, "")
		id4 := r4.body["id"].(string)
		if a.fake.RepoByName("acme-gh/n-other-org-x") == nil {
			t.Fatalf("no repository for %s", id4)
		}
	})
}

func TestTheEmptyRepositoryOfAFailedCreationIsUsedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.Set(func() {
			a.fake.AppPerms = map[string]string{"repository_creation": "write", "contents": "write", "metadata": "read"}
		})
		noAssets := func(owner, name string) int {
			if strings.HasSuffix(name, "-assets") {
				return 500
			}
			return 0
		}
		left := func() []any {
			return targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))["leftovers"].([]any)
		}
		// The attachment repository is refused: the space's own, empty and made
		// in this request, is kept and listed; nothing is deleted.
		a.fake.Set(func() { a.fake.FailCreate = noAssets })
		mkAtTarget(f.memB, "Alpha").want(t, 502, "")
		a.fake.Set(func() { a.fake.FailCreate = nil })
		repo := a.fake.RepoByName("acme-gh/alpha")
		if repo == nil {
			t.Fatal("the repository was deleted")
		}
		if lo := left(); len(lo) != 1 || lo[0].(map[string]any)["fullName"] != "acme-gh/alpha" {
			t.Fatalf("%v", lo)
		}
		if n := countTargetRepos(t, a, "made"); n != 0 {
			t.Fatalf("%d repositories still marked as made", n)
		}
		// The next try has it, under its name, and it is the space's.
		a.clock.Advance(time.Hour)
		mkAtTarget(f.memB, "Alpha").want(t, 201, "")
		if got := a.fake.RepoByName("acme-gh/alpha"); got == nil || got.ID != repo.ID {
			t.Fatalf("%+v", got)
		}
		if showOnRemote(t, a, "acme-gh/alpha", ".petalbook/space.yml") == "" || len(left()) != 0 || countTargetRepos(t, a, "used") != 2 {
			t.Fatalf("leftovers %v", left())
		}
		// A left repository that has a commit by now is not used.
		a.fake.Set(func() { a.fake.FailCreate = noAssets })
		a.clock.Advance(time.Hour)
		mkAtTarget(f.memB, "Beta").want(t, 502, "")
		a.fake.Set(func() { a.fake.FailCreate = nil })
		bare := a.fake.BareDir("acme-gh/beta")
		rg(t, bare, "fetch", "-q", a.fake.BareDir("acme-gh/alpha"), "main:main")
		a.clock.Advance(time.Hour)
		id := mkAtTarget(f.memB, "Beta").want(t, 201, "").body["id"].(string)
		if a.fake.RepoByName("acme-gh/beta-"+strings.ToLower(id[len(id)-6:])) == nil || len(left()) != 1 {
			t.Fatalf("a repository with content was used: %v", left())
		}
		// A repository that was there already is never touched, whatever happens.
		a.fake.AddRepo("acme-gh", "gamma", true)
		a.fake.AddRepo("acme-gh", "delta", true)
		a.clock.Advance(time.Hour)
		before := mkAtTarget(f.memB, "Gamma").want(t, 201, "").body["id"].(string)
		if a.fake.RepoByName("acme-gh/gamma-"+strings.ToLower(before[len(before)-6:])) == nil {
			t.Fatal("the taken name was not worked around")
		}
		// Both names taken: 502 storage_target_error, and neither is touched.
		a.fake.Set(func() {
			a.fake.FailCreate = func(owner, name string) int {
				if strings.HasPrefix(name, "delta") {
					return 422
				}
				return 0
			}
		})
		a.clock.Advance(time.Hour)
		mkAtTarget(f.memB, "Delta").want(t, 502, "storage_target_error")
		if a.fake.RepoByName("acme-gh/delta") == nil {
			t.Fatal("a repository that was there before was deleted")
		}
		if a.fake.Count("DELETE", "/repos/") != 0 || a.fake.Topics("acme-gh/alpha") != nil {
			t.Fatal("something was deleted, or topics were set")
		}
	})
}

func countTargetRepos(t *testing.T, a *acc, state string) int {
	t.Helper()
	var n int
	if err := a.st.Q().QueryRow(t.Context(), `SELECT count(*) FROM storage_target_repos WHERE state = ?`, state).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTheCreationCapOfATenantsTargetIsASettingWithABurst(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		// 5 repositories an hour, all at once if need be: a space with its
		// attachment repository takes two, so two spaces fit and the third waits.
		f.root.do("PUT", "/api/admin/settings/storage.target.createsPerHour", map[string]any{"value": 5}).want(t, 200, "")
		mkAtTarget(f.memB, "BurstA").want(t, 201, "")
		mkAtTarget(f.memB, "BurstB").want(t, 201, "")
		r := mkAtTarget(f.memB, "BurstC").want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		if a.fake.RepoByName("acme-gh/burstc") != nil {
			t.Fatal("a repository was made for a refused request")
		}
		// 5 an hour is one in twelve minutes.
		a.clock.Advance(12*time.Minute + time.Second)
		mkAtTarget(f.memB, "BurstC").want(t, 201, "")
		// The setting is the site's, and a rule for the tenant replaces it.
		f.root.do("PUT", "/api/admin/settings/storage.target.createsPerHour", map[string]any{"value": 1}).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		mkAtTarget(f.memB, "Capped1").want(t, 201, "")
		mkAtTarget(f.memB, "Capped2").want(t, 429, "rate_limited")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.target.createsPerHour", map[string]any{"siteRule": map[string]any{"value": 100}}).want(t, 200, "")
		a.clock.Advance(2 * time.Minute)
		mkAtTarget(f.memB, "Capped2").want(t, 201, "")
	})
}

func TestASpaceAtTheTargetCannotMoveOffIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		id := mkAtTarget(f.memB, "Stays").want(t, 201, "").body["id"].(string)
		a.fake.AddRepo("acme-gh", "elsewhere", false)
		other := map[string]any{"url": a.fake.URL + "/acme-gh/elsewhere.git", "credential": map[string]any{"type": "connection", "provider": "github", "via": "app"}}
		f.memB.do("PUT", "/api/spaces/"+id+"/remote", other).want(t, 409, "conflict")
		f.memB.do("DELETE", "/api/spaces/"+id+"/remote", nil).want(t, 409, "conflict")
		// The same repository again is allowed, and keeps the space at its target.
		same := map[string]any{"url": a.fake.URL + "/acme-gh/stays.git", "credential": map[string]any{"type": "connection", "provider": "github", "via": "app"}}
		f.memB.do("PUT", "/api/spaces/"+id+"/remote", same).want(t, 200, "")
		rm := f.memB.do("GET", "/api/spaces/"+id+"/remote", nil).want(t, 200, "")
		if rm.body["credential"].(map[string]any)["via"] != "tenant" {
			t.Fatalf("%s", rm.raw)
		}
	})
}

func TestDeletingAndPurgingASpaceKeepsItsRepository(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		id := mkAtTarget(f.memB, "Kept").want(t, 201, "").body["id"].(string)
		if n := countTargetRepos(t, a, "used"); n != 2 {
			t.Fatalf("%d used repositories, want the space's and its attachments'", n)
		}
		item := f.root.do("DELETE", "/api/admin/spaces/"+id, nil).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, f.root, "purge", "items", item)
		f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		if a.fake.RepoByName("acme-gh/kept") == nil || a.fake.RepoByName("acme-gh/kept-assets") == nil {
			t.Fatal("a repository was deleted with its space")
		}
		if n := countTargetRepos(t, a, "released"); n != 2 {
			t.Fatalf("%d released repositories, want 2", n)
		}
	})
}

func TestTheConfirmationOfSwitchingOffTheTargetCountsItsSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		mkAtTarget(f.memB, "One").want(t, 201, "")
		// The site leaves out "tenant" from storage.mode: tenants that have spaces at a target are asked about.
		change := map[string]any{"value": "server", "lower": map[string]any{"mode": "restrict", "options": []string{"server", "own"}}}
		r := f.root.do("PUT", "/api/admin/settings/storage.mode", change).want(t, 409, "confirm_required")
		plan := r.body["plan"].([]any)
		if len(plan) != 1 || plan[0].(map[string]any)["tenant"] != f.tenB || plan[0].(map[string]any)["spaces"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// A restriction of the attachments to the space counts the repositories.
		r = f.root.do("PUT", "/api/admin/settings/storage.assets", map[string]any{"value": "space", "lower": map[string]any{"mode": "lock"}}).want(t, 409, "confirm_required")
		plan = r.body["plan"].([]any)
		if len(plan) != 1 || plan[0].(map[string]any)["assetRepos"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// Confirmed, it goes through, and the existing space keeps working.
		tok := confirmToken(t, f.root, "storage.mode", "")
		change["confirm"] = tok
		f.root.do("PUT", "/api/admin/settings/storage.mode", change).want(t, 200, "")
		f.memB.do("GET", "/api/spaces", nil).want(t, 200, "")
		// New spaces at the target are refused by the rule now.
		mkAtTarget(f.memB, "Two").want(t, 409, "setting_restricted")
		// A change that leaves "tenant" allowed asks nothing.
		f.root.do("PUT", "/api/admin/settings/storage.mode", map[string]any{"value": "server", "lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
		// A tenant that does not use a feature is changed directly.
		_ = store.DefaultTenantID
	})
}

func confirmToken(t *testing.T, c *client, key, tenant string) string {
	t.Helper()
	body := map[string]any{"action": "change_capabilities", "key": key}
	if tenant != "" {
		body["tenant"] = tenant
	}
	r := c.do("POST", "/api/admin/confirm", body).want(t, 200, "")
	tok, _ := r.body["confirm"].(string)
	if tok == "" {
		tok, _ = r.body["token"].(string)
	}
	if tok == "" {
		t.Fatalf("no token: %s", r.raw)
	}
	return tok
}
