package store_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func insertJob(t *testing.T, st *store.Store, j store.Job) {
	t.Helper()
	if j.TenantID == "" {
		j.TenantID = store.DefaultTenantID
	}
	if j.Kind == "" {
		j.Kind = "bulk"
	}
	if err := store.InsertJob(ctx, st.Q(), j); err != nil {
		t.Fatal(err)
	}
}

// The daily pass deletes the jobs that ended before the bound, by their index,
// and never one that is queued or running.
func TestPruneJobs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
		old, fresh := now.Add(-40*24*time.Hour), now.Add(-time.Hour)
		for i, j := range []struct {
			state string
			at    time.Time
		}{{"done", old}, {"failed", old}, {"interrupted", old}, {"queued", old}, {"running", old}, {"done", fresh}, {"cancelled", old}} {
			insertJob(t, st, store.Job{ID: fmt.Sprintf("J%d", i), MadeBy: "U", Total: 1, State: j.state, Created: j.at})
		}
		n, err := store.PruneJobs(ctx, st.Q(), now.Add(-store.JobKeep))
		if err != nil || n != 4 {
			t.Fatalf("pruned %d, %v", n, err)
		}
		if got := count(t, st, `SELECT COUNT(*) FROM jobs WHERE id IN ('J3', 'J4', 'J5')`); got != 3 {
			t.Fatalf("%d of the queued, running and recent jobs are left", got)
		}
		bulk(t, st, "jobs", "id, tenant_id, kind, state, created, updated", 3000, 200, func(i int) []any {
			return []any{fmt.Sprintf("B%05d", i), store.DefaultTenantID, "bulk", "done", now.UnixMilli(), now.UnixMilli() - int64(i)*1000}
		})
		withDear(t, st, []string{"enable_seqscan"}, func(q store.Q) {
			plan := explain(t, st, q, `SELECT id FROM jobs WHERE updated < ? AND state NOT IN ('queued', 'running')`, now.UnixMilli()-2990*1000)
			if !strings.Contains(plan, "jobs_updated") {
				t.Errorf("the prune does not read jobs_updated:\n%s", plan)
			}
			// The runner's scan reads the partial index of the active jobs, not
			// the thousands that ended.
			plan = explain(t, st, q, `SELECT id FROM jobs WHERE state IN ('queued', 'running') ORDER BY state, created, id`)
			if !strings.Contains(plan, "jobs_active") {
				t.Errorf("the active scan does not read jobs_active:\n%s", plan)
			}
		})
		act, err := store.ActiveJobs(ctx, st.Q())
		if err != nil || len(act) != 2 || act[0].ID != "J4" && act[0].ID != "J3" {
			t.Fatalf("%v %v", act, err)
		}
	})
}

// Two enqueues with one lock key at once: exactly one wins, and the key is free
// again once that job has ended.
func TestOneActiveJobPerLockKey(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = store.InsertJob(ctx, st.Q(), store.Job{ID: fmt.Sprintf("L%d", i), TenantID: store.DefaultTenantID, Kind: "assets.move", LockKey: "space:S1", Created: now})
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, store.ErrJobLocked):
				t.Fatalf("a refused enqueue: %v", err)
			}
		}
		if won != 1 {
			t.Fatalf("%d of two enqueues with one key won", won)
		}
		winner := "L0"
		if errs[0] != nil {
			winner = "L1"
		}
		if err := store.SetJobState(ctx, st.Q(), winner, store.JobQueued, store.JobDone, now); err != nil {
			t.Fatal(err)
		}
		insertJob(t, st, store.Job{ID: "L2", Kind: "assets.move", LockKey: "space:S1", Created: now})
		// A job without a key never conflicts.
		insertJob(t, st, store.Job{ID: "L3", Created: now})
		insertJob(t, st, store.Job{ID: "L4", Created: now})
	})
}

