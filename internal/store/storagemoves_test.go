package store_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The mode a space is stored in (3.6, docs/api.md "When the mode changes"):
// spaces.storage_mode and storage_target follow the content remote the way
// location does, and the list of the spaces that are not where new ones go is
// one query over the index (tenant, mode, target, id).

func modeOfSpace(t *testing.T, st *store.Store, id string) (string, string) {
	t.Helper()
	m, tg, err := store.GetSpaceMode(ctx, st.Q(), id)
	if err != nil {
		t.Fatal(err)
	}
	return m, tg
}

func putTargetRemote(t *testing.T, st *store.Store, space, target string) {
	t.Helper()
	if err := store.PutRemote(ctx, st.Q(), store.Remote{SpaceID: space, URL: "https://git.example/" + space + ".git", Branch: "main", CredType: "token", State: "ok", TargetID: target, Updated: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestTheModeOfASpaceFollowsItsRemote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeServer || tg != "" {
			t.Fatalf("a space without a remote: %q %q", m, tg)
		}
		putRemote(t, st, "Sa", "ok")
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeOwn || tg != "" {
			t.Fatalf("a remote of its own: %q %q", m, tg)
		}
		putTargetRemote(t, st, "Sa", "T1")
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeTenant || tg != "T1" {
			t.Fatalf("a remote made at a target: %q %q", m, tg)
		}
		putTargetRemote(t, st, "Sa", "T2")
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeTenant || tg != "T2" {
			t.Fatalf("another target: %q %q", m, tg)
		}
		consistent(t, st)
		// A column that drifted is put right by the daily recount.
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET storage_mode = 'server', storage_target = '' WHERE id = 'Sa'`); err != nil {
			t.Fatal(err)
		}
		if n, err := st.RecountUsage(ctx); err != nil || n == 0 {
			t.Fatalf("the recount found nothing to correct: %d %v", n, err)
		}
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeTenant || tg != "T2" {
			t.Fatalf("after the recount: %q %q", m, tg)
		}
		if err := store.DeleteRemote(ctx, st.Q(), "Sa", store.RoleContent); err != nil {
			t.Fatal(err)
		}
		if m, tg := modeOfSpace(t, st, "Sa"); m != store.ModeServer || tg != "" {
			t.Fatalf("a space whose remote went: %q %q", m, tg)
		}
		consistent(t, st)
	})
}

func moveIDs(l []store.StorageMove) string {
	var s []string
	for _, m := range l {
		s = append(s, m.SpaceID)
	}
	return strings.Join(s, ",")
}

func TestTheMovesListIsTheSpacesNotWhereNewOnesGo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		q := st.Q()
		for _, id := range []string{"S1", "S2", "S3", "S4"} {
			if err := store.InsertSpace(ctx, q, tenA, id, "Space "+id, "", "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.InsertSpace(ctx, q, tenA, "SP", "Personal", "Ua", "", store.AttachmentsGit, now); err != nil { // a personal space
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, q, tenB, "SB", "Other tenant", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		// Sa and S1 on the server, S2 of its own, S3 at T1, S4 at T2; SB is another tenant's.
		putRemote(t, st, "S2", "ok")
		putTargetRemote(t, st, "S3", "T1")
		putTargetRemote(t, st, "S4", "T2")
		putRemote(t, st, "SB", "ok")

		list := func(f store.StorageMoveFilter) string {
			t.Helper()
			f.Tenant = tenA
			var all []store.StorageMove
			for {
				rows, next, err := store.ListStorageMoves(ctx, q, f)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, rows...)
				if next == "" {
					return moveIDs(all)
				}
				f.After = next
			}
		}
		// The order is the index's: mode, target, id.
		// New spaces go to T1: all but the one at T1 (and the personal space, and another tenant's).
		if got := list(store.StorageMoveFilter{Mode: "tenant", Target: "T1", Limit: 2}); got != "S2,S1,Sa,S4" {
			t.Fatalf("effective tenant at T1: %s", got)
		}
		// New spaces go to the server: the ones that follow a remote, whatever the target.
		if got := list(store.StorageMoveFilter{Mode: "server", Limit: 10}); got != "S2,S3,S4" {
			t.Fatalf("effective server: %s", got)
		}
		if got := list(store.StorageMoveFilter{Mode: "own", Limit: 1}); got != "S1,Sa,S3,S4" {
			t.Fatalf("effective own, a page at a time: %s", got)
		}
		// ?mode= is the mode a space is in now.
		if got := list(store.StorageMoveFilter{Mode: "tenant", Target: "T1", From: "own"}); got != "S2" {
			t.Fatalf("from own: %s", got)
		}
		if got := list(store.StorageMoveFilter{Mode: "tenant", Target: "T1", From: "tenant"}); got != "S4" {
			t.Fatalf("from tenant: %s", got)
		}
		// A page says where the next begins, and the last says nothing.
		rows, next, err := store.ListStorageMoves(ctx, q, store.StorageMoveFilter{Tenant: tenA, Mode: "server", Limit: 2})
		if err != nil || len(rows) != 2 || next != "tenant|T1|S3" {
			t.Fatalf("%v %q %v", moveIDs(rows), next, err)
		}
		rows, next, err = store.ListStorageMoves(ctx, q, store.StorageMoveFilter{Tenant: tenA, Mode: "server", Limit: 2, After: next})
		if err != nil || moveIDs(rows) != "S4" || next != "" {
			t.Fatalf("%v %q %v", moveIDs(rows), next, err)
		}
		// What it says of each.
		rows, _, _ = store.ListStorageMoves(ctx, q, store.StorageMoveFilter{Tenant: tenA, Mode: "server", From: "tenant"})
		if len(rows) != 2 || rows[0].Mode != "tenant" || rows[0].Target != "T1" || rows[0].Name != "Space S3" {
			t.Fatalf("%+v", rows)
		}
	})
}

// The list is read from the index (tenant, mode, target, id), not by walking the
// tenant's spaces.
func TestTheMovesListUsesItsIndex(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		withDearScans(t, st, func(q store.Q) {
			for name, c := range map[string]struct {
				sql  string
				args []any
			}{
				"another mode": {`SELECT id FROM spaces WHERE tenant_id = ? AND personal_of IS NULL AND (storage_mode, storage_target, id) > (?, ?, ?) AND storage_mode IN (?, ?) ORDER BY storage_mode, storage_target, id LIMIT ?`, []any{tenA, "", "", "", "own", "tenant", 51}},
				"another target": {`SELECT id FROM spaces WHERE tenant_id = ? AND personal_of IS NULL AND (storage_mode, storage_target, id) > (?, ?, ?) AND (storage_mode IN (?, ?) OR (storage_mode = ? AND (storage_target < ? OR storage_target > ?))) ORDER BY storage_mode, storage_target, id LIMIT ?`,
					[]any{tenA, "", "", "", "server", "own", "tenant", "T1", "T1", 51}},
			} {
				if plan := explain(t, st, q, c.sql, c.args...); !strings.Contains(plan, "spaces_storage") {
					t.Errorf("%s does not read spaces_storage:\n%s", name, plan)
				}
			}
		})
	})
}
