package jobs

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// On a restored site the jobs that came with the backup, queued or cut off while they
// ran, are left as they are until it is released; a job asked for since runs.
func TestTheJobsOfABackupWaitForTheRelease(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		clk := &clock{t: time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)}
		restored := clk.Now()
		for id, state := range map[string]string{"queued": store.JobQueued, "cut": store.JobRunning} {
			if _, err := st.Q().Exec(ctx, `INSERT INTO jobs(id, tenant_id, kind, state, created, updated) VALUES (?, ?, 'test', ?, ?, ?)`,
				id, store.DefaultTenantID, state, restored.Add(-time.Hour).UnixMilli(), restored.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.StartHold(ctx, store.Hold{Since: restored, Backup: restored}); err != nil {
			t.Fatal(err)
		}
		k := newKind(Bulk)
		for _, id := range []string{"queued", "cut", "new"} {
			close(k.gate(id))
		}
		r := New(Options{Store: st, Now: clk.Now, ID: "test", Sleep: func(time.Duration) {}})
		t.Cleanup(r.Close)
		r.Register("test", k)
		r.Start()
		if _, err := r.Enqueue(ctx, store.Job{ID: "new", TenantID: store.DefaultTenantID, Kind: "test", Total: 1}); err != nil {
			t.Fatal(err)
		}
		next := func() string {
			select {
			case j := <-k.ended:
				return j.ID
			case <-time.After(10 * time.Second):
				t.Fatal("no job ended")
				return ""
			}
		}
		if id := next(); id != "new" {
			t.Fatalf("%s ran on a held site", id)
		}
		for id, want := range map[string]string{"queued": store.JobQueued, "cut": store.JobRunning} {
			if j, err := store.GetJob(ctx, st.Q(), store.AllTenants(), id); err != nil || j.State != want || k.runsOf(id) != 0 {
				t.Fatalf("%s: %+v, %v, ran %d times", id, j, err, k.runsOf(id))
			}
		}
		if ok, err := st.ReleaseHold(ctx, false, clk.Now()); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		next()
		next()
		if k.runsOf("queued") != 1 || k.runsOf("cut") != 1 {
			t.Fatalf("queued ran %d times, cut %d times", k.runsOf("queued"), k.runsOf("cut"))
		}
	})
}
