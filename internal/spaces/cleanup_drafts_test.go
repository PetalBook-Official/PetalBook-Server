package spaces_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments no page refers to (docs/api.md in Core): a file that only a saved
// draft names is not "unreferenced". In accounts mode the drafts are in the
// state database, so the manager hands every space it opens a source for them.

// monthAgo gives the server a clock that is a month behind: what is added is that old.
func monthAgo(o *spaces.Options) {
	o.Now = func() time.Time { return time.Now().Add(-30 * 24 * time.Hour) }
}

// put adds a file to the space and returns its path.
func put(t *testing.T, h *spaces.Handle, name string) string {
	t.Helper()
	p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "For " + name}}, Body: "Text.\n"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.Space.PutAsset(space.Author{}, p.ID, name, []byte(name))
	if err != nil {
		t.Fatal(err)
	}
	return a.Rel
}

func live(t *testing.T, st *store.Store, id, rel string) {
	t.Helper()
	if _, err := store.AttachmentAt(ctx, st.Q(), id, strings.TrimPrefix(rel, "assets/")); err != nil {
		t.Fatalf("%s is gone: %v", rel, err)
	}
}

func unreferenced(t *testing.T, sp *space.Space) []string {
	t.Helper()
	items, _, err := sp.UnreferencedAttachments(ctx, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, it.Path)
	}
	return out
}

// What a guest typed, and what is held of it, names files as a draft does.
func TestAFileOnlyAGuestsTextNamesIsKept(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st, monthAgo)
		h := f.open(f.owner)
		defer h.Release()
		used, loose := put(t, h, "shown.png"), put(t, h, "loose.png")
		d := store.GuestDraft{SpaceID: f.space, PageID: f.page, GuestID: "g1", LinkID: "L1", Body: "text ![x](/" + used + ")\n", Updated: time.Now()}
		if _, err := store.PutGuestDraft(ctx, st.Q(), d, "", time.Minute, time.Minute); err != nil {
			t.Fatal(err)
		}
		if got := unreferenced(t, h.Space); strings.Join(got, ",") != loose {
			t.Fatalf("listed %v, want only %s", got, loose)
		}
	})
}

func TestAFileOnlyADraftNamesIsKeptInTheListingAndAtCleanup(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st, monthAgo)
		h := f.open(f.owner)
		defer h.Release()
		used, loose := put(t, h, "drafted.png"), put(t, h, "loose.png")
		// The editor's draft (somebody else's, not the caller's) names one file.
		eh := f.open(f.editor)
		defer eh.Release()
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "Q"}}, Body: "q\n"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Put(ctx, eh.Space, f.space, f.editor.ID, p.ID, "", p.Rev, page.Meta{{Key: "title", Value: "Q"}}, "text ![x]("+used+")\n"); err != nil {
			t.Fatal(err)
		}
		if got := unreferenced(t, h.Space); strings.Join(got, ",") != loose {
			t.Fatalf("listed %v, want only %s", got, loose)
		}
		res, err := h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{Paths: []string{used, loose}})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Removed) != 1 || res.Removed[0].Path != loose {
			t.Fatalf("removed %+v", res.Removed)
		}
		live(t, st, f.space, used)
		var why string
		for _, k := range res.Kept {
			if k.Path == used {
				why = k.Reason
			}
		}
		if why != space.KeptReferenced {
			t.Fatalf("kept: %+v", res.Kept)
		}
	})
}

func TestNothingIsListedOrRemovedWhenTheDraftsCannotBeRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st, monthAgo)
		// The manager has no way of reading the drafts: it does not know that
		// none names the file, so it must not say so.
		f.mgr.SetDraftRefs(nil)
		h := f.open(f.owner)
		defer h.Release()
		loose := put(t, h, "loose.png")
		if _, _, err := h.Space.UnreferencedAttachments(ctx, nil, 0); err == nil {
			t.Fatal("files were listed without a source of the drafts")
		}
		if _, err := h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{Paths: []string{loose}}); err == nil {
			t.Fatal("a cleanup ran without a source of the drafts")
		}
		live(t, st, f.space, loose)
	})
}
