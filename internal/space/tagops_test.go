package space

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/page"
)

const tagsHand = `# the palette of this space
tags:
  旧:
    color: red # the old one
    note: kept by hand
  新:
    color: blue
`

// tagScene makes pages with tags (some both 旧 and 新), a template with 旧, the
// hand-written tags file, and one saved view on each of 旧 and 新.
func tagScene(t *testing.T, s *Space) map[string]*Page {
	t.Helper()
	out := map[string]*Page{}
	for name, tags := range map[string][]any{
		"a": {"旧", "留"}, "b": {"旧", "新"}, "c": {"旧"}, "d": {"留"}, "e": {"新", "旧", "新"},
	} {
		out[name] = mustCreate(t, s, "", taggedMeta(name, tags...), name+"\n")
	}
	if _, err := s.PutTemplate(Author{}, "周报", "", taggedMeta("周报", "旧", "模板"), "正文\n"); err != nil {
		t.Fatal(err)
	}
	setTagsYML(t, s.Root(), tagsHand)
	mustPutViews(t, s, tagScope("旧"), View{Name: "视图甲", Layout: "list"})
	mustPutViews(t, s, tagScope("新"), View{Name: "视图乙", Layout: "board", Group: "status"})
	return out
}

func tagCounts(t *testing.T, s *Space) map[string]int {
	t.Helper()
	tags, err := s.Tags()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, tc := range tags {
		out[tc.Tag] = tc.Pages
	}
	return out
}

func txCount(t *testing.T, s *Space) int {
	t.Helper()
	data, _ := os.ReadFile(journalFile(s.Root()))
	n := 0
	for _, r := range readJournal(data).recs {
		if r.Op == "x" {
			n++
		}
	}
	return n
}

func TestRenameATagEverywhereInOneTransaction(t *testing.T) {
	t.Parallel()
	s := open(t)
	pages := tagScene(t, s)
	if got := tagCounts(t, s); got["旧"] != 4 || got["新"] != 2 {
		t.Fatalf("scene %v", got)
	}
	before := txCount(t, s)
	vs, _ := s.Views(tagScope("旧"))
	oldID := vs.Views[0].ID
	untouched := readDisk(t, s, pages["d"].Path)
	res, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "改名", Pages: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pages != 4 || res.Merged || res.Color != "red" || res.Views != 1 || len(res.Skipped) != 0 {
		t.Fatalf("%+v", res)
	}
	if n := txCount(t, s) - before; n != 1 {
		t.Fatalf("%d journal transactions", n)
	}
	if got := tagCounts(t, s); got["旧"] != 0 || got["改名"] != 4 || got["新"] != 2 || got["留"] != 2 {
		t.Fatalf("counts %v", got)
	}
	for _, name := range []string{"a", "b", "c", "e"} {
		got := readDisk(t, s, pages[name].Path)
		if strings.Contains(got, "旧") || !strings.Contains(got, "改名") {
			t.Fatalf("%s:\n%s", name, got)
		}
	}
	if got := readDisk(t, s, pages["d"].Path); got != untouched {
		t.Fatalf("an untouched page changed:\n%s", got)
	}
	if tpl, err := s.Template("周报"); err != nil || tpl.Meta.Tags()[0] != "改名" || tpl.Meta.Tags()[1] != "模板" {
		t.Fatalf("template %+v %v", tpl, err)
	}
	// The tags file: the entry moved with its colour, comments and keys; the
	// views followed under the new name.
	yml := tagsYML(s.Root())
	if !strings.Contains(yml, "# the palette of this space") || !strings.Contains(yml, "# the old one") || !strings.Contains(yml, "note: kept by hand") ||
		strings.Contains(yml, "旧:") || !strings.Contains(yml, "改名:") {
		t.Fatalf("tags.yml:\n%s", yml)
	}
	if v, _ := s.Views(tagScope("改名")); len(v.Views) != 1 || v.Views[0].ID != oldID {
		t.Fatalf("views %+v", v)
	}
	if v, _ := s.Views(tagScope("旧")); len(v.Views) != 0 {
		t.Fatalf("the old name still has views %+v", v)
	}
	if c := s.TagColors(); c["改名"] != "red" || c["旧"] != "" || c["新"] != "blue" {
		t.Fatalf("colours %v", c)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	consistent(t, s)
}

func TestMergeATagIntoAnExistingOne(t *testing.T) {
	t.Parallel()
	s := open(t)
	pages := tagScene(t, s)
	if _, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Pages: 4}); err == nil {
		t.Fatal("merged without saying so")
	} else if ex := new(TagExistsError); !errors.As(err, &ex) || ex.Pages != 2 {
		t.Fatalf("%v", err)
	}
	res, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Merge: true, Pages: 4})
	if err != nil {
		t.Fatal(err)
	}
	// The target's colour wins; its views come first.
	if !res.Merged || res.Color != "blue" || res.Views != 2 || res.Pages != 4 {
		t.Fatalf("%+v", res)
	}
	if v, _ := s.Views(tagScope("新")); names(v) != "视图乙,视图甲" {
		t.Fatalf("views %q", names(v))
	}
	// Pages with both end with one, the first 新 where it was.
	for _, name := range []string{"b", "e"} {
		tags := parseTags(t, s, pages[name])
		if !reflect.DeepEqual(tags, map[string][]string{"b": {"新"}, "e": {"新"}}[name]) {
			t.Fatalf("%s: %v", name, tags)
		}
	}
	if tags := parseTags(t, s, pages["a"]); !reflect.DeepEqual(tags, []string{"新", "留"}) {
		t.Fatalf("a: %v", tags)
	}
	yml := tagsYML(s.Root())
	if strings.Contains(yml, "旧:") || !strings.Contains(yml, "note: kept by hand") || strings.Contains(yml, "color: red") {
		t.Fatalf("tags.yml:\n%s", yml)
	}
	if got := tagCounts(t, s); got["旧"] != 0 || got["新"] != 4 {
		t.Fatalf("counts %v", got)
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	consistent(t, s)
}

