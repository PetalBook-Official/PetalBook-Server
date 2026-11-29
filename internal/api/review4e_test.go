package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// A new space is made in the organisation the person can create one in: a viewer of A who is a member of B lands
// in B (the same acting tenant the space is created in decides the permission, the quota and the answer).
func TestASpaceIsMadeWhereThePersonMayMakeOne(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		c := f.addToA(t, "vb")
		id := mustUserID(t, a, "vb")
		ctx := context.Background()
		if err := store.SetMembershipRole(ctx, a.st.Q(), f.tenA, id, "viewer", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMembership(ctx, a.st.Q(), store.NewMembership{Tenant: f.tenB, User: id, Role: "member", Via: store.ViaAdmin, Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(id)
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "Made by a viewer of A"}).want(t, 201, "").body["id"].(string)
		var tenant string
		if err := a.st.Q().QueryRow(ctx, `SELECT tenant_id FROM spaces WHERE id = ?`, sid).Scan(&tenant); err != nil {
			t.Fatal(err)
		}
		if tenant != f.tenB {
			t.Fatalf("the space is in %s, want B (%s)", tenant, f.tenB)
		}
	})
}
