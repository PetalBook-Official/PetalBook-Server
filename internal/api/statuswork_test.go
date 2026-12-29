package api_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/periodic"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

const workPath = "/api/admin/status/work"

func byKey(list any, key string) map[string]any {
	for _, x := range asList(list) {
		if m := x.(map[string]any); m["key"] == key {
			return m
		}
	}
	return nil
}

func workKinds(body map[string]any) (out []string) {
	for _, x := range asList(body["attention"].(map[string]any)["items"]) {
		m := x.(map[string]any)
		s := m["kind"].(string)
		if k, _ := m["key"].(string); k != "" {
			s += ":" + k
		}
		out = append(out, s)
	}
	return out
}

// workJob writes a job's row. Its kind has no handler or its time has not come, so that nothing runs it.
func workJob(t *testing.T, a *acc, id, tenant, kind, state string, at, notBefore time.Time, subject string) {
	t.Helper()
	nb := int64(0)
	if !notBefore.IsZero() {
		nb = notBefore.UnixMilli()
	}
	if _, err := a.st.Q().Exec(context.Background(), `INSERT INTO jobs(id, tenant_id, kind, subject, state, failed, error, created, updated, not_before) VALUES (?, ?, ?, ?, ?, '[]', ?, ?, ?, ?)`,
		id, tenant, kind, subject, state, map[bool]string{true: "it broke", false: ""}[state == "failed"], at.UnixMilli(), at.UnixMilli(), nb); err != nil {
		t.Fatal(err)
	}
}

func TestTheWorkOfTheServer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		waitPurges(t, a)
		now := a.clock.Now()
		b := f.root.do("GET", workPath, nil).want(t, 200, "").body
		if len(workKinds(b)) != 0 {
			t.Fatalf("a quiet server needs a look: %v", workKinds(b))
		}
		var keys []string
		for _, q := range asList(b["queues"]) {
			keys = append(keys, q.(map[string]any)["key"].(string))
		}
		if !slices.Equal(keys, []string{"mail", "connect", "changes", "exports", "recycle", "other", "restores", "indexes"}) {
			t.Fatalf("%v", keys)
		}

		// A kind nobody here knows is counted with the server's own; Apple's is not counted at all.
		workJob(t, a, "Jw1", f.tenB, "future.kind", "queued", now.Add(-3*time.Hour), time.Time{}, "")
		workJob(t, a, "Jw2", f.tenB, "future.kind", "queued", now.Add(-9*time.Hour), now.Add(time.Hour), "")
		workJob(t, a, "Jw3", f.tenB, "bulk", "failed", now.Add(-time.Hour), time.Time{}, "")
		workJob(t, a, "Jw4", f.tenB, "bulk", "failed", now.Add(-30*time.Hour), time.Time{}, "")
		workJob(t, a, "Jw5", f.tenB, store.JobAppleRevoke, "failed", now.Add(-time.Hour), time.Time{}, "")
		b = f.root.do("GET", workPath, nil).want(t, 200, "").body
		o := byKey(b["queues"], "other")
		if o["waiting"] != 2.0 || o["later"] != 1.0 || o["failed"] != 0.0 {
			t.Fatalf("other: %v", o)
		}
		// The one that rests does not count as waiting for long.
		if w, _ := o["waitSeconds"].(float64); w < 3*3600 || w > 3*3600+600 {
			t.Fatalf("waited %v", o["waitSeconds"])
		}
		if c := byKey(b["queues"], "changes"); c["failed"] != 1.0 || c["failedHours"] != 24.0 || c["waitSeconds"] != nil {
			t.Fatalf("changes: %v", c)
		}
		if got := workKinds(b); !slices.Equal(got, []string{"queueSlow:other", "jobsFailed"}) {
			t.Fatalf("needs a look: %v", got)
		}

		// The work done by itself.
		log := periodic.Of(a.st)
		_ = log.Run(context.Background(), "tokens", func() error { return errors.New("disk I/O error") })
		b = f.root.do("GET", workPath, nil).want(t, 200, "").body
		if p := byKey(b["periodic"], "tokens"); p["state"] != "failed" || p["error"] != "disk I/O error" || p["startedAt"] == nil || p["tookMs"] == nil {
			t.Fatalf("%v", p)
		}
		if !slices.Contains(workKinds(b), "workFailed:tokens") {
			t.Fatalf("%v", workKinds(b))
		}

		// A restored site that was not let go: what waits, waits on purpose.
		hold(t, a)
		got := workKinds(f.root.do("GET", workPath, nil).want(t, 200, "").body)
		if !slices.Contains(got, "restoreHeld") || slices.Contains(got, "queueSlow:other") {
			t.Fatalf("held: %v", got)
		}
	})
}

