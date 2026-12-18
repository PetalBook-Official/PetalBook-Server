package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Jobs made in one second, as a batch of invitations or a frozen test clock
// does, must not meet on jobs.id.
func TestJobsMadeInOneSecondDoNotCollide(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
		for i := range 20000 {
			j := store.Job{ID: store.NewJobID(now), TenantID: store.DefaultTenantID, Kind: "welcome.copy", Created: now}
			if err := store.InsertJob(ctx, st.Q(), j); err != nil {
				t.Fatalf("job %d (%s): %v", i, j.ID, err)
			}
		}
	})
}

// Job ids sort by creation time, and are made of letters and digits only.
func TestJobIDsSortByAgeAndAreURLSafe(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	a, b := store.NewJobID(t0), store.NewJobID(t0.Add(time.Second))
	if a >= b {
		t.Fatalf("%s should sort before %s", a, b)
	}
	for _, c := range a {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'Z') {
			t.Fatalf("%q in %s", c, a)
		}
	}
}
