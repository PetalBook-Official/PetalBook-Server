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
		many, err := store.ActiveOwnersOf(ctx, q, []string{"Sb", "no-such-space"})
		if err != nil || len(many) != 1 || !slices.Equal(many["Sb"], got) {
			t.Fatalf("of many spaces: %v %v", many, err)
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

// What is read of many spaces at once is what is read of each.
func TestManySpacesAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		bucketSpaces(t, st, "S1", "S2", "S3")
		addFiles(t, st, "S1", file(1, "a", "A"), file(2, "b", "B"))
		addFiles(t, st, "S2", file(3, "c", "C"))
		q := st.Q()
		ids := []string{"S1", "S2", "S3", "none"}
		totals, err := store.AttachmentTotalsOf(ctx, q, ids)
		noErr(t, err)
		spaces, err := store.GetAdminSpaces(ctx, q, store.AllTenants(), ids)
		noErr(t, err)
		if len(totals) != 2 || len(spaces) != 3 {
			t.Fatalf("%v, %d spaces", totals, len(spaces))
		}
		for _, id := range ids[:3] {
			files, bytes, err := store.AttachmentTotals(ctx, q, id)
			noErr(t, err)
			one, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id)
			noErr(t, err)
			if totals[id] != (store.Totals{Files: files, Bytes: bytes}) || spaces[id].Name != one.Name {
				t.Fatalf("%s: %v %v %d/%d", id, totals[id], spaces[id].Name, files, bytes)
			}
		}
	})
}
