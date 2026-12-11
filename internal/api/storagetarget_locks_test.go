package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// Lock order of the writes of a storage target, on PostgreSQL. Each test holds
// a lock where a request would be at one moment and lets the other side run, so
// the order that deadlocks is met every time, not now and then.

// waitLockWaiters waits until n backends of the test's database wait for a lock.
func waitLockWaiters(t *testing.T, a *acc, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var got int
		if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d waiting for a lock, want %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func isDeadlock(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "40P01") || strings.Contains(err.Error(), "deadlock"))
}

// The write of the site's target that claims an installation takes the
// provider's lock before it inserts the claim (which holds the row against
// its deletion): the deletion of the provider that holds the lock first then
// waits for nothing, and the write is told the provider is gone.
func TestTheSiteTargetClaimingAnInstallationDoesNotDeadlockWithTheDeletionOfItsProvider(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("the lock order is PostgreSQL's")
		}
		f := ghTenFx(t, a)
		inst := siteInstall(t, a, "storage-gh")
		done := make(chan result, 1)
		derr := a.st.Tx(t.Context(), func(q store.Q) error {
			// What the deletion of a provider does first.
			if err := store.LockProvider(t.Context(), q, "github"); err != nil {
				return err
			}
			go func() { done <- putSite(f.root, inst) }()
			waitLockWaiters(t, a, 1)
			return store.DeleteGitHubProvider(t.Context(), q, "github")
		})
		r := <-done
		if derr != nil {
			t.Fatalf("the deletion: %v (deadlock: %v), the write answered %d %s", derr, isDeadlock(derr), r.code, r.raw)
		}
		r.want(t, 409, "conflict")
	})
}

// A target at a site provider, with a space on it, so that it stays when
// another is set.
func targetWithSpace(t *testing.T, a *acc, f *tenFx, tenant, name, provider string, inst int64) string {
	t.Helper()
	r := f.admB.do("PUT", tpath(tenant), map[string]any{"kind": provider, "installation": inst}).want(t, 200, "")
	id := targetOf(t, r)["id"].(string)
	space := f.admB.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
	err := store.PutRemote(t.Context(), a.st.Q(), store.Remote{SpaceID: space, URL: "https://example.test/" + space + ".git", Branch: "main", State: "ok", Updated: a.clock.Now(),
		CredType: "connection", Provider: provider, Via: "app", InstallationID: inst, RepoID: 1, TargetID: id})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Two switches in opposite directions, the site's target from one provider to
// another and a tenant's from that one back, take the two providers in one
// order whichever way each goes.
func TestTwoOppositeSwitchesOfStorageTargetsDoNotDeadlock(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghesOpts, func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("the lock order is PostgreSQL's")
		}
		ctx := context.Background()
		f, siteT, siteInst := siteFx(t, a)
		f.root.do("POST", "/api/admin/providers", ghesBody(a, "corp")).want(t, 201, "")
		// The site's target is on github and a space is on it.
		space := f.admB.do("POST", "/api/spaces", map[string]any{"name": "One"}).want(t, 201, "").body["id"].(string)
		if err := store.PutRemote(ctx, a.st.Q(), store.Remote{SpaceID: space, URL: "https://github.com/storage-gh/one.git", Branch: "main", State: "ok", Updated: a.clock.Now(),
			CredType: "connection", Provider: "github", Via: "app", InstallationID: siteInst, RepoID: 1, TargetID: siteT}); err != nil {
			t.Fatal(err)
		}
		// Tenant B's target is on corp and a space is on it.
		a.fake2.AddUser("b-corp-owner")
		org := a.fake2.AddOrg("b-corp", "b-corp-owner")
		instB := a.fake2.Install("b-corp", "all")
		if err := store.ClaimGitHubInstallation(ctx, a.st.Q(), store.GitHubInstallation{Provider: "corp", ID: instB, Account: "b-corp", AccountID: org.ID, AccountType: "Organization",
			OwnerTenant: f.tenB, ClaimedBy: mustUserID(t, a, "adm-b"), Created: a.clock.Now(), Updated: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		targetB := targetWithSpace(t, a, f, f.tenB, "Two", "corp", instB)
		// What each is switched to: the site's to corp, tenant B's to github.
		a.fake2.AddUser("s-corp-owner")
		a.fake2.AddOrg("s-corp", "s-corp-owner")
		instCorp := a.fake2.Install("s-corp", "all")
		instGH := connectOrg(t, a, f, "adm-b-gh", "acme-gh")

		toCorp := make(chan result, 1)
		toGitHub := make(chan result, 1)
		xerr := a.st.Tx(ctx, func(q store.Q) error {
			// The tenant's switch is held at the write of its old target, with
			// what it has locked so far.
			if _, err := q.Exec(ctx, `SELECT 1 FROM storage_targets WHERE id = ? FOR UPDATE`, targetB); err != nil {
				return err
			}
			go func() {
				toGitHub <- f.admB.do("PUT", tpath(f.tenB), map[string]any{"kind": "github", "installation": instGH})
			}()
			waitLockWaiters(t, a, 1)
			// The site's switch goes the other way, and meets the first.
			go func() {
				toCorp <- f.root.do("PUT", sitePath, map[string]any{"kind": "corp", "installation": instCorp})
			}()
			waitLockWaiters(t, a, 2)
			return nil
		})
		if xerr != nil {
			t.Fatal(xerr)
		}
		r1, r2 := <-toCorp, <-toGitHub
		if r1.code != 200 || r2.code != 200 {
			t.Fatalf("the site's switch answered %d %s, the tenant's %d %s", r1.code, r1.raw, r2.code, r2.raw)
		}
	})
}
