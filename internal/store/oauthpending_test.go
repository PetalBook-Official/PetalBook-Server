package store_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// An approval nothing has redeemed is swept when its code has expired.
func TestAnApprovalNobodyRedeemedIsSwept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		mkUser(t, st, "A", "a", "member")
		now := time.Now().Truncate(time.Millisecond)
		g := store.OAuthGrant{ID: "G1", UserID: "A", TenantID: store.DefaultTenantID, ClientID: "c", ClientName: "n", Access: "read", Resource: "r",
			Created: now, LastUsed: now, PendingUntil: now.Add(time.Minute), Spaces: []store.TokenSpace{{ID: "S"}}}
		if err := store.InsertOAuthGrant(ctx, st.Q(), g); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetOAuthGrant(ctx, st.Q(), "G1"); err != store.ErrNotFound {
			t.Fatal("an approval is read as a grant:", err)
		}
		if n, err := store.DeletePendingOAuthGrants(ctx, st.Q(), now); err != nil || n != 0 {
			t.Fatal(n, err)
		}
		if ok, err := store.RedeemOAuthGrant(ctx, st.Q(), "G1", "h", now.Add(2*time.Minute)); err != nil || ok {
			t.Fatal("redeemed after the code's life", err)
		}
		if n, err := store.DeletePendingOAuthGrants(ctx, st.Q(), now.Add(time.Minute)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	})
}
