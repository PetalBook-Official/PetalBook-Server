package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Two tenants may hold a target on the same installation and organisation (one
// of them stale): what is done for one tenant never touches the other's.
func TestStorageTargetChangesStayWithTheirTenant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		for _, id := range []string{"T1", "T2"} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: id, Name: id, Created: now}); err != nil {
				t.Fatal(err)
			}
			if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "TG" + id, Owner: id, ProviderID: "github", InstallationID: 5, Namespace: "acme", NamespaceID: "50",
				App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
			if err := store.InsertSpace(ctx, q, id, "S"+id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S" + id, URL: "https://github.com/acme/x.git", Branch: "main", State: "ok", Updated: now,
				CredType: "connection", Provider: "github", Via: "app", InstallationID: 5, RepoID: 1, TargetID: "TG" + id}); err != nil {
				t.Fatal(err)
			}
		}
		// A suspension for T1 breaks T1's target and spaces only.
		if ids, err := store.BreakStorageTargets(ctx, q, "github", "T1", 5, store.TargetSuspended, now); err != nil || len(ids) != 1 || ids[0] != "TGT1" {
			t.Fatalf("%v %v", ids, err)
		}
		if ids, err := store.MarkInstallationAccessLost(ctx, q, "github", 5, store.InstallOwner{TenantID: "T1"}, "x", "any", now); err != nil || len(ids) != 1 || ids[0] != "ST1" {
			t.Fatalf("%v %v", ids, err)
		}
		if g, _ := store.GetStorageTarget(ctx, q, "TGT2"); g.State != store.TargetOK {
			t.Fatalf("T2's target: %+v", g)
		}
		if r, _ := store.GetRemote(ctx, q, "ST2", store.RoleContent); r.State == store.RemoteError {
			t.Fatalf("T2's space: %+v", r)
		}
		// A reinstall by T1 rebinds T1's broken targets, not T2's.
		if _, err := store.BreakStorageTargets(ctx, q, "github", "T2", 5, store.TargetNotInstalled, now); err != nil {
			t.Fatal(err)
		}
		rb, err := store.RebindStorageTargets(ctx, q, "github", "T1", "50", 9, now)
		if err != nil || len(rb) != 1 || rb[0] != "TGT1" {
			t.Fatalf("%v %v", rb, err)
		}
		if g, _ := store.GetStorageTarget(ctx, q, "TGT2"); g.InstallationID != 5 || g.State != store.TargetBroken {
			t.Fatalf("T2's target: %+v", g)
		}
		if r, _ := store.GetRemote(ctx, q, "ST2", store.RoleContent); r.InstallationID != 5 {
			t.Fatalf("T2's remote: %+v", r)
		}
	})
}

// Spaces that lost access to a suspended installation get it back with it, the
// tenant's own only.
func TestRestoringAccessLostIsForTheTenantsOwnSpaces(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		for _, id := range []string{"T1", "T2"} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: id, Name: id, Created: now}); err != nil {
				t.Fatal(err)
			}
			if err := store.InsertSpace(ctx, q, id, "S"+id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S" + id, URL: "https://github.com/acme/x.git", Branch: "main", State: "ok", Updated: now,
				CredType: "connection", Provider: "github", Via: "app", InstallationID: 5, RepoID: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.MarkInstallationAccessLost(ctx, q, "github", 5, store.InstallOwner{TenantID: id}, "x", "any", now); err != nil {
				t.Fatal(err)
			}
		}
		ids, err := store.RestoreInstallationAccessLost(ctx, q, "github", 5, store.InstallOwner{TenantID: "T1"}, now)
		if err != nil || len(ids) != 1 || ids[0] != "ST1" {
			t.Fatalf("%v %v", ids, err)
		}
		if r, _ := store.GetRemote(ctx, q, "ST1", store.RoleContent); r.State != store.RemoteOK || r.ErrorKind != "" || r.LastError != "" {
			t.Fatalf("%+v", r)
		}
		if r, _ := store.GetRemote(ctx, q, "ST2", store.RoleContent); r.State != store.RemoteError || r.ErrorKind != store.AccessLost {
			t.Fatalf("T2's space: %+v", r)
		}
	})
}

// A target left "checking" (its check after a reinstall could not run) is
// taken over by a later reinstall like a broken one.
func TestACheckingTargetIsReboundToo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: "github", InstallationID: 5, Namespace: "acme", NamespaceID: "50",
			App: "site", State: store.TargetChecking, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if rb, err := store.RebindStorageTargets(ctx, q, "github", "T1", "50", 9, now); err != nil || len(rb) != 1 {
			t.Fatalf("%v %v", rb, err)
		}
	})
}
