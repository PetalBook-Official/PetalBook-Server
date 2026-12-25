package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// An export shows its state to whoever may see it; its progress (counts, bytes, a bar) and how it
// waits are the site administrators' alone, also when one looks at a single tenant. Enforced here,
// not in the page.

func rfc3339Of(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// exportsSettled waits until the exports the fixture started have ended, so that the ones a test inserts are all
// that is queued or running.
func exportsSettled(t *testing.T, c *client) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		for _, it := range c.do("GET", "/api/admin/exports", nil).want(t, 200, "").body["items"].([]any) {
			if st := it.(map[string]any)["state"]; st == "queued" || st == "running" {
				busy = true
			}
		}
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the exports of the fixture did not end")
}

func zeroProgress(t *testing.T, who string, e map[string]any) {
	t.Helper()
	for _, k := range []string{"total", "done", "bytesDone", "bytesTotal", "bytes"} {
		if v, ok := e[k]; ok && v != float64(0) {
			t.Errorf("%s sees %s = %v of an export that is not made", who, k, v)
		}
	}
	if _, ok := e["detail"]; ok {
		t.Errorf("%s sees the detail of an export: %v", who, e["detail"])
	}
}

func TestOnlyASiteAdministratorSeesTheProgressOfAnExport(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		exportsSettled(t, f.root)
		admA := f.userAdmA(t, a)
		started := a.clock.Now()
		running := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA),
			State: store.JobRunning, Total: 4, Done: 2, BytesDone: 900, Attempt: 2, Started: started, Progressed: started.Add(30 * time.Second)})
		// A job that has been claimed was last updated after it was created.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE jobs SET updated = updated + 10000 WHERE id = ?`, running); err != nil {
			t.Fatal(err)
		}
		// Each job is asked at its own time: the order of the queue is the order of Created.
		a.clock.Advance(time.Second)
		// (Not to be started yet, or the queue takes it before it is looked at.)
		queued := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, MadeByName: "adm-a", Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobQueued,
			NotBefore: a.clock.Now().Add(24 * time.Hour)})
		a.clock.Advance(time.Second)
		mine := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, MadeByName: "mem-a", Capacity: store.MemberCapacity, Params: memberParams(f.spaceA),
			State: store.JobRunning, Total: 3, Done: 1, BytesDone: 500, Attempt: 1, Started: started})

		for name, extra := range map[string][]string{"the site administrator": nil, "the site administrator in a tenant": {scopeHeader, "tenant:" + f.tenA}} {
			row := exportRow(t, f.root, running)
			if len(extra) > 0 {
				row = nil
				for _, it := range f.root.do("GET", "/api/admin/exports", nil, extra...).want(t, 200, "").body["items"].([]any) {
					if r := it.(map[string]any); r["id"] == running {
						row = r
					}
				}
			}
			if row == nil || row["state"] != "running" || row["total"] != float64(4) || row["done"] != float64(2) || row["bytesDone"] != float64(900) {
				t.Fatalf("%s does not see the progress: %v", name, row)
			}
			d, _ := row["detail"].(map[string]any)
			if d == nil || d["attempt"] != float64(2) || d["started"] == "" || d["progressed"] != rfc3339Of(started.Add(30*time.Second)) {
				t.Fatalf("%s: detail of a running export: %v", name, row["detail"])
			}
		}
		q := exportRow(t, f.root, queued)
		w, _ := q["detail"].(map[string]any)["waiting"].(map[string]any)
		if w == nil || w["ahead"] != float64(1) || w["paused"] != "" {
			t.Fatalf("the queued export waits behind the running one: %v", q["detail"])
		}

		// A tenant's administrator sees the state and nothing more.
		for _, id := range []string{running, queued} {
			row := exportRow(t, f.admA, id)
			if row == nil {
				t.Fatalf("the tenant's administrator does not see %s", id)
			}
			zeroProgress(t, "a tenant administrator", row)
		}
		if row := exportRow(t, f.admA, running); row["state"] != "running" {
			t.Fatalf("the state is still told: %v", row)
		}
		// The same through the jobs.
		j := f.admA.do("GET", "/api/admin/jobs/"+running, nil).want(t, 200, "").body["job"].(map[string]any)
		zeroProgress(t, "a tenant administrator (job)", j)
		if j["state"] != "running" {
			t.Fatalf("%v", j)
		}
		for _, it := range f.admA.do("GET", "/api/admin/jobs?kind=export", nil).want(t, 200, "").body["items"].([]any) {
			zeroProgress(t, "a tenant administrator (jobs)", it.(map[string]any))
		}
		sj := f.root.do("GET", "/api/admin/jobs/"+running, nil).want(t, 200, "").body["job"].(map[string]any)
		if sj["total"] != float64(4) || sj["bytesDone"] != float64(900) {
			t.Fatalf("the site administrator does not see the job's progress: %v", sj)
		}

		// The job's times are the site's too while it is made: a tenant administrator gets the creation time as `updated`.
		if j["updated"] != j["created"] {
			t.Fatalf("a tenant administrator reads when the export last moved: %v", j)
		}
		if sj["updated"] == sj["created"] {
			t.Fatalf("the site administrator reads the job's own times: %v", sj)
		}

		// The person sees the state of their own, and no bytes.
		r := myExport(t, f.memA, mine)
		if r["state"] != "running" || r["bytes"] != float64(0) {
			t.Fatalf("the person's export: %v", r)
		}
		zeroProgress(t, "the person", r)
		for _, it := range f.memA.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any) {
			zeroProgress(t, "the person (list)", it.(map[string]any))
		}
	})
}

