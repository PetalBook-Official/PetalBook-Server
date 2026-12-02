package page

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The guards of a header: what it may stand for, what it may be.
func TestHeaderGuards(t *testing.T) {
	var bomb strings.Builder
	bomb.WriteString("---\nid: 01JD3K8Q7Z\nl0: &l0 [x, x, x, x, x, x, x, x, x, x]\n")
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&bomb, "l%d: &l%d [%s*l%d]\n", i, i, strings.Repeat(fmt.Sprintf("*l%d, ", i-1), 9), i-1)
	}
	bomb.WriteString("---\nbody\n")
	var shared strings.Builder
	shared.WriteString("---\nid: 01JD3K8Q7Z\nbase: &b [" + strings.Repeat("x, ", 999) + "x]\n")
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&shared, "k%d: *b\n", i)
	}
	shared.WriteString("---\nbody\n")
	deep := "---\nid: 01JD3K8Q7Z\ndeep: " + strings.Repeat("[", 500) + strings.Repeat("]", 500) + "\n---\nbody\n"
	for _, c := range []struct {
		name, in, code string
	}{
		{"aliases that stand for 10^9 values", bomb.String(), "bad_yaml"},
		{"an alias inside its own anchor", "---\nid: 01JD3K8Q7Z\na: &a [*a, *a]\n---\nbody\n", "bad_yaml"},
		{"an anchor used by many aliases, within the limit", shared.String(), ""},
		{"nested deeper than is read", deep, ""},
		{"a list", "---\n- a\n- b\n---\nbody\n", "header_not_mapping"},
		{"text", "---\njust some words\n---\nbody\n", "header_not_mapping"},
		{"an alias to a list", "---\n&a [x]\n---\nbody\n", "header_not_mapping"},
		{"two documents", "---\nid: 01JD3K8Q7Z\n--- x\n---\nbody\n", "bad_yaml"},
	} {
		start := time.Now()
		d := Parse([]byte(c.in))
		code := ""
		if ps := d.Problems(); len(ps) > 0 {
			code = ps[0].Code
		}
		_ = d.InexactKeys()
		_ = d.Meta()
		if code != c.code {
			t.Errorf("%s: problem %q, want %q", c.name, code, c.code)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("%s: took %v", c.name, took)
		}
		if string(d.Bytes()) != c.in {
			t.Errorf("%s: the file is not kept as it is", c.name)
		}
	}
	// A key written twice: the first counts, and a save writes it once.
	d := Parse([]byte("---\nid: 01JD3K8Q7Z\ntitle: first\ntitle: second\n---\nbody\n"))
	if d.Meta().Title() != "first" || len(d.Problems()) != 0 {
		t.Errorf("%q %v", d.Meta().Title(), d.Problems())
	}
	m := d.Meta().Clone()
	m = append(m, Field{"status", "done"})
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if got := string(d.Bytes()); got != "---\nid: 01JD3K8Q7Z\ntitle: first\nstatus: done\n---\nbody\n" {
		t.Errorf("%q", got)
	}
}
