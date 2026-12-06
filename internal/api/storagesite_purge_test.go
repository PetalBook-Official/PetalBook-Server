package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// deleteAndPurge deletes the space (it goes to the recycle bin, and nothing of
// its repositories is touched) and purges the item at once.
func deleteAndPurge(t *testing.T, a *acc, f *tenFx, sid string, before func()) {
	t.Helper()
	item := f.root.do("DELETE", "/api/admin/spaces/"+sid, nil).want(t, 200, "").body["id"].(string)
	if before != nil {
		before()
	}
	tok := confirmFor(t, f.root, "purge", "items", item)
	f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
	waitPurges(t, a)
	if n := f.countOf(`SELECT COUNT(*) FROM recycle_items WHERE id = '` + item + `'`); n != 0 {
		t.Fatal("the item is still there")
	}
}

func deletedRepos(t *testing.T, a *acc, f *tenFx) []map[string]any {
	t.Helper()
	a.auth.FlushAudit(t.Context())
	var out []map[string]any
	for _, r := range f.root.audit(t, "space_repo_deleted") {
		out = append(out, r["detail"].(map[string]any))
	}
	return out
}

func TestPurgingASiteSpaceDeletesItsRepositoriesAndNothingElse(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := bothFx(t, a)
		slug := siteSlug(t, f)
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		a.clock.Advance(time.Hour)
		tenant := mkAtTarget(f.memB, "Beta").want(t, 201, "").body["id"].(string)
		a.fake.AddRepo("storage-gh", "bystander", true)
		content, assets := "storage-gh/"+slug+"-alpha", "storage-gh/"+slug+"-alpha-assets"

		// Deleting leaves the repositories (the space can be restored).
		deleteAndPurge(t, a, f, sid, func() {
			if !a.fake.Exists(content) || !a.fake.Exists(assets) {
				t.Fatal("deleting a space deleted its repositories")
			}
		})
		// Purging deleted both, at GitHub, and audited each.
		if a.fake.Exists(content) || a.fake.Exists(assets) {
			t.Fatal("the purge left a repository in the site's organization")
		}
		rows := deletedRepos(t, a, f)
		if len(rows) != 2 {
			t.Fatalf("%v", rows)
		}
		for _, d := range rows {
			if d["space"] != sid || d["why"] != "purged" || (d["repository"] != content && d["repository"] != assets) {
				t.Fatalf("%v", d)
			}
		}
		if !a.fake.Exists("storage-gh/bystander") {
			t.Fatal("a repository nobody recorded was deleted")
		}
		if n := f.countOf(`SELECT COUNT(*) FROM storage_target_repos WHERE space_id = '` + sid + `'`); n != 0 {
			t.Fatalf("%d records stayed", n)
		}
		// A space at the organisation's own target: its repositories are never deleted.
		deleteAndPurge(t, a, f, tenant, nil)
		if !a.fake.Exists("acme-gh/beta") || !a.fake.Exists("acme-gh/beta-assets") {
			t.Fatal("a purge deleted a repository of a tenant's own target")
		}
		if len(deletedRepos(t, a, f)) != 2 {
			t.Fatal("a deletion of a tenant's repository was audited")
		}

		// The hourly look purges what is past recycle.days, repositories included.
		old := mkAtSite(f.memB, "Gamma").want(t, 201, "").body["id"].(string)
		item := f.root.do("DELETE", "/api/admin/spaces/"+old, nil).want(t, 200, "").body["id"].(string)
		days := time.Duration(a.mgr.RecycleDays(t.Context())) * 24 * time.Hour
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE recycle_items SET deleted_at = ? WHERE id = ?`, a.clock.Now().Add(-days-time.Hour).UnixMilli(), item); err != nil {
			t.Fatal(err)
		}
		if n, err := a.mgr.PurgeExpired(t.Context()); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		if a.fake.Exists("storage-gh/"+slug+"-gamma") || a.fake.Exists("storage-gh/"+slug+"-gamma-assets") {
			t.Fatal("the repositories of a space purged after its days were kept")
		}
	})
}

// A repository something points to is never deleted, whatever recorded it, and
// nothing outside the organisation is touched whatever the record says.
func TestAPurgeKeepsWhatAnotherSpacePointsToAndWhatIsNotTheSites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, site, _ := bothFx(t, a)
		slug := siteSlug(t, f)
		follow := func(sid, full string, id int64) {
			t.Helper()
			err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: sid, URL: "https://github.com/" + full + ".git", Branch: "main", State: "ok", Updated: a.clock.Now(),
				CredType: "connection", Provider: "github", Via: "app", InstallationID: 1, RepoID: id})
			if err != nil {
				t.Fatal(err)
			}
		}
		// A live space follows the repository: kept; the one nobody follows is deleted.
		shared := mkAtSite(f.memB, "Shared").want(t, 201, "").body["id"].(string)
		sharedRepo := a.fake.RepoByName("storage-gh/" + slug + "-shared")
		follower := mkServerSpace(t, f.memB, "Follower")
		follow(follower, "storage-gh/"+slug+"-shared", sharedRepo.ID)
		a.clock.Advance(time.Hour)
		deleteAndPurge(t, a, f, shared, nil)
		if !a.fake.Exists("storage-gh/"+slug+"-shared") || a.fake.Exists("storage-gh/"+slug+"-shared-assets") {
			t.Fatal("the repository a space follows was deleted, or the one nobody follows was kept")
		}
		for _, d := range deletedRepos(t, a, f) {
			if d["repository"] == "storage-gh/"+slug+"-shared" {
				t.Fatalf("audited as deleted: %v", d)
			}
		}
		// A space in the recycle bin follows it: kept.
		a.clock.Advance(time.Hour)
		shared2 := mkAtSite(f.memB, "Shared two").want(t, 201, "").body["id"].(string)
		shared2Repo := a.fake.RepoByName("storage-gh/" + slug + "-shared-two")
		binned := mkServerSpace(t, f.memB, "Binned")
		follow(binned, "storage-gh/"+slug+"-shared-two", shared2Repo.ID)
		f.root.do("DELETE", "/api/admin/spaces/"+binned, nil).want(t, 200, "")
		deleteAndPurge(t, a, f, shared2, nil)
		if !a.fake.Exists("storage-gh/" + slug + "-shared-two") {
			t.Fatal("a repository a space in the recycle bin follows was deleted")
		}

		// A record that names a repository outside the organisation (its name, or its
		// id): the repository is not touched.
		a.fake.AddOrg("other-gh", "mem-b-gh")
		a.fake.ReachAll = true // an installation that reaches what it should not
		outside := a.fake.AddRepo("other-gh", "victim", true)
		inside := a.fake.AddRepo("storage-gh", "inside", true)
		for i, rec := range []struct {
			full string
			id   int64
		}{{"other-gh/victim", outside.ID}, {"storage-gh/victim", outside.ID}, {"other-gh/inside", inside.ID}} {
			sid := mkServerSpace(t, f.memB, "Forged "+string(rune('a'+i)))
			err := store.PutTargetRepo(t.Context(), a.st.Q(), store.TargetRepo{TargetID: site, RepoID: rec.id, FullName: rec.full, Role: store.RoleContent, SpaceID: sid, State: store.TargetRepoUsed, Created: a.clock.Now()})
			if err != nil {
				t.Fatal(err)
			}
			deleteAndPurge(t, a, f, sid, nil)
			// The repository the record names by id and the one it names by name are intact, and nothing was audited.
			if !a.fake.Exists("other-gh/victim") || !a.fake.Exists("storage-gh/inside") {
				t.Fatalf("record %v: a repository outside the rules was deleted", rec)
			}
			for _, d := range deletedRepos(t, a, f) {
				if r, _ := d["repository"].(string); strings.HasSuffix(r, "victim") || strings.HasSuffix(r, "inside") {
					t.Fatalf("audited as deleted: %v", d)
				}
			}
		}
	})
}

// A repository left behind that something points to by the time its days are up
// is kept: the sweep never deletes what a space follows.
func TestTheSweepKeepsARepositoryASpaceFollowsNow(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _, _ := bothFx(t, a)
		slug := siteSlug(t, f)
		sid := mkAtSite(f.memB, "Alpha").want(t, 201, "").body["id"].(string)
		repo := a.fake.RepoByName("storage-gh/" + slug + "-alpha")
		if j := moved(t, f.memB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		follower := mkServerSpace(t, f.memB, "Follower")
		err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: follower, URL: "https://github.com/storage-gh/" + slug + "-alpha.git", Branch: "main", State: "ok", Updated: a.clock.Now(),
			CredType: "connection", Provider: "github", Via: "app", InstallationID: 1, RepoID: repo.ID})
		if err != nil {
			t.Fatal(err)
		}
		ageBehind(t, a, time.Duration(a.mgr.RecycleDays(t.Context())+1)*24*time.Hour)
		n, err := a.mgr.SweepSiteRepos(t.Context())
		if err != nil || n != 1 { // the attachment repository, which nothing follows
			t.Fatalf("%d %v", n, err)
		}
		if !a.fake.Exists("storage-gh/"+slug+"-alpha") || a.fake.Exists("storage-gh/"+slug+"-alpha-assets") {
			t.Fatal("the sweep deleted what a space follows, or kept what nobody does")
		}
		// It is not the server's to delete any more: not tried again.
		if got := behindRepos(t, a, sid); len(got) != 0 {
			t.Fatalf("%v", got)
		}
	})
}
