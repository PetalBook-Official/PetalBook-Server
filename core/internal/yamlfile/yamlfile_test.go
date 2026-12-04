package yamlfile

import (
	"errors"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func parse(t *testing.T, text string) *yaml.Node {
	t.Helper()
	doc, err := Parse([]byte(text))
	if err != nil || doc == nil {
		t.Fatalf("%q: %v", text, err)
	}
	return doc
}

func encode(t *testing.T, n *yaml.Node) string {
	t.Helper()
	b, err := Encode(n)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The writing is the one the package comment describes, whatever the YAML
// package's defaults are.
func TestTheWrittenForm(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("一段很长的标题 with words ", 20))
	var list []string
	for i := 0; i < 40; i++ {
		list = append(list, "tag"+strings.Repeat("x", i%7))
	}
	in := "title: " + long + "\n" +
		"tags: [" + strings.Join(list, ", ") + "]\n" +
		"views:\n  - id: a\n    filter: [{key: series, op: in, values: [" + strings.Join(list, ", ") + "]}]\n" +
		"nested:\n  deeper:\n    key: value\n"
	doc := parse(t, in)
	// Text written by PetalBook that has to be quoted to stay text.
	doc.Content[0].Content = append(doc.Content[0].Content,
		Text("number"), Text("123"),
		Text("old bool"), Text("yes"),
		Text("base 60"), Text("1:20"),
		Text("plain"), Text("no quotes needed"))
	got := encode(t, doc)
	want := in + "number: \"123\"\nold bool: \"yes\"\nbase 60: \"1:20\"\nplain: no quotes needed\n"
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	for _, l := range strings.Split(got, "\n") {
		if strings.HasSuffix(l, "[") || strings.HasSuffix(l, ",") {
			t.Errorf("a line was wrapped: %q", l)
		}
	}
}

func TestAListUnderAKeyIsIndentedUnderIt(t *testing.T) {
	got := encode(t, parse(t, "a:\n- x\n- y: 1\n  z: 2\n"))
	if want := "a:\n  - x\n  - y: 1\n    z: 2\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// The YAML package takes the tags out of the tree it writes and marks text to
// be quoted in it; Encode works on a copy, so the tree a caller compares with
// after the write is the one it meant.
func TestEncodeLeavesTheTreeAsItWas(t *testing.T) {
	doc := parse(t, "a: &x {k: v, n: 1}\nb: *x\nc: [x, \"5\", yes]\n")
	doc.Content[0].Content = append(doc.Content[0].Content, Text("d"), &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "123"})
	before := snapshot(doc)
	encode(t, doc)
	if after := snapshot(doc); after != before {
		t.Errorf("the tree changed:\n%s\nwas\n%s", after, before)
	}
}

func snapshot(n *yaml.Node) string {
	var b strings.Builder
	var walk func(n *yaml.Node, depth int)
	walk = func(n *yaml.Node, depth int) {
		b.WriteString(strings.Repeat(" ", depth))
		b.WriteString(n.Tag + "|" + n.Value + "|" + n.Anchor + "|")
		b.WriteByte(byte('0' + n.Style))
		if n.Alias != nil {
			b.WriteString("->" + n.Alias.Anchor)
		}
		b.WriteByte('\n')
		for _, c := range n.Content {
			walk(c, depth+1)
		}
	}
	walk(n, 0)
	return b.String()
}

func TestCloneKeepsAliasesInTheCopy(t *testing.T) {
	doc := parse(t, "a: &x [1, 2]\nb: *x\n")
	c := Clone(doc)
	anchor, alias := c.Content[0].Content[1], c.Content[0].Content[3]
	if anchor == doc.Content[0].Content[1] || alias.Alias != anchor {
		t.Error("the alias of the copy does not refer to the copy of its anchor")
	}
	if encode(t, c) != encode(t, doc) {
		t.Error("the copy is not written as the tree is")
	}
}

func TestParse(t *testing.T) {
	for _, in := range []string{"", "\n", "# only a comment\n"} {
		if doc, err := Parse([]byte(in)); doc != nil || err != nil {
			t.Errorf("%q: %v %v", in, doc, err)
		}
	}
	if _, err := Parse([]byte("a: 1\n--- \nb: 2\n")); !errors.Is(err, ErrSecondDocument) {
		t.Errorf("two documents: %v", err)
	}
	// A key written twice stays twice in the tree: which one counts is for
	// the reader of the tree to say.
	doc := parse(t, "a: 1\na: 2\n")
	if n := len(doc.Content[0].Content); n != 4 {
		t.Errorf("%d nodes", n)
	}
	// YAML 1.2: these are text, not bools or numbers.
	for _, c := range parse(t, "a: yes\nb: off\nc: 1:20\n").Content[0].Content {
		if c.ShortTag() != "!!str" {
			t.Errorf("%q is %s", c.Value, c.ShortTag())
		}
	}
	var into struct{ Name string }
	if err := ParseInto([]byte("name: 名\n"), &into); err != nil || into.Name != "名" {
		t.Errorf("%v %q", err, into.Name)
	}
}

// A person who writes something that does not parse is pointed at the line
// where it went wrong; for something left open, where that starts, not the
// end of the text where the reader gave up.
func TestProblemPointsAtTheLineToFix(t *testing.T) {
	for _, c := range []struct {
		in   string
		line int
		says string
	}{
		{"id: x\ntitle: [x\ntags: [a]\n", 2, "flow sequence"},
		{"title: [x\n", 1, "flow sequence"},
		{"a: 1\nb: {x: 1\nc: 2\n", 2, "flow mapping"},
		{"a: 1\nb: 'not closed\nc: 2\n", 2, "quoted scalar"},
		{"a: b\n c: d\n", 2, "mapping values are not allowed"},
		{"- a\nb: c\n", 2, "expected '-'"},
	} {
		_, err := Parse([]byte(c.in))
		if err == nil {
			t.Fatalf("%q parsed", c.in)
		}
		line, msg := Problem(err)
		if line != c.line || !strings.Contains(msg, c.says) {
			t.Errorf("%q: line %d, %q; want line %d", c.in, line, msg, c.line)
		}
	}
}

func TestAmbiguous11(t *testing.T) {
	for s, want := range map[string]bool{"yes": true, "Off": true, "y": true, "1:20": true, "-190:20:30.15": true, "=": true,
		"true": false, "yesterday": false, "12:00 noon": false, "1:2:3x": false, "": false, "==": false, "玉兰": false} {
		if Ambiguous11(s) != want {
			t.Errorf("%q: %v", s, !want)
		}
	}
}
