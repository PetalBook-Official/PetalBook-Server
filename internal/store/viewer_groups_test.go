package store_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A viewer reads what is shared with them whichever way it reaches them:
// through a group that owns a space too, and the places that make an owner
// ask whether the person is a viewer, through groups as well as directly.

func TestARawRoleReadIsCappedForAViewerThroughAnOwnerGroup(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		mkUser(t, st, "U-vic", "vic", "viewer")
		mkUser(t, st, "U-mel", "mel", "member")
		mkSpace(t, st, "S1", "Shared")
		mkGroup(t, st, "GOWN000000", "owners", store.GroupLocal)
		if err := store.AddSpaceGroup(ctx, st.Q(), "S1", "GOWN000000", "owner", now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, st.Q(), "GOWN000000", []string{"U-mel"}, now); err != nil {
			t.Fatal(err)
		}
		// A viewer who got in through a sync (which never refuses a sign-in) is capped where roles are read.
		if _, err := st.Q().Exec(ctx, `INSERT INTO group_members(group_id, user_id, provider, value, created) VALUES ('GOWN000000', 'U-vic', 'p', 'v', 1)`); err != nil {
			t.Fatal(err)
		}
		roles, _, err := store.MemberStanding(ctx, st.Q(), "S1", "U-vic")
		if err != nil || !slices.Equal(roles, []string{"viewer"}) {
			t.Fatalf("%v %v", roles, err)
		}
		roles, _, err = store.MemberStanding(ctx, st.Q(), "S1", "U-mel")
		if err != nil || !slices.Equal(roles, []string{"owner"}) {
			t.Fatalf("%v %v", roles, err)
		}
	})
}

func TestMakingAViewerCountsTheSpacesAGroupOwns(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		mkUser(t, st, "U-mel", "mel", "member")
		mkSpace(t, st, "S1", "Shared")
		mkGroup(t, st, "GOWN000000", "owners", store.GroupLocal)
		if err := store.AddLocalMembers(ctx, st.Q(), "GOWN000000", []string{"U-mel"}, now); err != nil {
			t.Fatal(err)
		}
		if got, err := store.OwnedSharedSpaces(ctx, st.Q(), "U-mel", store.DefaultTenantID); err != nil || len(got) != 0 {
			t.Fatalf("%v %v", got, err)
		}
		if err := store.AddSpaceGroup(ctx, st.Q(), "S1", "GOWN000000", "owner", now); err != nil {
			t.Fatal(err)
		}
		if got, err := store.OwnedSharedSpaces(ctx, st.Q(), "U-mel", store.DefaultTenantID); err != nil || !slices.Equal(got, []string{"S1"}) {
			t.Fatalf("%v %v", got, err)
		}
	})
}

func TestAViewerIsNotAddedToAnOwnerGroupNorAGroupWithAViewerMadeOwner(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.Now()
		mkUser(t, st, "U-vic", "vic", "viewer")
		mkUser(t, st, "U-mel", "mel", "member")
		mkSpace(t, st, "S1", "Shared")
		mkGroup(t, st, "GOWN000000", "owners", store.GroupLocal)
		mkGroup(t, st, "GEDT000000", "editors", store.GroupLocal)
		if err := store.AddSpaceGroup(ctx, st.Q(), "S1", "GOWN000000", "owner", now); err != nil {
			t.Fatal(err)
		}
		// Not into a group that owns a space; into any other, yes.
		if err := store.AddLocalMembers(ctx, st.Q(), "GOWN000000", []string{"U-mel", "U-vic"}, now); !errors.Is(err, store.ErrViewerOwner) {
			t.Fatalf("%v", err)
		}
		if err := store.AddLocalMembers(ctx, st.Q(), "GEDT000000", []string{"U-vic"}, now); err != nil {
			t.Fatal(err)
		}
		// A group with a viewer in it is not made an owner of a space, at once or later.
		mkSpace(t, st, "S2", "Other")
		if err := store.AddSpaceGroup(ctx, st.Q(), "S2", "GEDT000000", "owner", now); !errors.Is(err, store.ErrViewerOwner) {
			t.Fatalf("%v", err)
		}
		if err := store.AddSpaceGroup(ctx, st.Q(), "S2", "GEDT000000", "editor", now); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSpaceGroupRole(ctx, st.Q(), "S2", "GEDT000000", "owner"); !errors.Is(err, store.ErrViewerOwner) {
			t.Fatalf("%v", err)
		}
		if err := store.SetSpaceGroupRole(ctx, st.Q(), "S2", "GEDT000000", "viewer"); err != nil {
			t.Fatal(err)
		}
	})
}
