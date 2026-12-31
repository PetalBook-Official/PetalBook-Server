package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

// A move that waits has made its repositories at the target: the target is
// neither deleted nor dropped for another meanwhile, as that would lose the
// record of them.
func TestATargetAWaitingMoveHasRepositoriesAtStays(t *testing.T) {
	t.Parallel()
	limit := func(p *moveProbe) {
		p.at("created", func(context.Context, string) error {
			return &connections.Error{Code: connections.CodeRateLimited, RetryAfter: 24 * time.Hour}
		})
	}
	made := func(t *testing.T, a *acc, target string) {
		t.Helper()
		eventually(t, "the move's repository", func() bool {
			var n int
			err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM storage_target_repos WHERE target_id = ?`, target).Scan(&n)
			return err == nil && n > 0
		})
	}
	kept := func(t *testing.T, a *acc, target string) {
		t.Helper()
		if _, err := store.GetStorageTarget(t.Context(), a.st.Q(), target); err != nil {
			t.Fatalf("the target: %v", err)
		}
	}
	t.Run("organization", func(t *testing.T) {
		t.Parallel()
		p := &moveProbe{}
		eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
			f, target := targetFx(t, a, "")
			limit(p)
			startMove(f.memB, mkServerSpace(t, f.memB, "Notes"), "tenant").want(t, 202, "")
			made(t, a, target)
			f.admB.do("DELETE", tpath(f.tenB), nil).want(t, 409, "conflict")
			other := connectOrg(t, a, f, "adm-b-gh", "other-gh")
			putTarget(f.admB, f.tenB, other, "").want(t, 200, "")
			kept(t, a, target)
		})
	})
	t.Run("site", func(t *testing.T) {
		t.Parallel()
		p := &moveProbe{}
		eachAccounts(t, moveOpts(p), func(t *testing.T, a *acc) {
			f, target, _ := siteFx(t, a)
			limit(p)
			startMove(f.memB, mkServerSpace(t, f.memB, "Notes"), "site").want(t, 202, "")
			made(t, a, target)
			f.root.do("DELETE", sitePath, nil).want(t, 409, "conflict")
			putSite(f.root, siteInstall(t, a, "second-gh")).want(t, 200, "")
			kept(t, a, target)
		})
	})
}
