package store_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Adding an owner, a transfer and a change of someone's role to viewer take
// their locks in one order (the space, then the person), so they never
// deadlock on PostgreSQL, however they interleave; a viewer is never left an
// owner, whichever wins.
func TestOwnerChangesAndRoleChangesNeverDeadlock(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U-u", "u", "member")
		mkUser(t, st, "U-v", "v", "member")
		now := time.Now()
		for i := 0; i < 25; i++ {
			sid := fmt.Sprintf("SLOCK%05d", i)
			mkSpace(t, st, sid, sid)
			if err := store.SetRole(ctx, st.Q(), "U-u", "member"); err != nil {
				t.Fatal(err)
			}
			run := []func() error{
				func() error {
					return st.Tx(ctx, func(q store.Q) error { return store.AddMember(ctx, q, sid, "U-u", "owner", now) })
				},
				func() error {
					return st.Tx(ctx, func(q store.Q) error {
						if err := store.LockSpace(ctx, q, sid); err != nil {
							return err
						}
						_, err := store.TransferOwnership(ctx, q, sid, "U-v", now, false)
						return err
					})
				},
				func() error {
					return st.Tx(ctx, func(q store.Q) error {
						owned, err := store.OwnedSharedSpaces(ctx, q, "U-u", store.DefaultTenantID)
						if err != nil {
							return err
						}
						if len(owned) > 0 {
							return nil // owns one: not made a viewer
						}
						return store.SetRole(ctx, q, "U-u", "viewer")
					})
				},
			}
			errs := make([]error, len(run))
			var wg sync.WaitGroup
			for j, f := range run {
				wg.Add(1)
				go func() { defer wg.Done(); errs[j] = f() }()
			}
			wg.Wait()
			for j, err := range errs {
				if err != nil && !errors.Is(err, store.ErrViewerOwner) {
					t.Fatalf("round %d, change %d: %v", i, j, err)
				}
			}
			// Whoever won, a viewer owns nothing.
			var n int
			if err := st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM space_members m JOIN spaces s ON s.id = m.space_id JOIN users u ON u.id = m.user_id
				WHERE m.space_id = ? AND m.role = 'owner' AND EXISTS (SELECT 1 FROM tenant_members t WHERE t.tenant_id = s.tenant_id AND t.user_id = u.id AND t.role = 'viewer')`, sid).Scan(&n); err != nil || n != 0 {
				t.Fatalf("round %d: %d viewer owners, %v", i, n, err)
			}
		}
	})
}