// What no list of jobs shows is told on the page itself, and work that is also a job says how the job went.
func TestTheWorkOfTheServerTellsOfItsOwnJobs(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		waitPurges(t, a)
		ctx, now := context.Background(), a.clock.Now()
		workJob(t, a, "Jo1", f.tenB, "assets.move", "failed", now.Add(-time.Minute), time.Time{}, "")
		workJob(t, a, "Jo2", store.DefaultTenantID, store.JobAppleRevoke, "failed", now, time.Time{}, "")
		b := f.root.do("GET", workPath, nil).want(t, 200, "").body
		if got := workKinds(b); !slices.Equal(got, []string{"serverJobsFailed"}) {
			t.Fatalf("%v", got)
		}
		if it := asList(b["attention"].(map[string]any)["items"])[0].(map[string]any); it["count"] != 1.0 || it["message"] != "it broke" {
			t.Fatalf("%v", it)
		}

		// A cleanup that has not begun is not the last one; one that could not clean a space failed.
		auto := func(id, state, failed string, created time.Time, started int64) {
			workJob(t, a, id, store.DefaultTenantID, spaces.AutoCleanKind, state, created, created.Add(time.Hour), "")
			if _, err := a.st.Q().Exec(ctx, `UPDATE jobs SET failed = ?, started = ? WHERE id = ?`, failed, started, id); err != nil {
				t.Fatal(err)
			}
		}
		old := now.Add(-30 * time.Hour)
		auto("Jo3", "done", `[{"id":"x","error":"cannot read"}]`, old, old.UnixMilli())
		auto("Jo4", "queued", "[]", now, 0)
		b = f.root.do("GET", workPath, nil).want(t, 200, "").body
		if p := byKey(b["periodic"], "autoClean"); p["state"] != "failed" || p["error"] != "cannot read" || p["late"] != true {
			t.Fatalf("%v", p)
		}
	})
}

// It is the site's alone: no organisation's administrator, no member, and not in an organisation's scope.
func TestTheWorkOfTheServerIsTheSites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.do("GET", workPath, nil).want(t, 403, "forbidden")
		f.memB.do("GET", workPath, nil).want(t, 403, "forbidden")
		a.newClient("").do("GET", workPath, nil).want(t, 401, "")
		f.root.do("GET", workPath, nil, scopeHeader, "tenant:"+f.tenB).want(t, 403, "forbidden")
	})
}

func TestTheJobsListNamesSpacesAndFindsTrouble(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		waitPurges(t, a)
		now := a.clock.Now()
		workJob(t, a, "Jn1", f.tenB, store.JobStorageMove, "failed", now, time.Time{}, f.spaceB)
		workJob(t, a, "Jn2", f.tenB, "bulk", "done", now, time.Time{}, "")
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE jobs SET failed = '[{"id":"x","error":"no"}]' WHERE id = 'Jn2'`); err != nil {
			t.Fatal(err)
		}
		rows := func(c *client) map[string]map[string]any {
			out := map[string]map[string]any{}
			for _, x := range asList(c.do("GET", "/api/admin/jobs?state=trouble", nil).want(t, 200, "").body["items"]) {
				m := x.(map[string]any)
				out[m["id"].(string)] = m
			}
			return out
		}
		site := rows(f.root)
		if len(site) != 2 || site["Jn1"]["subjectName"] == nil || site["Jn2"] == nil {
			t.Fatalf("%v", site)
		}
		if ten, _ := site["Jn1"]["tenant"].(map[string]any); ten["id"] != f.tenB || ten["name"] != "Acme" {
			t.Fatalf("whose job: %v", site["Jn1"])
		}
		// An organisation's own list does not say whose they are, and another's has none of them.
		if own := rows(f.admB); own["Jn1"]["subjectName"] == nil || own["Jn1"]["tenant"] != nil {
			t.Fatalf("%v", own)
		}
		if other := rows(f.admA); len(other) != 0 {
			t.Fatalf("%v", other)
		}
	})
}

// The name of a personal space is told only to whom may read such names.
func TestTheJobsListKeepsThePersonalSpacesName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		var id, tenant, name string
		if err := a.st.Q().QueryRow(ctx, `SELECT id, tenant_id, name FROM spaces WHERE personal_of IS NOT NULL LIMIT 1`).Scan(&id, &tenant, &name); err != nil {
			t.Fatal(err)
		}
		names, err := store.SpaceNames(ctx, a.st.Q(), store.AllTenants(), []string{id, f.spaceB}, false)
		if err != nil || names[id] != "" || names[f.spaceB] == "" {
			t.Fatal(names, err)
		}
		if names, err = store.SpaceNames(ctx, a.st.Q(), store.AllTenants(), []string{id}, true); err != nil || names[id] != name {
			t.Fatal(names, err)
		}
		// Nor is a space's name told in the scope of an organisation it is not in.
		if names, err = store.SpaceNames(ctx, a.st.Q(), store.InTenant(f.tenA), []string{f.spaceB}, true); err != nil || len(names) != 0 {
			t.Fatal(names, err)
		}
	})
}
