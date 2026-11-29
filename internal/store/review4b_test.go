package store_test

import (
	"errors"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The last administrator that a tenant keeps is an enabled one: a second administrator whose account is disabled
// is none to keep.
func TestADisabledAdministratorIsNotTheOneKept(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ids := orgWithPeople(t, st, tenB, 2)
		x, y := ids[0], ids[1]
		for _, id := range ids {
			if _, err := add(st, tenB, id, "admin", "invite", nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, y); err != nil {
			t.Fatal(err)
		}
		member := "member"
		change := store.MembershipChange{Role: &member, KeepAdmin: true}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, x, change); !errors.Is(err, store.ErrLastAdmin) {
			t.Fatalf("demoting the one enabled administrator: %v", err)
		}
		if err := store.RemoveMembershipKeeping(ctx, st.Q(), tenB, x, true); !errors.Is(err, store.ErrLastAdmin) {
			t.Fatalf("removing the one enabled administrator: %v", err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE users SET disabled = 0 WHERE id = ?`, y); err != nil {
			t.Fatal(err)
		}
		if err := store.ChangeMembership(ctx, st.Q(), tenB, x, change); err != nil {
			t.Fatalf("with another enabled administrator: %v", err)
		}
	})
}
