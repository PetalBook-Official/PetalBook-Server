package store_test

import (
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Batch after batch gives every idle space once: also those last used in the
// same moment, and those that never were.
func TestTheIdleSpacesAreListedBatchAfterBatch(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for id, used := range map[string]int64{"A": 0, "B": 0, "C": 0, "D": t0.UnixMilli(), "E": t0.UnixMilli(), "F": t0.UnixMilli(), "G": t0.UnixMilli() + 1} {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, t0); err != nil {
				t.Fatal(err)
			}
			if err := store.PutRemote(ctx, q, store.Remote{SpaceID: id, URL: "https://example.test/" + id + ".git", Branch: "main", CredType: "token", State: store.RemoteOK, Updated: t0}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Exec(ctx, `UPDATE spaces SET last_used = ? WHERE id = ?`, used, id); err != nil {
				t.Fatal(err)
			}
		}
		for _, tenant := range []string{"", store.DefaultTenantID} {
			for _, limit := range []int{1, 2, 3, 7} {
				f := store.IdleQuery{Before: t0.Add(time.Hour), ProtectBefore: t0.Add(time.Hour), TenantID: tenant, Limit: limit}
				var got []string
				for range 10 {
					cs, err := store.IdleSpaces(ctx, q, f)
					if err != nil {
						t.Fatal(err)
					}
					for _, c := range cs {
						got = append(got, c.ID)
					}
					if len(cs) == 0 {
						break
					}
					f.After = &cs[len(cs)-1]
				}
				if fmt.Sprint(got) != "[A B C D E F G]" {
					t.Fatalf("%d at a time: %v", limit, got)
				}
			}
		}
	})
}
