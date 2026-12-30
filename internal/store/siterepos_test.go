package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The site's storage organisation, in the state database: which repositories a
// purge may delete (only those recorded at a target the site owns), what still
// holds a target, where a space's mode and location come from, and what a
// measurement of a space in it leaves alone.
func TestTheSitesStorageRowsAreReadAndWrittenAsTheDeletionRulesNeed(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		tg := func(id, owner string, inUse bool) {
			t.Helper()
			if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: id, Owner: owner, ProviderID: "github", InstallationID: 5, Namespace: "org-" + id, NamespaceID: "50",
				App: "site", State: store.TargetOK, InUse: inUse, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		tg("SITE", store.SiteOwner, true)
		tg("TEN", "T1", true)
		// No target of the site that works: not usable; one that works: usable; broken: not.
		if ok, err := store.HasUsableSiteTarget(ctx, q); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if err := store.RecordStorageTargetCheck(ctx, q, "SITE", store.TargetBroken, store.TargetSuspended, "", now); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.HasUsableSiteTarget(ctx, q); err != nil || ok {
			t.Fatalf("a broken target is usable: %v %v", ok, err)
		}
		if err := store.RecordStorageTargetCheck(ctx, q, "SITE", store.TargetOK, "", "", now); err != nil {
			t.Fatal(err)
		}
		// A tenant's own target is not the site's.
		if err := store.DeleteStorageTarget(ctx, q, "SITE"); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.HasUsableSiteTarget(ctx, q); err != nil || ok {
			t.Fatalf("a tenant's target is the site's: %v %v", ok, err)
		}
		tg("SITE", store.SiteOwner, true)

		repo := func(target string, id int64, name, space, state string) {
			t.Helper()
			if err := store.PutTargetRepo(ctx, q, store.TargetRepo{TargetID: target, RepoID: id, FullName: "org/" + name, Role: store.RoleContent, SpaceID: space, State: state, Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		repo("SITE", 1, "a", "S1", store.TargetRepoUsed)
		repo("SITE", 2, "b", "S1", store.TargetRepoUsed)
		repo("TEN", 3, "c", "S1", store.TargetRepoUsed)  // the same space's, at a tenant's target
		repo("SITE", 4, "d", "S2", store.TargetRepoUsed) // another space's
		repo("SITE", 5, "e", "S1", store.TargetRepoReleased)
		// What a purge deletes from: the space's, at the site's target, and nothing else.
		got, err := store.ListSiteSpaceRepos(ctx, q, "S1")
		if err != nil || len(got) != 2 || got[0].RepoID != 1 || got[1].RepoID != 2 || got[0].Namespace != "org-SITE" || got[0].Installation != 5 {
			t.Fatalf("%+v %v", got, err)
		}

		// A move out leaves the site's repositories behind, and only those.
		if n, err := store.LeaveSiteReposBehind(ctx, q, "S1", now); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if got, _ := store.ListSiteSpaceRepos(ctx, q, "S1"); len(got) != 0 {
			t.Fatalf("%v", got)
		}
		var tenState string
		if err := q.QueryRow(ctx, `SELECT state FROM storage_target_repos WHERE repo_id = 3`).Scan(&tenState); err != nil || tenState != store.TargetRepoUsed {
			t.Fatalf("a tenant's repository was marked: %q %v", tenState, err)
		}
		// Due only once their days are past, oldest first, and a limit.
		if due, err := store.ListBehindRepos(ctx, q, now, 10); err != nil || len(due) != 0 {
			t.Fatalf("%v %v", due, err)
		}
		due, err := store.ListBehindRepos(ctx, q, now.Add(time.Second), 10)
		if err != nil || len(due) != 2 || due[0].State != store.TargetRepoBehind || !due[0].BehindAt.Equal(now) {
			t.Fatalf("%+v %v", due, err)
		}
		if due, _ = store.ListBehindRepos(ctx, q, now.Add(time.Second), 1); len(due) != 1 {
			t.Fatalf("%v", due)
		}
		// A target is held by what has repositories in it, spaces or not.
		if n, err := store.SiteTargetHolds(ctx, q, "SITE"); err != nil || n != 2 { // S1 (behind) and S2 (used)
			t.Fatalf("%d %v", n, err)
		}
		if err := store.ReleaseBehindRepo(ctx, q, "SITE", 1); err != nil {
			t.Fatal(err)
		}
		if err := store.ReleaseBehindRepo(ctx, q, "SITE", 2); err != nil {
			t.Fatal(err)
		}
		if n, _ := store.SiteTargetHolds(ctx, q, "SITE"); n != 1 {
			t.Fatalf("%d", n)
		}
		if err := store.ForgetTargetRepo(ctx, q, "SITE", 4); err != nil {
			t.Fatal(err)
		}
		if n, _ := store.SiteTargetHolds(ctx, q, "SITE"); n != 0 {
			t.Fatalf("%d", n)
		}
	})
}

// What points to a repository: the last look before one is deleted.
func TestWhatPointsToARepositoryOfTheSiteIsFoundByIdAddressAndRecycleBin(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "SITE", Owner: store.SiteOwner, ProviderID: "github", InstallationID: 5, Namespace: "org", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"S1", "S2", "S3"} {
			if err := store.InsertSpace(ctx, q, "T1", id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
		}
		const url = "https://github.com/org/notes.git"
		mine := store.SiteRepo{TargetRepo: store.TargetRepo{TargetID: "SITE", RepoID: 7, FullName: "org/notes", Role: store.RoleContent, SpaceID: "S1", State: store.TargetRepoUsed}}
		if err := store.PutTargetRepo(ctx, q, mine.TargetRepo); err != nil {
			t.Fatal(err)
		}
		pointed := func(except, item string) store.Pointed {
			t.Helper()
			is, err := store.SiteRepoPointedTo(ctx, q, mine, url, except, item)
			if err != nil {
				t.Fatal(err)
			}
			return is
		}
		if pointed("S1", "") != store.NotPointed {
			t.Fatal("its own record points to it")
		}
		put := func(space, u string, id int64) {
			t.Helper()
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: space, URL: u, Branch: "main", CredType: "connection", Provider: "github", Via: "app", InstallationID: 5, RepoID: id, State: "ok", Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		// By id (the address is something else), then by address alone, in another spelling.
		put("S2", "https://github.com/renamed/elsewhere.git", 7)
		if pointed("S1", "") != store.PointedByID {
			t.Fatal("a remote with its id does not point to it")
		}
		put("S2", "git@GitHub.com:Org/Notes", 0)
		if pointed("S1", "") != store.PointedByAddress {
			t.Fatal("a remote at its address does not point to it")
		}
		put("S2", "https://github.com/org/other.git", 8)
		if pointed("S1", "") != store.NotPointed {
			t.Fatal("a remote of another repository points to it")
		}
		// The same repository kept for another space.
		if err := store.PutTargetRepo(ctx, q, store.TargetRepo{TargetID: "SITE", RepoID: 7, FullName: "org/notes", Role: store.RoleContent, SpaceID: "S3", State: store.TargetRepoUsed, Created: now}); err != nil {
			t.Fatal(err)
		}
		if pointed("S1", "") != store.PointedByID {
			t.Fatal("another space's record does not point to it")
		}
		if pointed("S3", "") != store.NotPointed {
			t.Fatal("the space's own record points to it")
		}
		if err := store.PutTargetRepo(ctx, q, mine.TargetRepo); err != nil {
			t.Fatal(err)
		}
		// A space in the recycle bin whose records have a remote at it: by id or by address.
		put("S2", url, 7)
		var res store.RecycledSpace
		err := st.Tx(ctx, func(q store.Q) (err error) {
			res, err = store.RecycleSpaceRows(ctx, q, store.AllTenants(), store.RecycleSpaceIn{ItemID: "ITEM1", JobID: "JOB1", SpaceID: "S2", Now: now})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		item := res.Item.ID
		if pointed("S1", "") != store.PointedByID {
			t.Fatal("a space in the recycle bin does not point to it")
		}
		// By its id alone, whatever it is called by now.
		if is, err := store.SiteRepoPointedTo(ctx, q, mine, "https://github.com/org/renamed.git", "S1", ""); err != nil || is != store.PointedByID {
			t.Fatalf("renamed: %v, %v", is, err)
		}
		if pointed("S1", item) != store.NotPointed {
			t.Fatal("the item being purged points to it")
		}
	})
}

// Where a space is stored and counted follows its content remote's target: the
// site's makes it "site" (counted), a tenant's "tenant" (shown, not counted),
// and the daily recount puts right what the row got wrong. A measurement of
// the space's clone leaves what GitHub reported alone.
func TestASpaceAtTheSitesTargetIsInSiteModeAndCountedFromTheProvider(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		for id, owner := range map[string]string{"SITE": store.SiteOwner, "TEN": "T1"} {
			if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: id, Owner: owner, ProviderID: "github", InstallationID: 5, Namespace: "org", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertSpace(ctx, q, "T1", "S1", "one", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		at := func(target string) {
			t.Helper()
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://github.com/org/one.git", Branch: "main", State: "ok", Updated: now,
				CredType: "connection", Provider: "github", Via: "app", InstallationID: 5, RepoID: 1, TargetID: target}); err != nil {
				t.Fatal(err)
			}
		}
		state := func() (mode, loc string, bytes int64) {
			t.Helper()
			if err := q.QueryRow(ctx, `SELECT storage_mode, location, usage_bytes FROM spaces WHERE id = 'S1'`).Scan(&mode, &loc, &bytes); err != nil {
				t.Fatal(err)
			}
			return
		}
		// The clone's size is measured on the server before anything else.
		if _, err := st.RecordMeasurement(ctx, "S1", store.Measurement{Bytes: 1000, At: now}); err != nil {
			t.Fatal(err)
		}
		at("TEN")
		if mode, loc, n := state(); mode != "tenant" || loc != "own" || n != 0 { // a tenant's own target: shown, not counted
			t.Fatalf("%s %s %d", mode, loc, n)
		}
		at("SITE")
		mode, loc, n := state()
		if mode != "site" || loc != "site" || n != 1000 { // counted from now, at the size last measured
			t.Fatalf("%s %s %d", mode, loc, n)
		}
		// The provider's size is what counts, in the space and in its tenant.
		touched, counted, err := st.SetSiteSpaceSize(ctx, "S1", 5000, now)
		if err != nil || !counted || touched.TenantID != "T1" {
			t.Fatalf("%+v %v %v", touched, counted, err)
		}
		if u, err := store.GetUsage(ctx, q, store.UsageTenant, "T1"); err != nil || u.Bytes != 5000 {
			t.Fatalf("%+v %v", u, err)
		}
		// The measurement of the clone does not replace it.
		if _, err := st.RecordMeasurement(ctx, "S1", store.Measurement{Bytes: 1000, At: now}); err != nil {
			t.Fatal(err)
		}
		if _, _, n := state(); n != 5000 {
			t.Fatalf("the clone's size replaced the provider's: %d", n)
		}
		// A space that is not at the site is not counted from the provider.
		at("TEN")
		if _, counted, err := st.SetSiteSpaceSize(ctx, "S1", 9, now); err != nil || counted {
			t.Fatalf("%v %v", counted, err)
		}
		if u, _ := store.GetUsage(ctx, q, store.UsageTenant, "T1"); u.Bytes != 0 {
			t.Fatalf("%+v", u)
		}
		// The recount settles a row that was left wrong.
		at("SITE")
		if _, err := q.Exec(ctx, `UPDATE spaces SET location = 'own', storage_mode = 'own' WHERE id = 'S1'`); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecountUsage(ctx); err != nil {
			t.Fatal(err)
		}
		if mode, loc, _ := state(); mode != "site" || loc != "site" {
			t.Fatalf("%s %s", mode, loc)
		}
	})
}
