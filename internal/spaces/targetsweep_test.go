package spaces

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A repository left "made" is listed to the tenant by the sweep that runs while
// the server does, not only at a start.
func TestTheSweepOfTargetRepositoriesRunsOnATick(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st)
		now := e.clk.Now()
		if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: store.ProviderGitHub, Namespace: "kazuhahub", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		for id, at := range map[int64]time.Time{1: now.Add(-time.Hour), 2: now} {
			if err := store.PutTargetRepo(ctx, st.Q(), store.TargetRepo{TargetID: "TG1", RepoID: id, FullName: "kazuhahub/r", Role: store.RoleContent, Created: at}); err != nil {
				t.Fatal(err)
			}
		}
		go e.m.sweepTargetReposEvery(10 * time.Millisecond)
		deadline := time.Now().Add(5 * time.Second)
		for {
			l, err := store.ListTargetLeftovers(ctx, st.Q(), "TG1")
			if err != nil {
				t.Fatal(err)
			}
			if len(l) == 1 && l[0].RepoID == 1 {
				return // the one made a moment ago is a request's still
			}
			if time.Now().After(deadline) {
				t.Fatalf("the old repository was not listed: %v", l)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}
