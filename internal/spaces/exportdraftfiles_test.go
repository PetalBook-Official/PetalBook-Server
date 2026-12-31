package spaces

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/export"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/index"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestTheFilesOfOthersAreTheOnesTheirDraftsName(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		drafts []draftText
		want   []string
	}{
		"an image, a link and the cover": {[]draftText{{meta: `{"title":"x","cover":"/assets/p/c&d.png"}`, body: "![a](/assets/p/a.png) [b](../assets/p/b.pdf)"}},
			[]string{"assets/p/a.png", "assets/p/b.pdf", "assets/p/c&d.png"}},
		"HTML with an apostrophe, brackets and an entity": {[]draftText{{body: `<img src="/assets/p/Tom's (1)&amp;2.png">`}}, []string{"assets/p/tom's (1)&2.png"}},
		"HTML whose name goes on after a space":           {[]draftText{{body: `<a href="/assets/p/r.pdf copy-1.pdf">x</a>`}}, []string{"assets/p/r.pdf copy-1.pdf"}},
		"a reference":                                     {[]draftText{{body: "![x][1]\n\n[1]: </assets/p/a (1).png>\n"}}, []string{"assets/p/a (1).png"}},
		"an escape of Markdown":                           {[]draftText{{body: `![x](/assets/p/a\_b.png)`}}, []string{"assets/p/a_b.png"}},
		"properties":                                      {[]draftText{{meta: `{"spec":"/assets/p/c\u0026d.png","more":["/assets/p/e.png"]}`}}, []string{"assets/p/c&d.png", "assets/p/e.png"}},
		"the maker's HTML":                                {[]draftText{{body: "![x](</assets/p/a (1).png>)"}, {own: true, body: `<img src="/assets/p/a (1).png">`}}, nil},
		"the maker's property":                            {[]draftText{{body: "![x](/assets/p/c&d.png)"}, {own: true, meta: `{"spec":"/assets/p/c\u0026d.png"}`}}, nil},
		"HTML":                                            {[]draftText{{body: `<img src="/assets/p/a.png">`}}, []string{"assets/p/a.png"}},
		"the maker's draft has it too": {[]draftText{{body: "![a](/assets/p/a.png) ![b](/assets/p/b.png)"}, {own: true, body: "![a](/assets/p/A.png)"}},
			[]string{"assets/p/b.png"}},
		"only the maker's": {[]draftText{{own: true, body: "![a](/assets/p/a.png)"}}, nil},
		"a name with a space is one file, not the shorter name also": {[]draftText{{body: "![a](</assets/p/a b.png>)"}}, []string{"assets/p/a b.png"}},
		"both names":  {[]draftText{{body: "![a](</assets/p/a b.png>) [a](/assets/p/a)"}}, []string{"assets/p/a", "assets/p/a b.png"}},
		"an address":  {[]draftText{{body: "[a](https://example.com/x.png)"}}, nil},
		"no drafts":   {nil, nil},
		"broken meta": {[]draftText{{meta: "{", body: "![a](/assets/p/a.png)"}}, []string{"assets/p/a.png"}},
	} {
		got := filesOfOthers(c.drafts)
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// textFixture is a repository with these files, committed.
func textFixture(t *testing.T, files map[string]string) (*gitstore.Repo, string) {
	t.Helper()
	needGit(t)
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	for rel, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.test", "commit", "-q", "-m", "files")
	repo := gitstore.New(gitstore.Options{Dir: dir})
	return repo, repo.Head(ctx)
}

func TestTheTextOfACommitSaysWhichFilesAreNamed(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"A.md":                      "---\nid: ETHR000001\ncover: /assets/p/cover.png\n---\n![a](assets/p/image.png)\n",
		"Deep/er/B.MD":              "[x](../../assets/p/rel%20ative.pdf)\n",
		"No id.md":                  "<img src='/assets/p/html.png'>\n",
		"Broken.md":                 "---\ncover: [\n---\n/assets/p/broken.png\n",
		".petalbook/templates/t.md": "![a](/assets/p/template.png)\n",
		".petalbook/space.yml":      "icon: assets/p/icon.png\n",
		"Properties.md":             "---\nid: ETHR000002\nspec: /assets/p/spec.png\nsource: \"/assets/p/s\\U0001F600.png\"\n---\nx\n",
		"Folded.md":                 "---\nid: ETHR000003\nspec: >-\n  /assets/p/a long\n  name.png\n---\nx\n",
		"Spelled.md": "<img src=\"/assets/p/a (1).png\"> <img src=\"/assets/p/Tom's.png\"> <img src=\"/assets/p/a&amp;b.png\">\n" +
			"![x](/assets/p/a\\_b.png) ![x][1] ![x](/assets/p/50%25.png)\n\n[1]: </assets/p/r (2).png>\n",
		"Problem.md":                 "---\ncover: /assets/p/c (3).png\n---\nx\n",
		"assets/p/notes.txt":         "assets/p/lost.png\n",
		"assets/p/notes.md":          "assets/p/lost.png\n",
		"assets/p/lost.png":          "x",
		".petalbook/pictures/up.png": "assets/p/lost.png",
	}
	repo, head := textFixture(t, files)
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	named := []string{"cover.png", "image.png", "rel ative.pdf", "html.png", "broken.png", "template.png", "icon.png",
		"spec.png", "s😀.png", "a long name.png", "a (1).png", "Tom's.png", "a&b.png", "a_b.png", "50%.png", "r (2).png", "c (3).png"}
	ask := []string{"assets/p/lost.png"}
	for _, n := range named {
		ask = append(ask, "assets/p/"+n)
	}
	w, err := m.withhold(ctx, nil, repo, head, ask, nil)
	if err != nil || len(w) != 1 || !w.has("assets/p/lost.png") {
		t.Fatalf("%v %v", w, err)
	}
	// What cannot be read says of no file that it was saved.
	for _, commit := range []string{"", strings.Repeat("0", 40)} {
		if w, err := m.withhold(ctx, nil, repo, commit, ask, nil); err != nil || len(w) != len(ask) {
			t.Fatalf("%q: %v %v", commit, w, err)
		}
	}
	id := strings.TrimSpace(runGit(t, repo.Dir(), "rev-parse", "HEAD:A.md"))
	if err := os.Remove(filepath.Join(repo.Dir(), ".git", "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	if w, err := m.withhold(ctx, nil, repo, head, ask, nil); err != nil || len(w) != len(ask) {
		t.Fatalf("a page that is lost: %v %v", w, err)
	}
}

// exported runs an export made by the person with this id and gives its files.
func exported(t *testing.T, m *Manager, st *store.Store, by string, src store.ExportSource) (map[string]string, store.ExportResult) {
	t.Helper()
	j, err := m.StartExport(ctx, ExportRequest{TenantID: store.DefaultTenantID, By: by, ByName: by, Sources: []store.ExportSource{src}})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.runner().WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetJob(ctx, st.Q(), store.AllTenants(), j.ID)
	if err != nil || got.State != store.JobDone {
		t.Fatalf("%+v %v", got, err)
	}
	zr, err := zip.OpenReader(m.ExportPath(got))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	files := map[string]string{}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		_, rel, _ := strings.Cut(zf.Name, "/")
		files[rel] = string(b)
	}
	return files, store.ExportResultOf(got)
}

