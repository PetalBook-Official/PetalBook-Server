package store_test

import (
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The owners told about a space are its owners by membership and the people of
// the groups that own it, each once, and only those who are not disabled and
// stand in the space's organisation.
func TestActiveOwnersAreTheOwnersByMembershipAndByGroup(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		q := st.Q()
		now := time.Now()
		for _, id := range []string{"Ug", "Uoff", "Ued"} {
			if err := storetest.InsertUserIn(ctx, q, store.User{ID: id, Username: "u-" + id, Name: id, Role: "member", Created: now}, tenB); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.AddMember(ctx, q, "Sb", "Ub", "owner", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, q, "Sb", "Ued", "editor", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddSpaceGroup(ctx, q, "Sb", "Gb", "owner", now); err != nil {
			t.Fatal(err)
		}
		// In the owning group: an owner by membership too (told once), a person
		// only through the group, and a disabled one.
		for _, u := range []string{"Ub", "Ug", "Uoff"} {
			if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, created) VALUES ('Gb', ?, ?)`, u, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetDisabled(ctx, q, "Uoff", true); err != nil {
			t.Fatal(err)
		}
		got, err := store.ActiveOwners(ctx, q, "Sb")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, []string{"Ub", "Ug"}) {
			t.Fatalf("told %v", got)
		}
		// Taken out of the organisation: no longer told, though still in the group.
		if err := store.RemoveMembership(ctx, q, tenB, "Ug"); err != nil {
			t.Fatal(err)
		}
		if got, err := store.ActiveOwners(ctx, q, "Sb"); err != nil || !slices.Equal(got, []string{"Ub"}) {
			t.Fatalf("told %v %v", got, err)
		}
	})
}
