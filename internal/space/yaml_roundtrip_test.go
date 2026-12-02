package space

import (
	"math/rand"
	"strings"
	"testing"
)

// settingsFixtures are settings files as people and the server write them:
// comments, CJK text, long and multi-line text, empty values, lists, anchors,
// aliases and merge keys.
func settingsFixtures() []string {
	long := strings.TrimSpace(strings.Repeat("一个很长很长的说明 with some words ", 15))
	out := []string{
		"name: 笔记\n",
		"# The settings of this space.\nname: 笔记 # its name\n\n# Folders and their types.\nfolders:\n  随笔:\n    type: wenan # the type\n    # the views\n    views:\n      - {id: aaa111, name: 看板, layout: board}\n# the end\n",
		"name: x\nfolders:\n  A:\n    type: wenan\n    note: " + long + "\n    views:\n      - id: v1\n        name: 很长的视图\n        layout: table\n        filter: [{key: series, op: in, values: [" + strings.Repeat("冬季, ", 20) + "春季]}]\n",
		"name: x\nabout: |\n  line one\n  line two\n\n  after a blank\nfolded: >\n  a folded\n  paragraph\nfolders:\n  A: {type: wenan}\n",
		"name: x\nempty:\nquoted: \"\"\nlist: []\nmap: {}\nfolders:\n  A:\n  B: {}\n",
		"name: x\nfolders:\n  A:\n    views:\n      - id: v1\n        name: n\n        layout: list\n        hidden: [a, b]\n        filter:\n          - key: tags\n            op: in\n            values: [玉兰, \"yes\", '2024']\n",
		"name: x\nshared: &s {type: wenan, views: [{id: s1, name: v, layout: list}]}\nfolders:\n  A: *s\n  B: {<<: *s, note: own}\n",
		"tags:\n  玉兰:\n    color: red # warm\n  栀子:\n    color: green\n    views:\n      - {id: t1, name: 全部, layout: list}\n",
		"name: x\nfolders:\n    A:\n        type: wenan\n        views:\n        -   id: v1\n            name: four spaces\n            layout: list\n",
	}
	r := rand.New(rand.NewSource(20261202))
	for i := 0; i < 200; i++ {
		text, _ := randomSettings(r)
		out = append(out, text)
	}
	return out
}

// What the server writes reads back as what it wrote it from, and writing
// it again, unchanged, gives the same bytes.
func TestWritingSettingsAgainGivesTheSameBytes(t *testing.T) {
	t.Parallel()
	for i, in := range settingsFixtures() {
		for _, f := range []settingsFile{spaceSettings, tagsSettings} {
			doc, err := f.parse([]byte(in))
			if err != nil || doc == nil {
				continue // not a file of this kind (a tags file as space.yml, say)
			}
			first, err := renderSettings(f, doc)
			if err != nil {
				t.Fatal(err)
			}
			back, err := f.parse(first)
			if err != nil || back == nil || !sameMeaning(doc.Content[0], back.Content[0]) {
				t.Fatalf("%d %s: written\n%s\nreads as something else (%v); from\n%s", i, f.rel, first, err, in)
			}
			again, err := renderSettings(f, back)
			if err != nil {
				t.Fatal(err)
			}
			if string(again) != string(first) {
				t.Errorf("%d %s: written again\n%s\nfirst\n%s", i, f.rel, again, first)
			}
			for _, l := range strings.Split(in, "\n") {
				if c := strings.TrimSpace(l); strings.HasPrefix(c, "#") && !strings.Contains(string(first), c) {
					t.Errorf("%d %s: the comment %q was lost:\n%s", i, f.rel, c, first)
				}
			}
		}
	}
}

// An edit of a file written by hand in the form the server writes changes the
// file where the edit is and nowhere else: its comments, its order, and how
// its values are written stay.
func TestAnEditOfAHandWrittenFileChangesOnlyWhatItTargets(t *testing.T) {
	t.Parallel()
	s := open(t)
	if _, err := putCurrent(s, "wenan", allKinds()); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "随笔", meta("title", "x"), "x\n")
	mustCreate(t, s, "New", meta("title", "y"), "y\n")
	long := strings.TrimSpace(strings.Repeat("一个很长很长的说明 with some words ", 15))
	// (A blank line between keys is not kept: the YAML package does not keep
	// one, in this version or the one before.)
	in := "# The settings of this space.\nname: 笔记 # its name\n# Folders and their types.\nfolders:\n" +
		"  随笔:\n    type: wenan # the type\n    note: " + long + "\n    # the views\n    views:\n" +
		"      - {id: aaa111, name: 看板, layout: board, filter: [{key: series, op: in, values: [" + strings.Repeat("冬季, ", 20) + "春季]}]}\n" +
		"      - id: bbb222\n        name: 表\n        layout: table\n" +
		"  Z: {note: \"yes\"}\n# the end\n"
	writeSpaceYML(t, s, in)
	if _, err := s.BindFolder(Author{}, "New", "wenan"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(in, "# the end\n", "  New:\n    type: wenan\n# the end\n", 1)
	if got := spaceYML(s.Root()); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
