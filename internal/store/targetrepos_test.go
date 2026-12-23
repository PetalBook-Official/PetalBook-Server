package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestTheRepositoriesMadeAtATargetAreTrackedUntilASpaceHasThem(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.UnixMilli(1_700_000_000_000)
		if err := store.InsertConnProviderRow(ctx, q, store.ConnProviderRow{ID: "gl", Type: "gitlab", Host: "gitlab.example.test", Scheme: "https", Name: "GL", Owner: store.ConnProviderSite, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: "gl", Namespace: "n", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		put := func(id int64, name string, at time.Time) {
			t.Helper()
			if err := store.PutTargetRepo(ctx, q, store.TargetRepo{TargetID: "TG1", RepoID: id, FullName: name, Role: store.RoleContent, Created: at}); err != nil {
				t.Fatal(err)
			}
		}
		state := func(id int64) string {
			t.Helper()
			var s string
			if err := q.QueryRow(ctx, `SELECT state FROM storage_target_repos WHERE repo_id = ?`, id).Scan(&s); err != nil {
				t.Fatal(err)
			}
			return s
		}
		put(1, "n/a", now)
		put(2, "n/b", now.Add(-time.Hour))
		// A sweep lists what was made before the time and not taken.
		if n, err := store.SweepTargetRepos(ctx, q, now.Add(-time.Minute)); err != nil || n != 1 || state(1) != "made" || state(2) != "left" {
			t.Fatalf("swept %d %v: %s %s", n, err, state(1), state(2))
		}
		// The space that was slow takes both: the one a sweep listed is its after all.
		if err := store.UseTargetRepos(ctx, q, "TG1", "S1", 1, 2); err != nil {
			t.Fatal(err)
		}
		if state(1) != "used" || state(2) != "used" {
			t.Fatalf("%s %s", state(1), state(2))
		}
		if l, err := store.ListTargetLeftovers(ctx, q, "TG1"); err != nil || len(l) != 0 {
			t.Fatalf("%v %v", l, err)
		}
		// Again is fine; a repository that is not on the list fails the transaction.
		if err := store.UseTargetRepos(ctx, q, "TG1", "S1", 1); err != nil {
			t.Fatal(err)
		}
		if err := store.UseTargetRepos(ctx, q, "TG1", "S1", 99); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a repository nobody listed: %v", err)
		}
		// One released stays released.
		if err := store.ReleaseTargetRepos(ctx, q, "S1"); err != nil {
			t.Fatal(err)
		}
		if err := store.UseTargetRepos(ctx, q, "TG1", "S2", 1); !errors.Is(err, store.ErrNotFound) || state(1) != "released" {
			t.Fatalf("a released repository: %v %s", err, state(1))
		}
	})
}

// A repository that a space has is no other space's, and a sweep leaves alone
// what the caller says is being worked on.
func TestARepositoryOfOneSpaceIsNotRecordedForAnother(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.UnixMilli(1_700_000_000_000)
		if err := store.InsertConnProviderRow(ctx, q, store.ConnProviderRow{ID: "gl", Type: "gitlab", Host: "gitlab.example.test", Scheme: "https", Name: "GL", Owner: store.ConnProviderSite, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: "gl", Namespace: "n", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for id, by := range map[int64]string{1: "U1", 2: "U2", 3: "U1"} {
			r := store.TargetRepo{TargetID: "TG1", RepoID: id, FullName: "n/a", Role: store.RoleContent, Created: now, MadeBy: by, TenantID: "T1", SpaceName: "Notes"}
			if err := store.PutTargetRepo(ctx, q, r); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.UseTargetRepos(ctx, q, "TG1", "S1", 1); err != nil {
			t.Fatal(err)
		}
		if err := store.UseTargetRepos(ctx, q, "TG1", "S2", 1); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("another space's repository: %v", err)
		}
		// Who made it for what is not kept once a space has it.
		if r, err := store.GetTargetRepo(ctx, q, "TG1", 1); err != nil || r.SpaceID != "S1" || r.MadeBy != "" || r.SpaceName != "" {
			t.Fatalf("%+v, %v", r, err)
		}
		if n, err := store.SweepTargetRepos(ctx, q, now.Add(time.Hour), 3); err != nil || n != 1 {
			t.Fatalf("swept %d: %v", n, err)
		}
		if l, err := store.ListTargetLeftovers(ctx, q, "TG1"); err != nil || len(l) != 1 || l[0].RepoID != 2 || l[0].MadeBy != "U2" || l[0].SpaceName != "Notes" || l[0].TenantID != "T1" {
			t.Fatalf("%+v, %v", l, err)
		}
	})
}
