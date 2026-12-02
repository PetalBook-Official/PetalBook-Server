package yamlfile

import (
	"math"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// A float is written in a form that a YAML 1.2 reader takes for a float with
// no tag: the writer drops a tag it thinks a reader would infer, and `1` is
// an integer to every reader.
func TestFloatsAreWrittenAsFloatsWithoutATag(t *testing.T) {
	for _, c := range []struct {
		f    float64
		want string
	}{
		{1, "1.0"},
		{2, "2.0"},
		{-3, "-3.0"},
		{math.Copysign(0, -1), "-0.0"},
		{0, "0.0"},
		{0.1, "0.1"},
		{1.5, "1.5"},
		{1e21, "1e+21"},
		{1.5e-7, "1.5e-07"},
		{1e6, "1e+06"},
		{math.Inf(1), ".inf"},
		{math.Inf(-1), "-.inf"},
		{math.NaN(), ".nan"},
	} {
		n := Float(c.f)
		if n.Value != c.want {
			t.Errorf("%v: %q, want %q", c.f, n.Value, c.want)
		}
		doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{Text("x"), n}}}}
		text := encode(t, doc)
		if text != "x: "+c.want+"\n" {
			t.Errorf("%v: written %q", c.f, text)
		}
		back := parse(t, text).Content[0].Content[1]
		var got float64
		if back.ShortTag() != "!!float" || back.Load(&got) != nil {
			t.Fatalf("%v: %q reads back as %s", c.f, text, back.ShortTag())
		}
		if math.Float64bits(got) != math.Float64bits(c.f) && !(math.IsNaN(got) && math.IsNaN(c.f)) {
			t.Errorf("%v: reads back as %v", c.f, got)
		}
		if again := encode(t, parse(t, text)); again != text {
			t.Errorf("%v: written again %q", c.f, again)
		}
	}
}

// A Go value is written with its floats as floats, so preferences keep the
// type of a number too.
func TestAGoValueKeepsItsFloats(t *testing.T) {
	b, err := EncodeValue(map[string]any{"a": 1.0, "b": math.Copysign(0, -1), "c": int64(1), "d": []any{2.0, 0.5}, "e": map[string]any{"f": 3.0}, "g": "yes"})
	if err != nil {
		t.Fatal(err)
	}
	want := "a: 1.0\nb: -0.0\nc: 1\nd:\n  - 2.0\n  - 0.5\ne:\n  f: 3.0\ng: \"yes\"\n"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	var m map[string]any
	if err := ParseInto(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["a"].(float64); !ok || strings.Contains(string(b), "!!") {
		t.Errorf("a reads back as %T", m["a"])
	}
}
