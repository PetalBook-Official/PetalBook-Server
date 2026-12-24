package spaces

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The rules of deleting a repository of the site's organisation: the one thing
// the server does there that cannot be undone. Each rule has a repository that
// only it keeps (the others would let it through), so that taking a rule away
// fails a test.

type siteEnv struct {
	*ghEnv
	site  string // the id of the site's target, on kazuhahub
	other string // the id of a tenant's target, on kazuhahub as well
}

func newSiteEnv(t *testing.T, st *store.Store) *siteEnv {
	t.Helper()
	e := &siteEnv{ghEnv: newGHEnv(t, st), site: "TGSITE", other: "TGTEN"}
	now := e.clk.Now()
	if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
	orgID := strconv.FormatInt(e.f.Account("kazuhahub").ID, 10)
	for _, tg := range []store.StorageTarget{
		{ID: e.site, Owner: store.SiteOwner, ProviderID: store.ProviderGitHub, InstallationID: e.kazuhub, Namespace: "kazuhahub", NamespaceID: orgID, State: store.TargetOK, InUse: true, Created: now, Updated: now},
		{ID: e.other, Owner: "T1", ProviderID: store.ProviderGitHub, InstallationID: e.kazuhub, Namespace: "kazuhahub", NamespaceID: orgID, State: store.TargetOK, InUse: true, Created: now, Updated: now},
	} {
		if err := store.PutStorageTarget(ctx, st.Q(), tg); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// repoAt makes a repository in the fake and records it as the space's at the
// target.
func (e *siteEnv) repoAt(target, owner, name, space, state string) store.SiteRepo {
	e.t.Helper()
	if e.f.Account(owner) == nil {
		e.f.AddOrg(owner, "tang")
		e.f.Install(owner, "all")
	}
	r := e.f.AddRepo(owner, name, true)
	rec := store.TargetRepo{TargetID: target, RepoID: r.ID, FullName: owner + "/" + name, Role: store.RoleContent, SpaceID: space, State: state, Created: e.clk.Now()}
	if err := store.PutTargetRepo(ctx, e.st.Q(), rec); err != nil {
		e.t.Fatal(err)
	}
	return store.SiteRepo{TargetRepo: rec, Namespace: "kazuhahub", Installation: e.kazuhub}
}

func (e *siteEnv) remains(full string) bool { return e.f.RepoByName(full) != nil }

func TestARepositoryAtATenantsTargetIsNeverDeletedByTheSiteRules(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		r := e.repoAt(e.other, "kazuhahub", "tenants-own", "S1", store.TargetRepoUsed)
		deleted, err := e.m.deleteSiteRepo(ctx, r, "T1", "S1", "", whyPurged)
		if deleted || !errors.Is(err, errSiteRepoRefused) || !e.remains("kazuhahub/tenants-own") {
			t.Fatalf("deleted %v: %v", deleted, err)
		}
		// The list a purge deletes from does not have it either.
		got, err := store.ListSiteSpaceRepos(ctx, e.st.Q(), "S1")
		if err != nil || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
	})
}

func TestARepositoryOutsideTheSitesOrganisationIsNeverDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		// Recorded with a name in the site's organisation and the id of a repository in
		// another, which the installation reaches (GitHub could be made to answer so): the
		// provider finds it by its id and sees whose it is.
		e.f.ReachAll = true
		victim := e.f.AddRepo("elsewhere", "victim", true)
		forged := store.SiteRepo{TargetRepo: store.TargetRepo{TargetID: e.site, RepoID: victim.ID, FullName: "kazuhahub/victim", Role: store.RoleContent, SpaceID: "S3", State: store.TargetRepoUsed}, Namespace: "kazuhahub", Installation: e.kazuhub}
		deleted, err := e.m.deleteSiteRepo(ctx, forged, "T1", "S3", "", whyPurged)
		if deleted || !errors.Is(err, errSiteRepoRefused) || !e.remains("elsewhere/victim") {
			t.Fatalf("deleted %v: %v", deleted, err)
		}
	})
}

