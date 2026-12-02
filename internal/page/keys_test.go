package page

import (
	"strings"
	"testing"
)

// ambiguousKeys are field names that a YAML 1.1 or 1.2 reader takes for
// something other than text when they are written without quotes.
var ambiguousKeys = []string{"yes", "on", "y", "no", "null", "~", "1:20", "0x10", "2026-12-02", "true", "12", "="}

// A field is written with a key that reads as its name to any reader: one
// named `yes` is `"yes":`, not `yes:`, which a YAML 1.1 reader takes for true.
func TestAKeyIsWrittenSoThatItReadsAsItsName(t *testing.T) {
	for _, k := range ambiguousKeys {
		m := Meta{{"id", "01JD3K8Q7Z"}, {k, "v"}, {"nested", Meta{{k, int64(1)}}}}
		d := &Doc{}
		if err := d.SetMeta(m); err != nil {
			t.Fatal(err)
		}
		out := string(d.Bytes())
		if !strings.Contains(out, "\n\""+k+"\": v\n") || !strings.Contains(out, "\n  \""+k+"\": 1\n") {
			t.Errorf("%q is not quoted:\n%s", k, out)
		}
		back := Parse([]byte(out)).Meta()
		if v, ok := back.Get(k); !ok || v != "v" {
			t.Errorf("%q reads back as %v", k, back)
		}
		if n, _ := back.Get("nested"); !sameTyped(n, Meta{{k, int64(1)}}) {
			t.Errorf("%q nested reads back as %#v", k, n)
		}
	}
}

// A key already in a file, written plain, keeps its bytes when another field
// changes: the writer quotes only the keys it makes.
func TestAPlainKeyInAFileIsNotRewritten(t *testing.T) {
	in := "---\nid: 01JD3K8Q7Z\nyes: 1\non: [a]\nstatus: draft\n---\nbody\n"
	d := Parse([]byte(in))
	m := d.Meta().Clone()
	m[m.Index("status")].Value = "done"
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), strings.Replace(in, "draft", "done", 1); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// One whose value changes keeps its key as it was written too.
	m = m.Clone()
	m[m.Index("yes")].Value = int64(2)
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), "---\nid: 01JD3K8Q7Z\nyes: 2\non: [a]\nstatus: done\n---\nbody\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// In a map whose value changes, the keys it keeps stay as the file has them,
// and a key it gains is quoted where it needs to be.
func TestAPlainKeyInANestedMapIsNotRewritten(t *testing.T) {
	in := "---\nid: 01JD3K8Q7Z\ncustom:\n  yes: 1\n  b: 2\n---\nbody\n"
	d := Parse([]byte(in))
	m := Meta{{"id", "01JD3K8Q7Z"}, {"custom", Meta{{"yes", int64(1)}, {"b", int64(3)}, {"no", int64(4)}}}}
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), "---\nid: 01JD3K8Q7Z\ncustom:\n  yes: 1\n  b: 3\n  \"no\": 4\n---\nbody\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
