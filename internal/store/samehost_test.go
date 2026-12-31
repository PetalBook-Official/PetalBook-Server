package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestAGitHubIsOneWhateverItsAddressIsWrittenLike(t *testing.T) {
	t.Parallel()
	for _, same := range [][2]string{{"", "https://github.com"}, {" https://GitHub.com/ ", ""}, {"https://ghe.example:443", "https://ghe.example"}, {"http://ghe.example:80", "http://ghe.example"}} {
		if !store.SameGitHubHost(same[0], same[1]) {
			t.Errorf("%q and %q", same[0], same[1])
		}
	}
	for _, other := range [][2]string{{"", "https://ghe.example"}, {"https://ghe.example:8443", "https://ghe.example"}} {
		if store.SameGitHubHost(other[0], other[1]) {
			t.Errorf("%q and %q", other[0], other[1])
		}
	}
}

// A repository's id is its GitHub's: what is on record through one App counts
// for every App on that GitHub, and for none on another.
func TestARepositoryIsKnownByItsIDThroughAnyAppOnItsGitHub(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		mkGitHubRow(t, st, now)
		must(store.PutGitHubApp(ctx, q, store.GitHubApp{ID: "second", App: `{"appId":"2","fingerprint":"f"}`, ClientID: "Iv1.y", BaseURL: "https://GitHub.com:443"}, now))
		must(store.PutGitHubApp(ctx, q, store.GitHubApp{ID: "corp", App: `{"appId":"3","fingerprint":"f"}`, ClientID: "Iv1.z", BaseURL: "https://ghe.example"}, now))
		must(st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}))
		mkUser(t, st, "U1", "u1", "member")
		for i, p := range []string{"github", "second", "corp"} {
			must(store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "AT-" + p, Owner: store.SiteOwner, ProviderID: p, InstallationID: int64(i + 1), Namespace: "org", State: store.TargetOK, Created: now, Updated: now}))
		}
		for _, id := range []string{"S1", "S2"} {
			must(store.InsertSpace(ctx, q, "T1", id, id, "", "", store.AttachmentsGit, now))
		}
		must(store.PutTargetRepo(ctx, q, store.TargetRepo{TargetID: "AT-github", RepoID: 7, FullName: "org/notes", Role: store.RoleContent, SpaceID: "S1", State: store.TargetRepoBehind, Created: now}))
		for p, want := range map[string]int{"github": 1, "second": 1, "corp": 0} {
			if l, err := store.SiteTargetRepos(ctx, q, p, 7); err != nil || len(l) != want {
				t.Errorf("%s: %d records, %v", p, len(l), err)
			}
			if in, err := store.RepoInUse(ctx, q, p, 7, "", "", ""); err != nil || in != (want == 1) {
				t.Errorf("%s: in use %v, %v", p, in, err)
			}
		}
		pointed := func(target string) store.Pointed {
			t.Helper()
			is, err := store.SiteRepoPointedTo(ctx, q, store.SiteRepo{TargetRepo: store.TargetRepo{TargetID: target, RepoID: 7}}, "", "", "")
			must(err)
			return is
		}
		check := func(step string, first, second, corp store.Pointed) {
			t.Helper()
			if a, b, c := pointed("AT-github"), pointed("AT-second"), pointed("AT-corp"); a != first || b != second || c != corp {
				t.Errorf("%s: %v %v %v", step, a, b, c)
			}
		}
		check("nothing", store.NotPointed, store.NotPointed, store.NotPointed)
		// A remote of a space, and a reminder of the repository through the other App.
		must(store.PutRepoLeftover(ctx, q, store.RepoLeftover{ProviderID: "github", UserID: "U1", RepoID: 7, FullName: "org/notes", HTMLURL: "u", Created: now}))
		must(store.PutRepoLeftover(ctx, q, store.RepoLeftover{ProviderID: "corp", UserID: "U1", RepoID: 7, FullName: "org/notes", HTMLURL: "u", Created: now}))
		must(store.PutRemote(ctx, q, store.Remote{SpaceID: "S2", URL: "https://github.com/x/y.git", Branch: "main", CredType: "connection", Provider: "second", Via: "app", InstallationID: 2, RepoID: 7, State: "ok", Updated: now}))
		check("a remote", store.PointedByID, store.PointedByID, store.NotPointed)
		for p, want := range map[string]int{"github": 0, "corp": 1} {
			if l, err := store.ListRepoLeftovers(ctx, q, p, "U1"); err != nil || len(l) != want {
				t.Errorf("%s: %d reminders, %v", p, len(l), err)
			}
		}
		// The same space in the recycle bin: at another GitHub the number is another repository's.
		must(st.Tx(ctx, func(q store.Q) error {
			_, err := store.RecycleSpaceRows(ctx, q, store.AllTenants(), store.RecycleSpaceIn{ItemID: "ITEM1", JobID: "JOB1", SpaceID: "S2", Now: now})
			return err
		}))
		check("the recycle bin", store.PointedByID, store.PointedByID, store.NotPointed)
		// Through a provider that is gone, nobody can say whose number it was.
		if _, err := q.Exec(ctx, `UPDATE recycle_items SET records = replace(records, '"second"', '"gone"')`); err != nil {
			t.Fatal(err)
		}
		check("a provider that is gone", store.PointedByAddress, store.PointedByAddress, store.PointedByAddress)
	})
}
