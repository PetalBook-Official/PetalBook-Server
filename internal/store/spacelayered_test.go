package store_test

import (
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A deleted space leaves no setting of its own behind.
func TestASpacesSettingsGoWithIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkSpace(t, st, "S1", "one")
		mkSpace(t, st, "S2", "two")
		for _, id := range []string{"S1", "S2"} {
			if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: store.LayeredSpace, LayerID: id, Key: "thirdParty.access", Value: `"off"`}); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Tx(ctx, func(q store.Q) error { _, err := store.DeleteSpace(ctx, q, store.AllTenants(), "S1"); return err }); err != nil {
			t.Fatal(err)
		}
		rows, err := store.ListLayeredLayer(ctx, st.Q(), store.LayeredSpace)
		if err != nil || len(rows) != 1 || rows[0].LayerID != "S2" {
			t.Fatalf("%+v %v", rows, err)
		}
	})
}
