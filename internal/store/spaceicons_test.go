package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space's icon and its small copy are kept on the space's row, on every database: only the spaces that have an
// icon are listed, a change replaces both, and a space that is not there is told so.
func TestSpaceIconsAreKeptOnTheRow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		for _, id := range []string{"S1", "S2", "S3"} {
			if err := store.InsertSpace(ctx, q, store.DefaultTenantID, id, id, "", "", store.AttachmentsGit, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if m, err := store.SpaceIcons(ctx, q); err != nil || len(m) != 0 {
			t.Fatalf("%v %v", m, err)
		}
		if ok, err := store.SetSpaceIcon(ctx, q, "S1", "e:🌸", ""); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if ok, err := store.SetSpaceIcon(ctx, q, "S2", "i:0123456789ab", "iVBORw0KGgo="); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		m, err := store.SpaceIcons(ctx, q)
		if err != nil || len(m) != 2 || m["S1"] != "e:🌸" || m["S2"] != "i:0123456789ab" {
			t.Fatalf("%v %v", m, err)
		}
		if icon, small, err := store.SpaceIconSmall(ctx, q, "S2"); err != nil || icon != "i:0123456789ab" || small != "iVBORw0KGgo=" {
			t.Fatalf("%q %q %v", icon, small, err)
		}
		// A new icon replaces the small copy of the old one; none removes both.
		if _, err := store.SetSpaceIcon(ctx, q, "S2", "n:book", ""); err != nil {
			t.Fatal(err)
		}
		if icon, small, _ := store.SpaceIconSmall(ctx, q, "S2"); icon != "n:book" || small != "" {
			t.Fatalf("%q %q", icon, small)
		}
		if _, err := store.SetSpaceIcon(ctx, q, "S1", "", ""); err != nil {
			t.Fatal(err)
		}
		if m, _ := store.SpaceIcons(ctx, q); len(m) != 1 || m["S2"] != "n:book" {
			t.Fatalf("%v", m)
		}
		if ok, err := store.SetSpaceIcon(ctx, q, "NOPE", "e:🌸", ""); err != nil || ok {
			t.Fatalf("a space that is not there: %v %v", ok, err)
		}
		if _, _, err := store.SpaceIconSmall(ctx, q, "NOPE"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}
