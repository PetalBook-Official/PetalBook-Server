package spaces_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Attachments no page refers to (docs/api.md in Core): a file that only a saved
// draft names is not "unreferenced". In accounts mode the drafts are in the
// state database, so the manager hands every space it opens a source for them.

// seedOld commits files in the space's repository as of age ago.
func seedOld(t *testing.T, root string, age time.Duration, files map[string]string) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := time.Now().Add(-age).UTC().Format(time.RFC3339)
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-qm", "seed"}} {
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Seed", "-c", "user.email=seed@example.test", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_AUTHOR_DATE="+d, "GIT_COMMITTER_DATE="+d)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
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

func TestAFileOnlyADraftNamesIsKeptInTheListingAndAtCleanup(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newShared(t, st)
		h := f.open(f.owner)
		defer h.Release()
		const used, loose = "assets/up/drafted.png", "assets/up/loose.png"
		seedOld(t, h.Space.Root(), 30*24*time.Hour, map[string]string{used: "drafted", loose: "loose"})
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
		if _, err := os.Stat(filepath.Join(h.Space.Root(), filepath.FromSlash(used))); err != nil {
			t.Fatalf("the drafted file is gone: %v", err)
		}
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
		f := newShared(t, st)
		// The manager has no way of reading the drafts: it does not know that
		// none names the file, so it must not say so.
		f.mgr.SetDraftRefs(nil)
		h := f.open(f.owner)
		defer h.Release()
		const loose = "assets/up/loose.png"
		seedOld(t, h.Space.Root(), 30*24*time.Hour, map[string]string{loose: "loose"})
		if _, _, err := h.Space.UnreferencedAttachments(ctx, nil, 0); err == nil {
			t.Fatal("files were listed without a source of the drafts")
		}
		if _, err := h.Space.RemoveUnreferencedAttachments(ctx, space.Author{}, space.CleanupInput{Paths: []string{loose}}); err == nil {
			t.Fatal("a cleanup ran without a source of the drafts")
		}
		if _, err := os.Stat(filepath.Join(h.Space.Root(), filepath.FromSlash(loose))); err != nil {
			t.Fatalf("the file is gone: %v", err)
		}
	})
}