// A name decides nothing: neither what the organisation was called when the
// repository was recorded, nor another account that has its name now.
func TestTheAccountsIdDecidesWhetherARepositoryIsTheSites(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		r := e.repoAt(e.site, "kazuhahub", "mine", "S1", store.TargetRepoUsed)
		if _, err := st.Q().Exec(ctx, `UPDATE storage_targets SET namespace_id = '1' WHERE id = ?`, e.site); err != nil {
			t.Fatal(err)
		}
		if deleted, err := e.m.deleteSiteRepo(ctx, r, "T1", "S1", "", whyPurged); deleted || !errors.Is(err, errSiteRepoRefused) || !e.remains(r.FullName) {
			t.Fatalf("another account of the name: deleted %v: %v", deleted, err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE storage_targets SET namespace_id = ? WHERE id = ?`, strconv.FormatInt(e.f.Account("kazuhahub").ID, 10), e.site); err != nil {
			t.Fatal(err)
		}
		e.f.RenameAccount("kazuhahub", "elsewhere")
		// With another name than was recorded it waits first, to prove itself.
		if deleted, err := e.m.deleteSiteRepo(ctx, r, "T1", "S1", "", whyPurged); deleted || !errors.Is(err, errSiteRepoRenamed) {
			t.Fatalf("renamed: deleted %v: %v", deleted, err)
		}
		r.FullName = "elsewhere/mine"
		if deleted, err := e.m.deleteSiteRepo(ctx, r, "T1", "S1", "", whyPurged); !deleted || err != nil || e.remains("elsewhere/mine") {
			t.Fatalf("renamed: deleted %v: %v", deleted, err)
		}
	})
}

func TestARepositoryAnythingPointsToIsNeverDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		mk := func(name string) (store.SiteRepo, string) {
			sp, err := e.m.Create(ctx, e.user.ID, "Space "+name)
			if err != nil {
				t.Fatal(err)
			}
			return e.repoAt(e.site, "kazuhahub", name, sp.ID, store.TargetRepoUsed), sp.ID
		}
		remote := func(space string, r store.SiteRepo) {
			t.Helper()
			err := store.PutRemote(ctx, e.st.Q(), store.Remote{SpaceID: space, URL: "https://github.com/" + r.FullName + ".git", Branch: "main", CredType: "connection", Provider: "github",
				Via: "app", InstallationID: e.kazuhub, RepoID: r.RepoID, State: store.RemoteOK, Updated: e.clk.Now()})
			if err != nil {
				t.Fatal(err)
			}
		}
		// A live space's remote, by the repository's id.
		r1, s1 := mk("by-id")
		other, err := e.m.Create(ctx, e.user.ID, "Follows")
		if err != nil {
			t.Fatal(err)
		}
		remote(other.ID, r1)
		if deleted, err := e.m.deleteSiteRepo(ctx, r1, "T1", s1, "", whyPurged); deleted || err != nil || !e.remains(r1.FullName) {
			t.Fatalf("by id: deleted %v: %v", deleted, err)
		}
		// A live space's remote that names it by its address only.
		r2, s2 := mk("by-address")
		other2, err := e.m.Create(ctx, e.user.ID, "Follows 2")
		if err != nil {
			t.Fatal(err)
		}
		gh, err := e.m.provider("github")
		if err != nil {
			t.Fatal(err)
		}
		// The address written another way: no ".git", a trailing slash, upper case.
		addr := strings.ToUpper(strings.TrimSuffix(gh.RepoURL("kazuhahub", "by-address"), ".git")) + "/"
		if err := store.PutRemote(ctx, e.st.Q(), store.Remote{SpaceID: other2.ID, URL: addr, Branch: "main", CredType: "token", State: store.RemoteOK, Updated: e.clk.Now()}); err != nil {
			t.Fatal(err)
		}
		if deleted, err := e.m.deleteSiteRepo(ctx, r2, "T1", s2, "", whyPurged); deleted || !errors.Is(err, errSiteRepoInUse) || !e.remains(r2.FullName) {
			t.Fatalf("by address: deleted %v: %v", deleted, err)
		}
		// The same repository kept for another space.
		r3, s3 := mk("kept")
		if err := store.PutTargetRepo(ctx, e.st.Q(), store.TargetRepo{TargetID: e.site, RepoID: r3.RepoID, FullName: r3.FullName, Role: store.RoleContent, SpaceID: "S-OTHER", State: store.TargetRepoUsed, Created: e.clk.Now()}); err == nil {
			// One row for a repository: the second space's claim replaces the first's, so the
			// repository is the other's now, and the purged space has no claim on it.
			if deleted, err := e.m.deleteSiteRepo(ctx, r3, "T1", s3, "", whyPurged); deleted || err != nil || !e.remains(r3.FullName) {
				t.Fatalf("kept: deleted %v: %v", deleted, err)
			}
		}
		// A space in the recycle bin whose records have a remote at it.
		r4, s4 := mk("recycled")
		bin, err := e.m.Create(ctx, e.user.ID, "In the bin")
		if err != nil {
			t.Fatal(err)
		}
		remote(bin.ID, r4)
		if _, err := e.m.RecycleSpace(ctx, store.AllTenants(), bin.ID, RecycleOptions{}); err != nil {
			t.Fatal(err)
		}
		if deleted, err := e.m.deleteSiteRepo(ctx, r4, "T1", s4, "", whyPurged); deleted || err != nil || !e.remains(r4.FullName) {
			t.Fatalf("recycled: deleted %v: %v", deleted, err)
		}
		// With nothing pointing to it, it is deleted, forgotten and audited.
		r5, s5 := mk("alone")
		if deleted, err := e.m.deleteSiteRepo(ctx, r5, "T1", s5, "", whyPurged); !deleted || err != nil || e.remains(r5.FullName) {
			t.Fatalf("alone: deleted %v: %v", deleted, err)
		}
		left, err := store.ListSiteSpaceRepos(ctx, e.st.Q(), s5)
		if err != nil || len(left) != 0 {
			t.Fatalf("the record stayed: %v %v", left, err)
		}
	})
}
