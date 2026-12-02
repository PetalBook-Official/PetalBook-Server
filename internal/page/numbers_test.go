package page

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// A number keeps its type through a save and a reload: a float that is a whole
// number (1.0 from a client) is written `1.0`, not `1`, which every reader
// takes for an integer; an integer past 2^53 stays the exact integer.
func TestNumbersKeepTheirTypeThroughASave(t *testing.T) {
	negZero := math.Copysign(0, -1)
	m := Meta{
		{"id", "01JD3K8Q7Z"},
		{"one", 1.0}, {"two", 2.0}, {"negzero", negZero}, {"big", 1e21}, {"tenth", 0.1},
		{"int", int64(1)}, {"huge", int64(1<<62 + 1)},
		{"list", []any{1.0, int64(2)}}, {"nested", Meta{{"w", 2.0}}},
	}
	d := &Doc{}
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	out := string(d.Bytes())
	for _, want := range []string{"one: 1.0\n", "two: 2.0\n", "negzero: -0.0\n", "big: 1e+21\n", "tenth: 0.1\n", "int: 1\n", "huge: 4611686018427387905\n", "list: [1.0, 2]\n", "  w: 2.0\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "!!") {
		t.Errorf("a tag was written:\n%s", out)
	}
	back := Parse([]byte(out))
	got := back.Meta()
	for _, f := range m {
		v, _ := got.Get(f.Key)
		if !sameTyped(v, f.Value) {
			t.Errorf("%s: %#v reads back as %#v", f.Key, f.Value, v)
		}
	}
	if k := back.InexactKeys(); len(k) != 0 && !(len(k) == 1 && k["huge"]) {
		t.Errorf("inexact: %v", k)
	}
	// Written again from what was read, the bytes are the same.
	again := &Doc{}
	if err := again.SetMeta(got); err != nil {
		t.Fatal(err)
	}
	if string(again.Bytes()) != out {
		t.Errorf("written again:\n%s\nfirst:\n%s", again.Bytes(), out)
	}
	// And through JSON, as a client sends it back.
	b, _ := json.Marshal(m)
	var viaJSON Meta
	if err := json.Unmarshal(b, &viaJSON); err != nil {
		t.Fatal(err)
	}
	if err := back.SetMeta(viaJSON); err != nil || string(back.Bytes()) != out {
		t.Errorf("a client's save changed the file (%v):\n%s", err, back.Bytes())
	}
}

// What a file already says is read by its type: `!!float 1` and `1.0` are
// floats (and written `1.0` when written again from the value), `1` is an
// integer. A plain `-0` is the integer 0, as YAML 1.2's core schema has it
// (the YAML package takes it for the float -0); PetalBook writes it `0`, so
// it is inexact.
func TestNumbersInAFileAreReadByTheirType(t *testing.T) {
	d := Parse([]byte("---\nid: 01JD3K8Q7Z\ntagged: !!float 1\ndotted: 1.0\nint: 1\nneg: -0\nnegf: -0.0\n---\nbody\n"))
	m := d.Meta()
	for key, want := range map[string]any{"tagged": 1.0, "dotted": 1.0, "int": int64(1), "neg": int64(0), "negf": math.Copysign(0, -1)} {
		if v, _ := m.Get(key); !sameTyped(v, want) {
			t.Errorf("%s: %#v, want %#v", key, v, want)
		}
	}
	if k := d.InexactKeys(); !k["neg"] || !k["tagged"] || k["dotted"] || k["int"] || k["negf"] {
		t.Errorf("inexact: %v", k)
	}
	fresh := &Doc{}
	if err := fresh.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	want := "---\nid: 01JD3K8Q7Z\ntagged: 1.0\ndotted: 1.0\nint: 1\nneg: 0\nnegf: -0.0\n---\n"
	if got := string(fresh.Bytes()); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// A save of another field keeps how these are written.
	m = m.Clone()
	m[m.Index("int")].Value = int64(2)
	if err := d.SetMeta(m); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), "---\nid: 01JD3K8Q7Z\ntagged: !!float 1\ndotted: 1.0\nint: 2\nneg: -0\nnegf: -0.0\n---\nbody\n"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// sameTyped is equality of header values that tells an int64 from a float64
// and -0 from 0.
func sameTyped(a, b any) bool {
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	case int64:
		y, ok := b.(int64)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameTyped(x[i], y[i]) {
				return false
			}
		}
		return true
	case Meta:
		y, ok := b.(Meta)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i].Key != y[i].Key || !sameTyped(x[i].Value, y[i].Value) {
				return false
			}
		}
		return true
	}
	return a == b
}
