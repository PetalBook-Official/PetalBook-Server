package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A person's use of exports is read from the index jobs_made_by, not from a scan of the jobs.
func TestAPersonsExportUseIsReadFromItsIndex(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	ctx := context.Background()
	rows, err := st.Q().Query(ctx, `EXPLAIN QUERY PLAN SELECT state, COUNT(*), COALESCE(SUM(bytes_done), 0) FROM jobs WHERE made_by = ? AND kind = 'export' AND capacity = ?
		AND (state IN ('queued', 'running') OR (state = 'done' AND (expires = 0 OR expires >= ?))) GROUP BY state`, "someone", store.MemberCapacity, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "jobs_made_by") {
		t.Fatalf("the plan does not use jobs_made_by: %v", plan)
	}
	// And the function itself runs.
	if _, err := store.MemberExportUseOf(ctx, st.Q(), "someone", time.Now()); err != nil {
		t.Fatal(err)
	}
}

// An organisation's use of console archives is read from the index jobs_tenant.
func TestAnOrganisationsArchiveUseIsReadFromItsIndex(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	ctx := context.Background()
	rows, err := st.Q().Query(ctx, `EXPLAIN QUERY PLAN SELECT state, COUNT(*) FROM jobs WHERE tenant_id = ? AND kind = 'export' AND capacity <> ?
		AND (state IN ('queued', 'running') OR (state = 'done' AND (expires = 0 OR expires >= ?))) GROUP BY state`, "t", store.MemberCapacity, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "jobs_tenant") {
		t.Fatalf("the plan does not use jobs_tenant: %v", plan)
	}
	if _, err := store.AdminExportUseOf(ctx, st.Q(), "t", time.Now()); err != nil {
		t.Fatal(err)
	}
}
