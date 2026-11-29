package spaces

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A manager that serves starts the periodic sweep itself: a repository made
// after the start is listed without anyone calling the sweep.
func TestAServingManagerStartsThePeriodicSweepOfTargetRepositories(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newGHEnv(t, st, func(o *Options) { o.Serve, o.TargetSweepEvery = true, 10*time.Millisecond })
		now := e.clk.Now()
		if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TG1", Owner: "T1", ProviderID: store.ProviderGitHub, Namespace: "kazuhahub", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutTargetRepo(ctx, st.Q(), store.TargetRepo{TargetID: "TG1", RepoID: 1, FullName: "kazuhahub/r", Role: store.RoleContent, Created: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			l, err := store.ListTargetLeftovers(ctx, st.Q(), "TG1")
			if err != nil {
				t.Fatal(err)
			}
			if len(l) == 1 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the periodic sweep did not run")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}
