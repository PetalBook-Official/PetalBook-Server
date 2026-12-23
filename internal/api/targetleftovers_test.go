package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/store"
)

// What failed tries leave at a storage target: who may use it again, what is
// deleted, and what is listed for how long.

func creationOnly() map[string]string {
	return map[string]string{"repository_creation": "write", "contents": "write", "metadata": "read"}
}

// noAssets is a GitHub that makes no attachment repository, so a space fails
// after its own repository was made.
func noAssets(_, name string) int {
	if strings.HasSuffix(name, "-assets") {
		return 500
	}
	return 0
}

func leftAt(t *testing.T, f *tenFx) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, l := range targetOf(t, f.admB.do("GET", tpath(f.tenB), nil).want(t, 200, ""))["leftovers"].([]any) {
		m := l.(map[string]any)
		out[m["fullName"].(string)] = m
	}
	return out
}

// A move may fill a repository for longer than the sweep waits. Nobody else
// gets it meanwhile, not even the same person with a space of the same name.
func TestARepositoryAMoveIsFillingIsNotGivenAway(t *testing.T) {
	t.Parallel()
	p := &moveProbe{}
	eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		inst := connectOrg(t, a, f, "adm-b-gh", "acme-gh")
		putTarget(f.admB, f.tenB, inst, "").want(t, 200, "")
		sid := mkAtSite(f.memB, "Notes").want(t, 201, "").body["id"].(string)
		pg := addPage(t, f.memB, sid, "Mine", "first\n")
		f.memB.upload("/api/spaces/"+sid, pg, "mine.png", pngBytes).want(t, 201, "")
		waitRemoteFiles(t, a, "storage-gh/"+siteSlug(t, f)+"-notes-assets", ".png")
		var others []string
		p.at("created", func(ctx context.Context, _ string) error {
			if others != nil {
				return nil
			}
			a.clock.Advance(11 * time.Minute)
			if n, err := a.mgr.SweepTargetRepos(ctx); err != nil || n != 0 {
				t.Errorf("the sweep took %d of a move's repositories: %v", n, err)
			}
			// Even if they were listed as left by something else.
			if _, err := a.st.Q().Exec(ctx, `UPDATE storage_target_repos SET state = 'left' WHERE state = 'made'`); err != nil {
				t.Error(err)
			}
			for _, c := range []*client{f.memB, f.admB} {
				r := mkAtTarget(c, "Notes")
				if r.code != 201 {
					t.Errorf("the other space: %d", r.code)
					continue
				}
				others = append(others, r.body["id"].(string))
				a.clock.Advance(time.Hour)
			}
			return nil
		})
		j := moved(t, f.memB, f.admB, sid, "tenant")
		if j["state"] != "done" || len(others) != 2 {
			t.Fatalf("the move: %v, %v; others %v", j["state"], j["error"], others)
		}
		for _, o := range others {
			if n := f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + o + `' AND (url LIKE '%/acme-gh/notes.git' OR url LIKE '%/acme-gh/notes-assets.git')`); n != 0 {
				t.Fatal("another space follows the repository of the move")
			}
		}
		if n := f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + sid + `' AND (url LIKE '%/acme-gh/notes.git' OR url LIKE '%/acme-gh/notes-assets.git')`); n != 2 {
			t.Fatalf("the moved space follows %d of its repositories", n)
		}
	})
}

// A leftover is for the next try of the same person, in the same tenant, for a
// space of the same name: its description says that name for good.
func TestALeftoverIsOnlyForTheSamePersonAndName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.AppPerms = creationOnly()
		a.fake.FailCreate = noAssets
		mkAtTarget(f.memB, "裁员 2026").want(t, 502, "")
		a.fake.FailCreate = nil
		first := a.fake.RepoByName("acme-gh/2026")
		if l := leftAt(t, f)["acme-gh/2026"]; l == nil || l["byHand"] != false {
			t.Fatalf("%v", leftAt(t, f))
		}
		// Another person with the same name, and the same person with another.
		for _, x := range []struct {
			c    *client
			name string
		}{{f.admB, "裁员 2026"}, {f.memB, "菜谱 2026"}} {
			a.clock.Advance(time.Hour)
			id := mkAtTarget(x.c, x.name).want(t, 201, "").body["id"].(string)
			if n := f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + id + `' AND url LIKE '%/acme-gh/2026.git'`); n != 0 {
				t.Fatalf("%s got the leftover of another try", x.name)
			}
		}
		a.clock.Advance(time.Hour)
		id := mkAtTarget(f.memB, "裁员 2026").want(t, 201, "").body["id"].(string)
		if n := f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + id + `' AND url LIKE '%/acme-gh/2026.git'`); n != 1 || a.fake.RepoByName("acme-gh/2026").ID != first.ID {
			t.Fatal("the same try again did not use its leftover")
		}
	})
}