// A ready export keeps its size for everyone: that is not progress.
func TestAReadyExportKeepsItsSizeForEveryone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		exportsSettled(t, f.root)
		id := a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userAdmA(t, a), Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobDone, Total: 1, Done: 1, BytesDone: 321, Expires: a.clock.Now().Add(time.Hour)})
		for name, c := range map[string]*client{"site": f.root, "tenant": f.admA} {
			if row := exportRow(t, c, id); row == nil || row["state"] != "ready" || row["bytes"] != float64(321) {
				t.Fatalf("%s: %v", name, row)
			}
			if _, ok := exportRow(t, c, id)["detail"]; ok {
				t.Fatalf("%s: a ready export has no detail", name)
			}
			j := c.do("GET", "/api/admin/jobs/"+id, nil).want(t, 200, "").body["job"].(map[string]any)
			if j["bytesDone"] != float64(321) {
				t.Fatalf("%s: the job keeps the final size: %v", name, j)
			}
		}
	})
}

// An export waits in the lane of its own kind: a person's exports have a slot and the administration's another, so
// what is ahead of one is counted in its lane only, and the order is the order of creation.
func TestWhatIsAheadOfAnExportIsCountedInItsOwnLane(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		exportsSettled(t, f.root)
		admA := f.userAdmA(t, a)
		later := a.clock.Now().Add(time.Hour) // none starts while they are counted
		var admin []string
		for i := 0; i < 3; i++ {
			a.clock.Advance(time.Second)
			admin = append(admin, a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: admA, Capacity: "tenant_admin", Params: adminParams(f.spaceA), State: store.JobQueued, NotBefore: later}))
			a.clock.Advance(time.Second)
			a.insertJob(t, store.Job{TenantID: f.tenA, MadeBy: f.userA, Capacity: store.MemberCapacity, Params: memberParams(f.spaceA), State: store.JobQueued, NotBefore: later})
		}
		for i, id := range admin {
			w := exportRow(t, f.root, id)["detail"].(map[string]any)["waiting"].(map[string]any)
			if w["ahead"] != float64(i) {
				t.Fatalf("export %d of the administration has %v ahead, want %d: %v", i, w["ahead"], i, w)
			}
		}
	})
}

// The history of a space is taken by a holder of the export key across the whole site, as before: acting inside one
// tenant does not widen it.
func TestAnExportOfTheHistoryStaysWithTheSitesAdministratorWhoHoldsTheKeyAcrossTheSite(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		exportsSettled(t, f.root)
		body := map[string]any{"spaces": []string{f.spaceA}, "history": true}
		f.admA.do("POST", "/api/admin/exports", body).want(t, 403, "forbidden")
		in := []string{scopeHeader, "tenant:" + f.tenA}
		f.root.do("POST", "/api/admin/exports", body, in...).want(t, 403, "forbidden")
		if r := f.root.do("POST", "/api/admin/exports", body); r.body["error"] == "forbidden" {
			t.Fatalf("at the site the history is refused too: %d %v", r.code, r.body)
		}
	})
}
