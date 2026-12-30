package spaces

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// breakHead leaves the branch empty, as a power cut does.
func breakHead(dir string) error {
	out, err := exec.Command("git", "-C", dir, "symbolic-ref", "HEAD").Output()
	if err != nil {
		return err
	}
	return os.WriteFile(dir+"/.git/"+strings.TrimSpace(string(out)), nil, 0o644)
}

// An export of a space with attachments on the disk has those that saved texts, or nobody,
// name, and those that only unsaved texts of others name are left out: of a space without a
// commit that can be read too, where nothing says that they were saved.
func TestAnExportOfADiskSpaceLeavesOutWhatOnlyDraftsOfOthersName(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		// A wait for a missing file would outlast the test.
		f := newDiskFixture(t, st, func(o *Options) { o.AttachmentRetry = []time.Duration{time.Hour} })
		at := map[string]string{}
		for _, name := range []string{"saved", "secret", "nobodys", "gone", "removed"} {
			at[name] = f.put(name+".png", name)
		}
		pg, err := f.h.Space.Get(f.page)
		if err != nil {
			t.Fatal(err)
		}
		if pg, err = f.h.Space.Save(space.Author{}, f.page, pg.Rev, pg.Meta, "![x](/"+at["saved"]+")\n"); err != nil {
			t.Fatal(err)
		}
		d := store.Draft{SpaceID: f.in.ID, PageID: f.page, UserID: f.user.ID, BaseRev: pg.Rev, Meta: `{"title":"x"}`,
			Body: "![x](/" + at["saved"] + ") ![x](/" + at["secret"] + ")\n", Updated: f.clk.Now()}
		if _, err := store.PutDraft(ctx, st.Q(), d, "", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(f.fileOf(at["gone"])); err != nil {
			t.Fatal(err)
		}
		f.remove(at["removed"])
		src := store.ExportSource{Space: f.in.ID, SpaceID: f.in.ID, Name: "Notes"}
		check := func(what string, files map[string]string, res store.ExportResult, mine bool) {
			t.Helper()
			secret := ""
			if mine {
				secret = "secret"
			}
			if files[at["saved"]] != "saved" || files[at["nobodys"]] != "nobodys" || files[at["secret"]] != secret {
				t.Fatalf("%s: %q", what, files)
			}
			if _, there := files[at["removed"]]; there {
				t.Fatalf("%s: a removed file", what)
			}
			list := files[export.MissingFile]
			if res.Missing != 1 || !strings.Contains(list, at["gone"]) || strings.Contains(list, at["saved"]) {
				t.Fatalf("%s: %d\n%s", what, res.Missing, list)
			}
		}
		for _, history := range []bool{false, true} {
			files, res := exportedWith(t, f.m, st, "somebody else", src, history)
			check(fmt.Sprintf("open, history %v", history), files, res, false)
			if (files["history.bundle"] != "") != history {
				t.Fatalf("history %v", history)
			}
		}
		files, res := exported(t, f.m, st, f.user.ID, src)
		check("the maker's own", files, res, true)

		f.h.Release()
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID, ByName: "kazuha"})
		if err != nil {
			t.Fatal(err)
		}
		src = store.ExportSource{Item: it.ID, SpaceID: f.in.ID, Name: "Notes"}
		for _, history := range []bool{false, true} {
			files, res = exportedWith(t, f.m, st, "somebody else", src, history)
			check(fmt.Sprintf("recycled, history %v", history), files, res, false)
		}
		// Without the text the files are still on the server.
		if err := breakHead(f.m.RecycleDir(it.ID) + "/space"); err != nil {
			t.Fatal(err)
		}
		files, _ = exported(t, f.m, st, "somebody else", src)
		if files[at["saved"]] != "" || files[at["nobodys"]] != "nobodys" || files[at["secret"]] != "" {
			// Named by the other's unsaved text, and no commit says it was saved.
			t.Fatalf("no clone: %q", files)
		}
	})
}