func TestTheExportOfABucketSpaceLeavesOutTheFilesOfOthersDrafts(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newBucketFixture(t, st)
		held := true
		defer func() {
			if held {
				f.h.Release()
			}
		}()
		if err := f.m.UseBucket(ctx, f.h); err != nil {
			t.Fatal(err)
		}
		at := map[string]string{}
		for _, name := range []string{"saved", "secret", "nobodys"} {
			as, err := f.h.Space.PutAsset(space.Author{}, pageA, name+".png", []byte(name))
			if err != nil {
				t.Fatal(err)
			}
			at[name] = as.Rel
		}
		pg, err := f.h.Space.Get(pageA)
		if err != nil {
			t.Fatal(err)
		}
		if pg, err = f.h.Space.Save(space.Author{}, pageA, pg.Rev, pg.Meta, "![x](/"+at["saved"]+")\n"); err != nil {
			t.Fatal(err)
		}
		d := store.Draft{SpaceID: f.in.ID, PageID: pageA, UserID: f.user.ID, BaseRev: pg.Rev, Meta: `{"title":"x"}`,
			Body: "![x](/" + at["saved"] + ") ![x](/" + at["secret"] + ")\n", Updated: f.clk.Now()}
		if _, err := store.PutDraft(ctx, st.Q(), d, "", time.Minute, time.Hour); err != nil {
			t.Fatal(err)
		}
		src := store.ExportSource{Space: f.in.ID, SpaceID: f.in.ID, Name: "Notes"}
		files, _ := exported(t, f.m, st, "somebody else", src)
		if files[at["saved"]] != "saved" || files[at["nobodys"]] != "nobodys" || files[at["secret"]] != "" {
			t.Fatalf("%v", files)
		}
		if files, _ := exported(t, f.m, st, f.user.ID, src); files[at["secret"]] != "secret" {
			t.Fatalf("the maker's own: %v", files)
		}

		// In the recycle bin they are only listed, and that one is not.
		f.h.Release()
		held = false
		it, err := f.m.RecycleSpace(ctx, store.AllTenants(), f.in.ID, RecycleOptions{By: f.user.ID, ByName: "kazuha"})
		if err != nil {
			t.Fatal(err)
		}
		files, res := exported(t, f.m, st, "somebody else", store.ExportSource{Item: it.ID, SpaceID: f.in.ID, Name: "Notes"})
		list := files[export.MissingFile]
		if !strings.Contains(list, at["saved"]) || !strings.Contains(list, at["nobodys"]) || strings.Contains(list, at["secret"]) || res.Missing != 2 {
			t.Fatalf("%d\n%s", res.Missing, list)
		}
	})
}