// At the site's target two tenants' names can fold to the same repository name,
// and a person can be in both: a leftover is for a try in the same tenant.
func TestALeftoverOfOneTenantIsNotUsedByAnother(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _, _ := siteFx(t, a)
		a.fake.AppPerms = creationOnly()
		full := "storage-gh/" + siteSlug(t, f) + "-layoffs"
		a.fake.FailCreate = noAssets
		mkAtSite(f.memB, "Layoffs").want(t, 502, "")
		a.fake.FailCreate = nil
		left := f.root.do("GET", sitePath, nil).want(t, 200, "").body["target"].(map[string]any)["leftovers"].([]any)
		if len(left) != 1 || left[0].(map[string]any)["fullName"] != full {
			t.Fatalf("the site's administrator is told %v", left)
		}
		exec1(t, a, `UPDATE storage_target_repos SET tenant_id = ? WHERE state = 'left'`, f.tenA)
		follows := func() int {
			a.clock.Advance(time.Hour)
			id := mkAtSite(f.memB, "Layoffs").want(t, 201, "").body["id"].(string)
			return f.countOf(`SELECT COUNT(*) FROM remotes WHERE space_id = '` + id + `' AND url LIKE '%/` + full + `.git'`)
		}
		if follows() != 0 || f.countOf(`SELECT COUNT(*) FROM storage_target_repos WHERE state = 'left' AND tenant_id = '`+f.tenA+`'`) != 1 {
			t.Fatal("a space took another tenant's leftover")
		}
		exec1(t, a, `UPDATE storage_target_repos SET tenant_id = ? WHERE state = 'left'`, f.tenB)
		if follows() != 1 {
			t.Fatal("nothing but the tenant kept it from being used")
		}
	})
}

// With Administration nothing empty is left behind, whatever its name.
func TestAnEmptyRepositoryIsDeletedWhereTheInstallationMay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.FailCreate = noAssets
		for _, name := range []string{"Alpha", "文案"} {
			a.clock.Advance(time.Hour)
			mkAtTarget(f.memB, name).want(t, 502, "")
		}
		if n := f.countOf(`SELECT COUNT(*) FROM storage_target_repos`); n != 0 || a.fake.RepoByName("acme-gh/alpha") != nil || a.fake.Count("DELETE", "/repos/acme-gh/") != 2 {
			t.Fatalf("%d records, %d deletions", n, a.fake.Count("DELETE", "/repos/acme-gh/"))
		}
	})
}

// Without it, one that no try can use is marked so, and its entry goes when
// somebody has deleted it: at the administrator's check, or by the slow look.
func TestALeftoverNobodyCanUseIsListedUntilItIsGone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		a.fake.AppPerms = creationOnly()
		a.fake.FailCreate = noAssets
		for _, name := range []string{"文案", "文案", "Alpha"} {
			a.clock.Advance(time.Hour)
			mkAtTarget(f.memB, name).want(t, 502, "")
		}
		var hand []string
		for full, l := range leftAt(t, f) {
			if l["byHand"] == true {
				hand = append(hand, full)
			}
		}
		if len(hand) != 2 || leftAt(t, f)["acme-gh/alpha"]["byHand"] != false {
			t.Fatalf("%v", leftAt(t, f))
		}
		gone := func(full string) {
			a.fake.DeleteRepo(full)
		}
		gone(hand[0])
		f.admB.do("POST", tpath(f.tenB)+"/check", nil).want(t, 200, "")
		if l := leftAt(t, f); l[hand[0]] != nil || len(l) != 2 {
			t.Fatalf("after the check: %v", l)
		}
		gone(hand[1])
		a.clock.Advance(time.Hour)
		if err := a.mgr.LookAtLeftovers(t.Context()); err != nil || len(leftAt(t, f)) != 2 {
			t.Fatalf("looked at again within the day: %v, %v", err, leftAt(t, f))
		}
		a.clock.Advance(25 * time.Hour)
		if err := a.mgr.LookAtLeftovers(t.Context()); err != nil {
			t.Fatal(err)
		}
		if l := leftAt(t, f); l["acme-gh/alpha"] == nil || len(l) != 1 {
			t.Fatalf("after the slow look: %v", l)
		}
		// An installation of chosen repositories cannot tell gone from not chosen:
		// only the administrator's own check takes the entry away.
		a.fake.SetInstall(a.fake.InstallationOn("acme-gh"), selectNone)
		a.clock.Advance(25 * time.Hour)
		if err := a.mgr.LookAtLeftovers(t.Context()); err != nil || len(leftAt(t, f)) != 1 {
			t.Fatalf("%v, %v", err, leftAt(t, f))
		}
		if _, err := store.GetTargetRepo(t.Context(), a.st.Q(), targetOf(t, f.admB.do("GET", tpath(f.tenB), nil))["id"].(string), a.fake.RepoByName("acme-gh/alpha").ID); err != nil {
			t.Fatal(err)
		}
	})
}

func selectNone(in *githubapptest.Install) { in.Selection = "selected" }