func parseTags(t *testing.T, s *Space, p *Page) []string {
	t.Helper()
	cur, err := s.Get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return cur.Meta.Tags()
}

// The source's colour is kept only where the target has none.
func TestMergeKeepsTheSourceColourWhereTheTargetHasNone(t *testing.T) {
	t.Parallel()
	s := open(t)
	mustCreate(t, s, "", taggedMeta("x", "甲"), "x\n")
	mustCreate(t, s, "", taggedMeta("y", "乙"), "x\n")
	if err := s.SetTagColor(Author{}, "甲", "teal"); err != nil {
		t.Fatal(err)
	}
	mustPutViews(t, s, tagScope("乙"), View{Name: "视图丙", Layout: "list"})
	res, err := s.ChangeTag(Author{}, TagChange{From: "甲", To: "乙", Merge: true, Pages: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Color != "teal" || res.Views != 1 || s.TagColors()["乙"] != "teal" {
		t.Fatalf("%+v %v", res, s.TagColors())
	}
	// A tag that has only an entry in the file is a target too.
	mustCreate(t, s, "", taggedMeta("z", "丙"), "x\n")
	if err := s.SetTagColor(Author{}, "丁", "pink"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeTag(Author{}, TagChange{From: "丙", To: "丁", Pages: 1}); !errors.As(err, new(*TagExistsError)) {
		t.Fatalf("%v", err)
	}
	if _, err := s.ChangeTag(Author{}, TagChange{From: "丙", To: "丁", Merge: true, Pages: 1}); err != nil {
		t.Fatal(err)
	}
	if s.TagColors()["丁"] != "pink" {
		t.Fatalf("%v", s.TagColors())
	}
}

func TestMergeRefusedWhenTheViewsWouldNotFit(t *testing.T) {
	t.Parallel()
	s := open(t)
	mustCreate(t, s, "", taggedMeta("x", "甲"), "x\n")
	mustCreate(t, s, "", taggedMeta("y", "乙"), "x\n")
	var views []View
	for i := 0; i < 11; i++ {
		views = append(views, View{Name: fmt.Sprint("v", i), Layout: "list"})
	}
	mustPutViews(t, s, tagScope("甲"), views...)
	mustPutViews(t, s, tagScope("乙"), views...)
	before := tagsYML(s.Root())
	if _, err := s.ChangeTag(Author{}, TagChange{From: "甲", To: "乙", Merge: true, Pages: 1}); !errors.As(err, new(*TagViewsFullError)) {
		t.Fatalf("%v", err)
	}
	if tagsYML(s.Root()) != before || tagCounts(t, s)["甲"] != 1 {
		t.Fatal("something was written")
	}
}

func TestDeleteATagFromEveryPage(t *testing.T) {
	t.Parallel()
	s := open(t)
	pages := tagScene(t, s)
	res, err := s.ChangeTag(Author{}, TagChange{From: "旧", Pages: 4})
	if err != nil {
		t.Fatal(err)
	}
	if res.Pages != 4 || res.To != "" {
		t.Fatalf("%+v", res)
	}
	if tags := parseTags(t, s, pages["c"]); len(tags) != 0 {
		t.Fatalf("c: %v", tags)
	}
	if got := readDisk(t, s, pages["c"].Path); strings.Contains(got, "tags") {
		t.Fatalf("the empty key stays:\n%s", got)
	}
	if tags := parseTags(t, s, pages["a"]); !reflect.DeepEqual(tags, []string{"留"}) {
		t.Fatalf("a: %v", tags)
	}
	yml := tagsYML(s.Root())
	if strings.Contains(yml, "旧") || !strings.Contains(yml, "新:") {
		t.Fatalf("tags.yml:\n%s", yml)
	}
	if v, _ := s.Views(tagScope("旧")); len(v.Views) != 0 {
		t.Fatalf("views stay %+v", v)
	}
	if tpl, _ := s.Template("周报"); !reflect.DeepEqual(tpl.Meta.Tags(), []string{"模板"}) {
		t.Fatalf("template %v", tpl.Meta.Tags())
	}
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	consistent(t, s)
}

// The last tag in the file goes with the file.
func TestDeleteTheLastEntryRemovesTheTagsFile(t *testing.T) {
	t.Parallel()
	s := open(t)
	mustCreate(t, s, "", taggedMeta("x", "甲"), "x\n")
	if err := s.SetTagColor(Author{}, "甲", "teal"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeTag(Author{}, TagChange{From: "甲", Pages: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), ".petalbook", "tags.yml")); !os.IsNotExist(err) {
		t.Fatalf("%v: %s", err, tagsYML(s.Root()))
	}
}

// A tag that only the tags file knows (no page has it) can be renamed and removed.
func TestAColourOnlyTagCanBeRenamed(t *testing.T) {
	t.Parallel()
	s := open(t)
	if err := s.SetTagColor(Author{}, "孤", "teal"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ChangeTag(Author{}, TagChange{From: "孤", To: "独", Pages: 0}); err != nil {
		t.Fatal(err)
	}
	if c := s.TagColors(); c["独"] != "teal" || c["孤"] != "" {
		t.Fatalf("%v", c)
	}
}

func TestTagChangeRefusals(t *testing.T) {
	t.Parallel()
	s := open(t)
	tagScene(t, s)
	check := func(name string, ch TagChange, want func(error) bool) {
		t.Helper()
		_, err := s.ChangeTag(Author{}, ch)
		if err == nil || !want(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	check("missing", TagChange{From: "无", To: "有", Pages: 0}, func(e error) bool { return errors.Is(e, ErrNotFound) })
	check("count", TagChange{From: "旧", To: "改名", Pages: 3}, func(e error) bool {
		var c *TagChangedError
		return errors.As(e, &c) && c.Pages == 4
	})
	check("same", TagChange{From: "旧", To: " 旧 ", Pages: 4}, func(e error) bool { return errors.As(e, new(*InvalidError)) })
	check("blank", TagChange{From: "旧", To: "a\nb", Pages: 4}, func(e error) bool { return errors.As(e, new(*InvalidError)) })
	s.tagLimit = 3
	check("cap", TagChange{From: "旧", To: "改名", Pages: 4}, func(e error) bool {
		var c *TagTooLargeError
		return errors.As(e, &c) && c.Pages == 4 && c.Max == 3
	})
	s.tagLimit = 0
	if got := tagCounts(t, s); got["旧"] != 4 {
		t.Fatalf("a refusal changed something: %v", got)
	}
	// A tag is matched whole: a/b is not a.
	mustCreate(t, s, "", taggedMeta("n", "a/b"), "x\n")
	if _, err := s.ChangeTag(Author{}, TagChange{From: "a", To: "z", Pages: 0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	s.evicted = true
	check("evicted", TagChange{From: "旧", To: "改名", Pages: 4}, func(e error) bool { return errors.As(e, new(*UnavailableError)) })
}

// A page whose header cannot be read is reported, and the others are changed.
func TestTagChangeSkipsAnUnreadableHeader(t *testing.T) {
	t.Parallel()
	s := open(t)
	good := mustCreate(t, s, "", taggedMeta("good", "旧"), "x\n")
	bad := mustCreate(t, s, "", taggedMeta("bad", "旧"), "x\n")
	// Broken on disk after the index read it.
	abs := filepath.Join(s.Root(), filepath.FromSlash(bad.Path))
	if err := os.WriteFile(abs, []byte("---\nid: "+bad.ID+"\ntags: [旧, \n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.idx.Refresh(s.src, nil, nil)
	_, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Pages: 2})
	if err != nil {
		var ch *TagChangedError
		if !errors.As(err, &ch) {
			t.Fatal(err)
		}
		// The index followed the broken file: it counts one page.
		if _, err = s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Pages: ch.Pages}); err != nil {
			t.Fatal(err)
		}
	}
	if tags := parseTags(t, s, good); !reflect.DeepEqual(tags, []string{"新"}) {
		t.Fatalf("%v", tags)
	}
}

// A crash after the change was journaled, or after its first file, has the next
// start finish it: every page has the new tag, none the old.
func TestATagChangeStoppedByACrashIsFinishedAtTheNextStart(t *testing.T) {
	for _, step := range []struct {
		name string
		n    int
	}{{"tag journaled", 1}, {"tag written", 1}, {"tag written", 3}} {
		t.Run(fmt.Sprint(step.name, step.n), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			s := openAt(t, root)
			pages := tagScene(t, s)
			stopAt(s, step.name, step.n)
			survive(t, func() { s.ChangeTag(Author{}, TagChange{From: "旧", To: "改名", Pages: 4}) })
			crash(s)
			s2 := openAt(t, root)
			if _, err := s2.Reindex(); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"a", "b", "c", "e"} {
				if got := readDisk(t, s2, pages[name].Path); strings.Contains(got, "旧") && !strings.Contains(got, "改名") || strings.Contains(strings.ReplaceAll(got, "改名", ""), "旧") {
					t.Fatalf("%s:\n%s", name, got)
				}
			}
			if yml := tagsYML(root); strings.Contains(strings.ReplaceAll(yml, "改名", ""), "旧") || !strings.Contains(yml, "改名") {
				t.Fatalf("tags.yml:\n%s", yml)
			}
			if got := tagCounts(t, s2); got["旧"] != 0 || got["改名"] != 4 {
				t.Fatalf("%v", got)
			}
		})
	}
}

// A remote space gets one commit and one push for the whole change, and a
// rejected push makes it again on the new tip.
func TestATagChangeInARemoteSpaceIsOneCommitAndOnePush(t *testing.T) {
	t.Parallel()
	f := newRemoteSpace(t)
	pages := tagScene(t, f.s)
	if err := f.s.Flush(); err != nil {
		t.Fatal(err)
	}
	logBefore := len(f.remoteLog())
	pushes := f.net.count("push")
	if _, err := f.s.ChangeTag(Author{}, TagChange{From: "旧", To: "改名", Pages: 4}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.remoteLog()) - logBefore; n != 1 {
		t.Fatalf("%d commits: %v", n, f.remoteLog())
	}
	if n := f.net.count("push") - pushes; n != 1 {
		t.Fatalf("%d pushes", n)
	}
	for _, name := range []string{"a", "b", "c", "e"} {
		if got := readDisk(t, f.s, pages[name].Path); strings.Contains(strings.ReplaceAll(got, "改名", ""), "旧") {
			t.Fatalf("%s:\n%s", name, got)
		}
	}
	consistent(t, f.s)
}

func TestARejectedPushRerunsATagChangeAndTheCountGuardSeesTheNewTip(t *testing.T) {
	t.Parallel()
	f := newRemoteSpace(t)
	tagScene(t, f.s)
	if err := f.s.Flush(); err != nil {
		t.Fatal(err)
	}
	o := f.theirs()
	var once sync.Once
	f.net.beforePush = func() {
		once.Do(func() {
			o.write("theirs.md", pageText("THEMS00001", "Theirs", "x\n")[:len("---\nid: THEMS00001\ntitle: Theirs\n")]+"tags: [旧]\n---\nx\n")
			o.push("theirs")
		})
	}
	_, err := f.s.ChangeTag(Author{}, TagChange{From: "旧", To: "改名", Pages: 4})
	var ch *TagChangedError
	if !errors.As(err, &ch) || ch.Pages != 5 {
		t.Fatalf("want tag_changed with 5, got %v", err)
	}
	if got := tagCounts(t, f.s); got["旧"] != 5 || got["改名"] != 0 {
		t.Fatalf("the refused change left %v", got)
	}
	if _, err := f.s.ChangeTag(Author{}, TagChange{From: "旧", To: "改名", Pages: 5}); err != nil {
		t.Fatal(err)
	}
	if got := tagCounts(t, f.s); got["改名"] != 5 {
		t.Fatalf("%v", got)
	}
}

// The tags are edited where they are written: an anchor on them stays, so an
// alias of them elsewhere in the header still reads, in pages and templates.
func TestATagRenameKeepsAnAnchorOnTheTags(t *testing.T) {
	t.Parallel()
	s := open(t)
	odd := mustCreate(t, s, "", taggedMeta("odd", "旧"), "x\n")
	abs := filepath.Join(s.Root(), filepath.FromSlash(odd.Path))
	src := "---\nid: " + odd.ID + "\ntags: &t [旧, x, 1] # by hand\nalso: *t\n---\nbody\n"
	if err := os.WriteFile(abs, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	s.idx.Refresh(s.src, nil, nil)
	tplSrc := "---\ntags: &t [旧, x]\nalso: *t\n---\n正文\n"
	if err := os.MkdirAll(filepath.Join(s.Root(), filepath.FromSlash(templatesDir)), 0o755); err != nil {
		t.Fatal(err)
	}
	tplAbs := filepath.Join(s.Root(), filepath.FromSlash(templateRel("周报")))
	if err := os.WriteFile(tplAbs, []byte(tplSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Pages: 1})
	if err != nil || res.Pages != 1 || len(res.Skipped) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got, want := readDisk(t, s, odd.Path), strings.Replace(src, "[旧,", "[新,", 1); got != want {
		t.Fatalf("page:\n%s", got)
	}
	if tpl, _ := os.ReadFile(tplAbs); string(tpl) != strings.Replace(tplSrc, "[旧,", "[新,", 1) {
		t.Fatalf("template:\n%s", tpl)
	}
}

// A rewrite that would leave a header that cannot be read is not written: the
// page and the template stay as they were and are reported, and the other
// pages change.
func TestATagRewriteThatWouldBreakAHeaderIsNotWritten(t *testing.T) {
	s := open(t)
	good := mustCreate(t, s, "", taggedMeta("good", "旧"), "x\n")
	odd := mustCreate(t, s, "", taggedMeta("odd", "旧", "坏"), "x\n")
	if _, err := s.PutTemplate(Author{}, "周报", "", taggedMeta("周报", "旧", "坏"), "正文\n"); err != nil {
		t.Fatal(err)
	}
	src := readDisk(t, s, odd.Path)
	tplAbs := filepath.Join(s.Root(), filepath.FromSlash(templateRel("周报")))
	tplSrc, _ := os.ReadFile(tplAbs)
	// A rewrite that breaks the header of a file with the tag 坏 (its id
	// is no longer one), standing for whatever a rewrite could break.
	real := retagDoc
	retagDoc = func(doc *page.Doc, from, to string) (bool, error) {
		bad := false
		for _, tag := range doc.Meta().Tags() {
			bad = bad || tag == "坏"
		}
		ok, err := real(doc, from, to)
		if bad {
			m := doc.Meta().Clone()
			if i := m.Index("id"); i >= 0 {
				m[i].Value = "not an id"
			} else {
				m = append(m, page.Field{Key: "id", Value: "not an id"})
			}
			_ = doc.SetMeta(m)
		}
		return ok, err
	}
	t.Cleanup(func() { retagDoc = real })
	res, err := s.ChangeTag(Author{}, TagChange{From: "旧", To: "新", Pages: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := readDisk(t, s, odd.Path); got != src {
		t.Fatalf("the page was written:\n%s", got)
	}
	if tpl, _ := os.ReadFile(tplAbs); string(tpl) != string(tplSrc) {
		t.Fatalf("the template was written:\n%s", tpl)
	}
	want := []SkippedPage{{Path: templateRel("周报"), Reason: "unreadable"}, {ID: odd.ID, Path: odd.Path, Reason: "unreadable"}}
	if !reflect.DeepEqual(res.Skipped, want) {
		t.Fatalf("skipped %+v", res.Skipped)
	}
	if res.Pages != 1 {
		t.Fatalf("%d pages", res.Pages)
	}
	if tags := parseTags(t, s, good); !reflect.DeepEqual(tags, []string{"新"}) {
		t.Fatalf("%v", tags)
	}
}

// A tag change looks for edits made outside PetalBook as listings do: at most
// once in the sync interval, not with a walk of the whole space on every call.
func TestTagChangesInARowWalkTheSpaceAtMostOnce(t *testing.T) {
	t.Parallel()
	s := open(t)
	s.syncEvery = time.Hour
	mustCreate(t, s, "", taggedMeta("a", "甲"), "x\n")
	s.resyncNow()
	before := s.walks.Load()
	for _, ch := range []TagChange{{From: "甲", To: "乙", Pages: 1}, {From: "乙", To: "甲", Pages: 1}, {From: "甲", To: "丙", Pages: 1}} {
		if _, err := s.ChangeTag(Author{}, ch); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.walks.Load() - before; n > 0 {
		t.Fatalf("%d walks of the space for three tag changes inside the interval", n)
	}
}