// When the index cannot say, the pages of the commit are read.
func TestAnExportReadsThePagesWhenTheIndexCannotSay(t *testing.T) {
	t.Parallel()
	f := remoteManager(t, storetest.Open(t, "sqlite"))
	remote := filterBare(t)
	seedRemote(t, remote, 1)
	_, h := f.connected("Notes", remote)
	defer h.Release()
	var at [2]string
	for i := range at {
		as, err := h.Space.PutAsset(space.Author{}, pageA, fmt.Sprintf("f%d.png", i), []byte{byte('a' + i)})
		if err != nil {
			t.Fatal(err)
		}
		at[i] = as.Rel
	}
	pg, err := h.Space.Get(pageA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Space.Save(space.Author{}, pageA, pg.Rev, pg.Meta, "![x](/"+at[0]+")\n"); err != nil {
		t.Fatal(err)
	}
	drafts := []draftText{{body: "![x](/" + at[0] + ") ![x](/" + at[1] + ")"}}
	repo := gitstore.New(gitstore.Options{Dir: h.Space.Root()})
	want := func(what string) {
		t.Helper()
		head := repo.Head(ctx)
		w, err := f.m.withhold(ctx, h.Space, repo, head, filesOfOthers(drafts), nil)
		if err != nil || head == "" || w.has(at[0]) || !w.has(at[1]) {
			t.Fatalf("%s: %v %q %v", what, w, head, err)
		}
	}
	want("the index")
	h.Space.Close() // the index answers nothing now
	if err := h.Space.WhileUnused(ctx, at[:], nil, func([]string) error { return nil }); !errors.Is(err, space.ErrClosed) {
		t.Fatal(err)
	}
	want("the pages")
}

// What the question costs in a space of 50,000 pages: PETALBOOK_PERF=1.
func TestWhatTheFilesOfDraftsCostInALargeSpace(t *testing.T) {
	if os.Getenv("PETALBOOK_PERF") == "" {
		t.Skip("set PETALBOOK_PERF=1")
	}
	const pages = 50000
	files := map[string]string{}
	words := strings.Repeat("Some words of a page that is of a usual length, with a [link](https://example.com).\n\n", 25)
	for i := range pages {
		id := fmt.Sprintf("P%09d", i)
		files[fmt.Sprintf("Folder %03d/Page %05d.md", i/200, i)] = "---\nid: " + id + "\ntitle: Page\n---\n![x](/assets/" + id + "/a.png)\n\n" + words
	}
	repo, head := textFixture(t, files)
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	var rels []string
	for i := range 100 {
		rels = append(rels, fmt.Sprintf("assets/P%09d/a.png", i*400), fmt.Sprintf("assets/P%09d/draft.png", i*400))
	}
	start := time.Now()
	w, err := m.withhold(ctx, nil, repo, head, rels, nil)
	if err != nil || len(w) != 100 {
		t.Fatalf("%d %v", len(w), err)
	}
	t.Logf("the pages read from the commit: %v", time.Since(start))

	sp, err := space.Open(space.Options{Root: repo.Dir(), StateDir: t.TempDir(), Name: "Large", CommitIdle: time.Hour, CommitMax: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	for range 600 {
		if err = sp.WhileUnused(ctx, rels[:1], nil, func([]string) error { return nil }); err == nil {
			if res, lerr := sp.List(index.Query{Recursive: true, Limit: 1}); lerr == nil && len(res.Items) == 1 {
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	for range 3 {
		start = time.Now()
		var un []string
		err := sp.WhileUnused(ctx, rels, nil, func(rels []string) error { un = append(un, rels...); return nil })
		if err != nil || len(un) != 100 {
			t.Fatalf("%d %v", len(un), err)
		}
		t.Logf("asked of the index, with the lock of the space: %v", time.Since(start))
	}
}

// A file uploaded into a draft while the archive of the pages was written is left out of
// what is kept outside of it, and what was found before stays.
func TestAFileUploadedIntoADraftDuringTheExportIsLeftOut(t *testing.T) {
	t.Parallel()
	repo, head := textFixture(t, map[string]string{"A.md": "---\nid: ETHR000001\nspec: /assets/p/named.png\n---\nx\n"})
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	own := func(id string) bool { return id == "me" }
	asked := []string{"assets/p/first.png"}
	drafts := []store.Draft{
		{UserID: "you", Body: "![x](/assets/p/first.png) ![x](/assets/p/late.png) ![x](/assets/p/named.png) ![x](/assets/p/mine.png)"},
		{UserID: "me", Body: "![x](/assets/p/mine.png)"},
	}
	out, err := m.withholdLater(ctx, nil, repo, head, drafts, own, asked, withheldOf(asked), nil)
	if err != nil || len(out) != 2 || !out.has("assets/p/first.png") || !out.has("assets/p/late.png") {
		t.Fatalf("%v %v", out, err)
	}
	// One that was asked about and is exported stays so.
	if out, err := m.withholdLater(ctx, nil, repo, head, drafts[:1], own, asked, nil, nil); err != nil || out.has("assets/p/first.png") {
		t.Fatalf("%v %v", out, err)
	}
}