// A claim is one statement that only one of two runners wins; progress and the
// end are written from the state the runner holds.
func TestAJobIsClaimedOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		insertJob(t, st, store.Job{ID: "C1", Total: 3, Created: now})
		var wg sync.WaitGroup
		got := make([]bool, 2)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := store.ClaimJob(ctx, st.Q(), "C1", fmt.Sprintf("runner-%d", i), now)
				if err != nil {
					t.Error(err)
				}
				got[i] = ok
			}()
		}
		wg.Wait()
		if got[0] == got[1] {
			t.Fatalf("claims: %v", got)
		}
		if err := store.JobProgress(ctx, st.Q(), store.Job{ID: "C1", Done: 2, Total: 2, Failed: []store.JobFailure{{ID: "x", Error: "no"}}}, false, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), "C1")
		// The progress write has its own time (the claim's until then); `updated` is left alone.
		if err == nil && (!j.Progressed.Equal(now.Add(time.Minute).Truncate(time.Millisecond)) || !j.Updated.Equal(now.Truncate(time.Millisecond))) {
			t.Fatalf("progressed %v updated %v, claimed at %v", j.Progressed, j.Updated, now)
		}
		if err != nil || j.State != store.JobRunning || j.Done != 2 || len(j.Failed) != 1 || j.Attempt != 1 || !strings.HasPrefix(j.Runner, "runner-") {
			t.Fatalf("%+v %v", j, err)
		}
		end := *j
		end.State, end.Done = store.JobDone, 3
		if err := store.EndJob(ctx, st.Q(), end, store.JobRunning, now); err != nil {
			t.Fatal(err)
		}
		// Ended: neither progress nor a second end nor a claim moves it.
		if err := store.JobProgress(ctx, st.Q(), store.Job{ID: "C1", Done: 1}, false, time.Now()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("progress on an ended job: %v", err)
		}
		if err := store.EndJob(ctx, st.Q(), end, store.JobRunning, now); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a second end: %v", err)
		}
		if ok, _ := store.ClaimJob(ctx, st.Q(), "C1", "r", now); ok {
			t.Fatal("an ended job was claimed")
		}
		// A tenant's scope sees its own jobs, not the site's.
		insertJob(t, st, store.Job{ID: "C2", SiteOnly: true, Created: now})
		if _, err := store.GetJob(ctx, st.Q(), store.InTenant(store.DefaultTenantID), "C2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a tenant sees a site job: %v", err)
		}
		if _, err := store.GetJob(ctx, st.Q(), store.InTenant(store.DefaultTenantID), "C1"); err != nil {
			t.Fatal(err)
		}
	})
}

// A wait puts a running job back with its progress; only a counted one stays in
// stalled, and a checkpoint is the result of a running job alone.
func TestDeferCheckpointAndTheLastJobOfASubject(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
		insertJob(t, st, store.Job{ID: "D0", Kind: "k", Subject: "S", State: "done", Created: now})
		insertJob(t, st, store.Job{ID: "D1", Kind: "k", Subject: "S", Created: now.Add(time.Second)})
		insertJob(t, st, store.Job{ID: "D2", Kind: "other", Subject: "S", Created: now.Add(time.Minute)})
		if err := store.JobCheckpoint(ctx, st.Q(), "D1", []byte(`{"a":1}`)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a checkpoint of a queued job: %v", err)
		}
		for i, counted := range []bool{true, false, true} {
			if ok, err := store.ClaimJob(ctx, st.Q(), "D1", "r", now); err != nil || !ok {
				t.Fatal(ok, err)
			}
			if err := store.JobCheckpoint(ctx, st.Q(), "D1", []byte(`{"a":1}`)); err != nil {
				t.Fatal(err)
			}
			at := now.Add(time.Duration(i+1) * time.Hour)
			if err := store.DeferJob(ctx, st.Q(), store.Job{ID: "D1", Step: "upload", Done: 2, Total: 3, BytesDone: 4, BytesTotal: 5}, at, counted, now); err != nil {
				t.Fatal(err)
			}
			j, err := store.LastJobOf(ctx, st.Q(), "k", "S")
			if err != nil || j.ID != "D1" || j.State != "queued" || !j.NotBefore.Equal(at) || j.Stalled != []int{1, 1, 2}[i] ||
				j.Step != "upload" || j.Done != 2 || j.Total != 3 || j.BytesDone != 4 || j.BytesTotal != 5 || string(j.Result) != `{"a":1}` {
				t.Fatalf("round %d: %+v %v", i, j, err)
			}
		}
		if ok, err := store.ClaimJob(ctx, st.Q(), "D1", "r", now); err != nil || !ok {
			t.Fatal(ok, err)
		}
		j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), "D1")
		if err != nil || !j.NotBefore.IsZero() || j.Stalled != 3 {
			t.Fatalf("claimed: %+v %v", j, err)
		}
		if _, err := store.LastJobOf(ctx, st.Q(), "k", "nobody"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		withDear(t, st, []string{"enable_seqscan", "enable_sort"}, func(q store.Q) {
			plan := explain(t, st, q, `SELECT id FROM jobs WHERE subject = ? AND subject <> '' AND kind = ? ORDER BY created DESC, id DESC LIMIT 1`, "S", "k")
			if !strings.Contains(plan, "jobs_subject") {
				t.Errorf("the last job of a subject does not read jobs_subject:\n%s", plan)
			}
		})
	})
}

func TestJobsUnderWay(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		did := []byte(`{"pushing":"abc"}`)
		for i, j := range []store.Job{
			{Kind: "a", State: "queued", Result: did}, {Kind: "b", State: "running", Result: did},
			{Kind: "a", State: "queued"}, {Kind: "a", State: "done", Result: did}, {Kind: "c", State: "running", Result: did},
		} {
			j.ID, j.Created = fmt.Sprintf("J%d", i), now
			insertJob(t, st, j)
		}
		l, err := store.JobsUnderWay(ctx, st.Q(), "a", "b")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, j := range l {
			got[j.ID] = string(j.Result)
		}
		if len(got) != 2 || got["J0"] != string(did) || got["J1"] != string(did) {
			t.Fatalf("%v", got)
		}
	})
}
