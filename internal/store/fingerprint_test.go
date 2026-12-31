package store_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What a person changes moves a space's fingerprint; what the server records by
// itself does not.
func TestASpaceFingerprintFollowsWhatAPersonChanges(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		q := st.Q()
		mkSpace(t, st, "S1", "One")
		print := func() string {
			t.Helper()
			fp, err := store.SpaceFingerprints(ctx, q, store.AllTenants(), []string{"S1"})
			if err != nil || fp["S1"] == "" {
				t.Fatal(fp, err)
			}
			return fp["S1"]
		}
		if _, err := q.Exec(ctx, `INSERT INTO tenants(id, slug, name, name_key, created, updated) VALUES ('T000000002', 'other', 'Other', 'other', 0, 0)`); err != nil {
			t.Fatal(err)
		}
		was := print()
		if err := store.SetSpaceCache(ctx, q, "S1", store.CacheFull); err != nil {
			t.Fatal(err)
		}
		if got := print(); got != was {
			t.Fatalf("the record of the copy moved it: %q, then %q", was, got)
		}
		for _, set := range []string{"tenant_id = 'T000000002'", "disabled = 1", "storage_mode = 'tenant'", "storage_target = 'T1'", "pinned = 1", "exempt = 1"} {
			if _, err := q.Exec(ctx, `UPDATE spaces SET `+set+` WHERE id = 'S1'`); err != nil {
				t.Fatal(set, err)
			}
			got := print()
			if got == was {
				t.Fatalf("%s left it as %q", set, got)
			}
			was = got
		}
	})
}
