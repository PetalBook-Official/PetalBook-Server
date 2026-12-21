package store_test

import (
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Jobs made in one second, as a batch of invitations or a frozen test clock
// does, must not meet on jobs.id. With the 20 random bits of a page id, 6000
// jobs in one transaction collide with a probability of 1 - e^-17.
func TestJobsMadeInOneSecondDoNotCollide(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
		err := st.Tx(ctx, func(q store.Q) error {
			for i := range 6000 {
				j := store.Job{ID: store.NewJobID(now), TenantID: store.DefaultTenantID, Kind: "welcome.copy", Created: now}
				if err := store.InsertJob(ctx, q, j); err != nil {
					return fmt.Errorf("job %d (%s): %w", i, j.ID, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// A million ids of one second are all different.
func TestNewRowIDIsUniqueWithinASecond(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	seen := make(map[string]struct{}, 1_000_000)
	for i := range 1_000_000 {
		id := store.NewRowID(now)
		if _, dup := seen[id]; dup {
			t.Fatalf("id %s repeated at call %d", id, i)
		}
		seen[id] = struct{}{}
	}
}

// Row ids, job ids among them, sort by creation time, and are made of letters
// and digits only.
func TestRowIDsSortByAgeAndAreURLSafe(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	a, b := store.NewRowID(t0), store.NewJobID(t0.Add(time.Second))
	if a >= b {
		t.Fatalf("%s should sort before %s", a, b)
	}
	for _, c := range a {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z') {
			t.Fatalf("%q in %s", c, a)
		}
	}
}
