package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A tenant has one target in use, and the old ones stay; the count of a
// target's spaces reads the content remotes that name it.
func TestATenantHasOneStorageTargetInUse(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		mk := func(id string, in bool) error {
			return store.PutStorageTarget(ctx, q, store.StorageTarget{ID: id, Owner: "T1", ProviderID: "github", InstallationID: 5, Namespace: "acme", NamespaceID: "50",
				App: "site", State: store.TargetOK, InUse: in, Created: now, Updated: now})
		}
		if err := mk("TG1", true); err != nil {
			t.Fatal(err)
		}
		if err := mk("TG2", true); err == nil {
			t.Fatal("a second target in use was accepted")
		}
		if err := mk("TG2", false); err != nil {
			t.Fatal(err)
		}
		got, err := store.InUseStorageTarget(ctx, q, "T1")
		if err != nil || got.ID != "TG1" {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := store.InUseStorageTarget(ctx, q, "T2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		// The site has one in use too, and the old ones stay.
		for i, id := range []string{"SG1", "SG2"} {
			err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: id, Owner: "site", ProviderID: "github", Namespace: id, State: store.TargetOK, InUse: i == 0, Created: now, Updated: now})
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "SG3", Owner: "site", ProviderID: "github", Namespace: "SG3", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err == nil {
			t.Fatal("a second target of the site in use was accepted")
		}
		for _, id := range []string{"S1", "S2"} {
			if err := store.InsertSpace(ctx, q, "T1", id, id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
		}
		put := func(space, role, target string) {
			t.Helper()
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: space, Role: role, Branch: "main", State: store.RemoteLocal, TargetID: target, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		put("S1", store.RoleContent, "TG1")
		put("S1", store.RoleAssets, "TG1")
		put("S2", store.RoleContent, "TG2")
		counts, err := store.StorageTargetSpaceCounts(ctx, q, []string{"TG1", "TG2", "TG3"})
		if err != nil || len(counts) != 2 || counts["TG1"] != 1 || counts["TG2"] != 1 {
			t.Fatalf("%v %v", counts, err)
		}
	})
}

// Disconnecting an installation breaks the tenant's target made through it, in
// the same transaction; a suspension marks the spaces and keeps the claim; a
// new installation on the same organisation takes the broken target over.
func TestStorageTargetsFollowTheirInstallation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T1", Slug: "t1", Name: "T1", Created: now}); err != nil {
			t.Fatal(err)
		}
		o := store.InstallOwner{TenantID: "T1"}
		claim := func(id int64) {
			t.Helper()
			if err := store.ClaimGitHubInstallation(ctx, q, store.GitHubInstallation{Provider: "github", ID: id, Account: "acme", AccountID: 50, AccountType: "Organization", OwnerTenant: "T1", Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		claim(5)
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: "github", InstallationID: 5, Namespace: "acme", NamespaceID: "50",
			App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, q, "T1", "S1", "one", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://github.com/acme/one.git", Branch: "main", State: "ok", Updated: now,
			CredType: "connection", Provider: "github", Via: "app", InstallationID: 5, RepoID: 1, TargetID: "TG1"}); err != nil {
			t.Fatal(err)
		}
		// Suspended: the spaces lose access, the claim stays.
		ids, err := store.MarkInstallationAccessLost(ctx, q, "github", 5, o, "suspended", "any", now)
		if err != nil || len(ids) != 1 {
			t.Fatalf("%v %v", ids, err)
		}
		if r, _ := store.GetRemote(ctx, q, "S1", store.RoleContent); r.State != store.RemoteError || r.ErrorKind != store.AccessLost {
			t.Fatalf("%+v", r)
		}
		if _, err := store.GetGitHubInstallation(ctx, q, "github", 5); err != nil {
			t.Fatalf("the claim went: %v", err)
		}
		changed, err := store.BreakStorageTargets(ctx, q, "github", "T1", 5, store.TargetSuspended, now)
		if err != nil || len(changed) != 1 {
			t.Fatalf("%v %v", changed, err)
		}
		if changed, _ = store.BreakStorageTargets(ctx, q, "github", "T1", 5, store.TargetSuspended, now); len(changed) != 0 {
			t.Fatalf("broken twice for the same reason: %v", changed)
		}
		if g, _ := store.GetStorageTarget(ctx, q, "TG1"); g.State != store.TargetBroken || g.StateError != "suspended" {
			t.Fatalf("%+v", g)
		}
		// Disconnected: not installed.
		if _, err := store.DisconnectGitHubInstallation(ctx, q, "github", 5, o, "lost", "any", now); err != nil {
			t.Fatal(err)
		}
		if g, _ := store.GetStorageTarget(ctx, q, "TG1"); g.State != store.TargetBroken || g.StateError != "not_installed" {
			t.Fatalf("%+v", g)
		}
		// Installed again on the same organisation: another installation id.
		claim(9)
		rb, err := store.RebindStorageTargets(ctx, q, "github", "T1", "50", 9, now)
		if err != nil || len(rb) != 1 || rb[0] != "TG1" {
			t.Fatalf("%v %v", rb, err)
		}
		g, _ := store.GetStorageTarget(ctx, q, "TG1")
		if g.InstallationID != 9 || g.State != store.TargetChecking || g.StateError != "" {
			t.Fatalf("%+v", g)
		}
		if r, _ := store.GetRemote(ctx, q, "S1", store.RoleContent); r.InstallationID != 9 {
			t.Fatalf("%+v", r)
		}
		// Another organisation's account, or a target that is not broken, is left.
		if err := store.RecordStorageTargetCheck(ctx, q, "TG1", store.TargetOK, "", "", now); err != nil {
			t.Fatal(err)
		}
		if rb, _ = store.RebindStorageTargets(ctx, q, "github", "T1", "51", 10, now); len(rb) != 0 {
			t.Fatalf("%v", rb)
		}
		if rb, _ = store.RebindStorageTargets(ctx, q, "github", "T1", "50", 10, now); len(rb) != 0 {
			t.Fatalf("a target that is not broken was rebound: %v", rb)
		}
	})
}
