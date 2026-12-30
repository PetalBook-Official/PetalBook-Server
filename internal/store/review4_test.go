package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A personal space, which lives in the personal home, is shared only with people who share an active
// organisation with its owner, or, when the owner is in none, with another person of the home. The owner and the
// server's administrators are exempt (docs/api.md, "Data isolation, updated").
func TestAPersonalSpaceIsSharedOnlyWithThoseWhoShareAnOrganisationWithItsOwner(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st) // Ua in A, Ub in B
		now := time.Now()
		q := st.Q()
		mk := func(id string) {
			if err := store.InsertUser(ctx, q, store.User{ID: id, Username: id, Name: id, Role: "member", Created: now}); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"Dual", "Home1", "Home2"} {
			mk(id)
		}
		for _, tn := range []string{tenA, tenB} {
			if _, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tn, User: "Dual", Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
				t.Fatal(err)
			}
		}
		for _, o := range []string{"Dual", "Home1"} {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "P-"+o, "P "+o, o, "", store.AttachmentsGit, now); err != nil {
				t.Fatal(err)
			}
		}
		add := func(space, user string) error { return store.AddMember(ctx, q, space, user, "editor", now) }
		for _, c := range []struct {
			space, user string
			ok          bool
		}{
			{"P-Dual", "Ua", true},     // shares A with the owner
			{"P-Dual", "Ub", true},     // shares B
			{"P-Dual", "Home1", false}, // a person of no organisation shares none with them
			{"P-Home1", "Home2", true}, // two people of the home
			{"P-Home1", "Ua", false},   // a person of an organisation is not of the home
			{"P-Dual", "Dual", true},   // the owner
		} {
			err := add(c.space, c.user)
			if c.ok && err != nil || !c.ok && !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s into %s: %v, want ok=%v", c.user, c.space, err, c.ok)
			}
		}
	})
}
