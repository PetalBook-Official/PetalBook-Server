package spaces

import (
	"testing"
	"time"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A viewer's permissions in the spaces of their organisation are capped to
// read, whether given directly or through a group; their own personal space
// is theirs, and nobody else's personal space is exempt.
func TestTheViewerCeilingCapsSharedSpacesAndSparesTheOwnPersonalOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newGfix(t, st)
		now := time.Now()
		f.user("U-owner")
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: "U-vic", Username: "vic", Name: "vic", Role: "viewer", Created: now}); err != nil {
			t.Fatal(err)
		}
		f.space("S-direct", "Direct", "U-owner")
		f.space("S-group", "Group", "U-owner")
		if err := store.AddMember(ctx, st.Q(), "S-direct", "U-vic", perm.Editor, now); err != nil {
			t.Fatal(err)
		}
		g := f.group("crew", store.GroupLocal)
		if err := store.AddSpaceGroup(ctx, st.Q(), "S-group", g, perm.Editor, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddLocalMembers(ctx, st.Q(), g, []string{"U-vic"}, now); err != nil {
			t.Fatal(err)
		}
		// Their own personal space, and another person's (the row says whose).
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S-mine", "Mine", "U-vic", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, st.Q(), "S-mine", "U-vic", perm.Owner, now); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S-theirs", "Theirs", "U-owner", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMember(ctx, st.Q(), "S-theirs", "U-vic", perm.Editor, now); err != nil {
			t.Fatal(err)
		}
		l, err := f.m.List(ctx, "U-vic")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]perm.Set{}
		for _, in := range l {
			got[in.ID] = in.Perms
		}
		read := perm.Of(perm.Read)
		if got["S-direct"] != read || got["S-group"] != read || got["S-theirs"] != read {
			t.Fatalf("shared spaces are read only: %v", got)
		}
		if got["S-mine"] != perm.All {
			t.Fatalf("their own personal space is theirs: %v", got)
		}
		// The owner of the shared spaces is not capped.
		ol, _ := f.m.List(ctx, "U-owner")
		for _, in := range ol {
			if in.ID == "S-direct" && in.Perms != perm.All {
				t.Fatalf("%v", in.Perms)
			}
		}
	})
}
