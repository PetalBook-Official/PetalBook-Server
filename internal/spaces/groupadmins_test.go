package spaces

import (
	"errors"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func adminsOf(t *testing.T, f *gfix, group string) []string {
	t.Helper()
	rows, _, err := f.m.GroupPeople(ctx, store.AllTenants(), group, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.Admin {
			out = append(out, r.UserID)
		}
	}
	return out
}

func TestAGroupAdministratorIsAMemberAndStopsWhenTheyAreNone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newGfix(t, st)
		f.user("ann")
		f.user("bob")
		f.user("cy")
		g := f.group("Local", "local")
		f.in(g, "ann", "bob")

		// Only a member is one; the state again is no change.
		if _, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "cy", true); !errors.Is(err, ErrNotInGroup) {
			t.Fatalf("a person outside the group: %v", err)
		}
		if _, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), "0000000000", "ann", true); !errors.Is(err, ErrGroupNotFound) {
			t.Fatalf("a group that is not there: %v", err)
		}
		if ch, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "ann", true); err != nil || !ch {
			t.Fatal(ch, err)
		}
		if ch, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "ann", true); err != nil || ch {
			t.Fatal("marked twice changed", ch, err)
		}
		if got := adminsOf(t, f, g); len(got) != 1 || got[0] != "ann" {
			t.Fatal(got)
		}
		gr, err := f.m.Group(ctx, store.AllTenants(), g)
		if err != nil || gr.Admins != 1 || gr.People != 2 {
			t.Fatalf("%+v %v", gr, err)
		}
		ok, err := f.m.IsGroupAdmin(ctx, "ann", g)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if ok, _ := f.m.IsGroupAdmin(ctx, "bob", g); ok {
			t.Fatal("bob is not one")
		}
		if ids, err := f.m.AdminGroupIDs(ctx, "ann"); err != nil || len(ids) != 1 || ids[0] != g {
			t.Fatal(ids, err)
		}
		// Leaving the group ends it, and coming back does not restore it.
		if err := f.m.RemoveGroupPerson(ctx, store.AllTenants(), g, "ann"); err != nil {
			t.Fatal(err)
		}
		f.in(g, "ann")
		if ok, _ := f.m.IsGroupAdmin(ctx, "ann", g); ok {
			t.Fatal("the standing came back")
		}
		// Unmarking.
		if _, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "ann", true); err != nil {
			t.Fatal(err)
		}
		if ch, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "ann", false); err != nil || !ch {
			t.Fatal(ch, err)
		}
		if got := adminsOf(t, f, g); len(got) != 0 {
			t.Fatal(got)
		}
	})
}

func TestASyncedGroupsAdministratorKeepsTheStandingWhileAnyMembershipStands(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newGfix(t, st)
		f.user("ann")
		g := f.group("Staff", "synced")
		f.provider("co")
		sync := func(want ...string) SyncResult {
			t.Helper()
			var w []store.SyncedMembership
			for _, v := range want {
				w = append(w, store.SyncedMembership{GroupID: g, Value: v})
			}
			r, err := f.m.SyncProviderGroups(ctx, "ann", "co", 0, w)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		sync("a", "b")
		if _, err := f.m.SetGroupAdmin(ctx, store.AllTenants(), g, "ann", true); err != nil {
			t.Fatal(err)
		}
		// One of two values goes: still a member, still administrator.
		sync("b")
		if ok, _ := f.m.IsGroupAdmin(ctx, "ann", g); !ok {
			t.Fatal("lost the standing with a membership left")
		}
		// A value swapped for another in one sign-in: the person never left the group.
		sync("c")
		if ok, _ := f.m.IsGroupAdmin(ctx, "ann", g); !ok {
			t.Fatal("lost the standing by a swap of values")
		}
		// Out of the group: the standing goes, and a return is a plain member.
		sync()
		if ok, _ := f.m.IsGroupAdmin(ctx, "ann", g); ok {
			t.Fatal("kept the standing outside the group")
		}
		sync("c")
		if ok, _ := f.m.IsGroupAdmin(ctx, "ann", g); ok {
			t.Fatal("the standing came back")
		}
	})
}
