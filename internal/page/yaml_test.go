package page

import (
	"encoding/json"
	"strings"
	"testing"
)

// headerFixtures are page headers as people and PetalBook write them: the
// round-trip inputs, and comments, CJK text, long and multi-line text, empty
// values, tags lists, nested values, anchors.
func headerFixtures() map[string]string {
	out := map[string]string{}
	for name, in := range roundTripInputs {
		out["round trip: "+name] = in
	}
	long := strings.TrimSpace(strings.Repeat("一段很长很长的副标题 and some words ", 12))
	for name, h := range map[string]string{
		"comments":     "# about this page\nid: 01JD3K8Q7Z # the id\n# above the title\ntitle: 暮雪\nstatus: 定稿 # done\n# at the end\n",
		"cjk":          "id: 01JD3K8Q7Z\ntitle: 暮雪・冬の夜\nseries: 冬季\ntags: [玉兰, 栀子, 黄昏]\n",
		"long":         "id: 01JD3K8Q7Z\nsubtitle: " + long + "\ntags: [" + strings.Repeat("很长的标签名字, ", 15) + "last]\n",
		"multi-line":   "id: 01JD3K8Q7Z\nnote: |\n  line one\n  line two\n\n  after a blank\nfolded: >\n  a folded\n  paragraph\n",
		"empty values": "id: 01JD3K8Q7Z\ntitle:\nsubtitle: \"\"\ntags: []\ncustom: {}\nnothing: null\n",
		"tags block":   "id: 01JD3K8Q7Z\ntags:\n    - a\n    - 2024\n    - \"yes\"\n",
		"nested":       "id: 01JD3K8Q7Z\ncustom:\n  a: 1\n  b: [x, y]\n  c:\n    d: 2026-01-02\n",
		"quoted":       "id: 01JD3K8Q7Z\ntitle: '1984'\nodd: \"true\"\nwhen: \"2026-1-2\"\nweird: !!str 5\n",
		"anchors":      "id: 01JD3K8Q7Z\nbase: &b {k: v, n: [1, 2]}\ncopy: *b\nlist: &l [x, y]\nagain: *l\n",
		"numbers":      "id: 01JD3K8Q7Z\nn: 5\nf: 1.5\nbig: 12345678901234567890\nhex: 0x10\nexp: 1e3\nneg: -0\n",
	} {
		out["header: "+name] = "---\n" + h + "---\nbody\n"
	}
	return out
}

// write is the header PetalBook writes for a document: the fields of its
// header as they are, all of them encoded again.
func write(t *testing.T, d *Doc) string {
	t.Helper()
	if d.root == nil {
		return ""
	}
	text, err := encodeMapping(d.root)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// What PetalBook writes reads back as what it wrote it from, and writing it
// again, unchanged, gives the same bytes: a file changes only where its
// content changes.
func TestWritingAHeaderAgainGivesTheSameBytes(t *testing.T) {
	for name, in := range headerFixtures() {
		t.Run(name, func(t *testing.T) {
			d := Parse([]byte(in))
			if !d.HasHeader() {
				return
			}
			// The header written with its own nodes (what a save keeps of the
			// fields it does not change).
			first := write(t, d)
			back := Parse([]byte("---\n" + first + "---\n"))
			if !back.HasHeader() || !MetaEqual(back.Meta(), d.Meta()) {
				t.Fatalf("written:\n%s\nreads as %v, not %v", first, back.Meta(), d.Meta())
			}
			if again := write(t, back); again != first {
				t.Errorf("written again:\n%s\nfirst:\n%s", again, first)
			}
			// The header written from its values, as they come from the browser.
			b, _ := json.Marshal(d.Meta())
			var m Meta
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			fresh := &Doc{}
			if err := fresh.SetMeta(m); err != nil {
				t.Fatal(err)
			}
			reread := Parse(fresh.Bytes())
			if !MetaEqual(reread.Meta(), m) {
				t.Fatalf("written:\n%s\nreads as %v, not %v", fresh.Bytes(), reread.Meta(), m)
			}
			if again := write(t, reread); again != reread.HeaderText() {
				t.Errorf("written again:\n%s\nfirst:\n%s", again, reread.HeaderText())
			}
			second := &Doc{}
			if err := second.SetMeta(reread.Meta()); err != nil {
				t.Fatal(err)
			}
			if string(second.Bytes()) != string(fresh.Bytes()) {
				t.Errorf("from the values again:\n%s\nfirst:\n%s", second.Bytes(), fresh.Bytes())
			}
		})
	}
}

// A save that changes one field keeps the comments and the order of the
// others.
func TestASaveKeepsCommentsAndOrder(t *testing.T) {
	in := "---\n# about this page\nid: 01JD3K8Q7Z # the id\n# above the title\ntitle: 暮雪\nseries: 冬季\nstatus: 草稿 # not yet\ntags: [玉兰]\n---\nbody\n"
	d := Parse([]byte(in))
	m := d.Meta().Clone()
	m[m.Index("series")].Value = "春季"
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(in, "series: 冬季", "series: 春季", 1)
	if got := string(d.Bytes()); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// A broken header points at the line to fix: for a `[` that is never closed,
// the line it is on, not the closing fence where the reader gave up.
func TestABrokenHeaderNamesTheLineToFix(t *testing.T) {
	for in, want := range map[string]string{
		"---\ntitle: [x\n---\nbody\n":                  "line 1: ",
		"---\nid: 01JD3K8Q7Z\ntitle: [x\n---\nbody\n":  "line 2: ",
		"---\nid: 01JD3K8Q7Z\ntitle: \"x\n---\nbody\n": "line 2: ",
		"---\nid: 01JD3K8Q7Z\n title: x\n---\nbody\n":  "line 2: ",
	} {
		ps := Parse([]byte(in)).Problems()
		if len(ps) != 1 || ps[0].Code != "bad_yaml" || !strings.Contains(ps[0].Message, ": "+want) {
			t.Errorf("%q: %v, want %q", in, ps, want)
		}
	}
}
