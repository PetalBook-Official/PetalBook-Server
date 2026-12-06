package spaces

import (
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// An archived space goes to the recycle bin and comes back from it still
// archived, with its name and its members; it restores when it is opened.
func TestAnArchivedSpaceIsDeletedAndPutBackStillArchived(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in := f.archivable(remote)
		if _, err := f.m.Archive(ctx, in.ID, ArchiveOptions{By: f.user.ID}); err != nil {
			t.Fatal(err)
		}
		item, err := f.m.RecycleSpace(ctx, store.AllTenants(), in.ID, RecycleOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if l, err := f.m.List(ctx, f.user.ID); err != nil || len(l) != 0 {
			t.Fatalf("the deleted space is listed: %+v %v", l, err)
		}
		if _, err := f.m.RestoreSpace(ctx, store.AllTenants(), item.ID, ""); err != nil {
			t.Fatal(err)
		}
		l, err := f.m.List(ctx, f.user.ID)
		if err != nil || len(l) != 1 || l[0].Cache != "archived" || l[0].Name != "Notes" {
			t.Fatalf("the space put back: %+v %v", l, err)
		}
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		if p, err := h.Space.Get("SNAP000001"); err != nil || p.Body != "version 2\n" {
			t.Fatalf("%v %v", p, err)
		}
	})
}
