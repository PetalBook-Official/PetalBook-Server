package page

import (
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func tagsMeta(v any) Meta {
	return Meta{{"id", "a1"}, {"tags", v}, {"title", "T"}}
}

func TestReplaceTag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       Meta
		from, to string
		want     Meta
		changed  bool
	}{
		{"scalar renamed", tagsMeta("old"), "old", "new", tagsMeta("new"), true},
		{"scalar with spaces", tagsMeta(" old "), "old", "new", tagsMeta("new"), true},
		{"scalar deleted drops the key", tagsMeta("old"), "old", "", Meta{{"id", "a1"}, {"title", "T"}}, true},
		{"scalar other", tagsMeta("x"), "old", "new", tagsMeta("x"), false},
		{"list in place", tagsMeta([]any{"a", "old", "b"}), "old", "new", tagsMeta([]any{"a", "new", "b"}), true},
		{"merge keeps the first target after", tagsMeta([]any{"old", "a", "new"}), "old", "new", tagsMeta([]any{"new", "a"}), true},
		{"merge keeps the first target before", tagsMeta([]any{"new", "a", "old"}), "old", "new", tagsMeta([]any{"new", "a"}), true},
		{"from twice becomes one", tagsMeta([]any{"old", "a", "old"}), "old", "new", tagsMeta([]any{"new", "a"}), true},
		{"delete from list", tagsMeta([]any{"a", "old", "b"}), "old", "", tagsMeta([]any{"a", "b"}), true},
		{"empty list drops the key", tagsMeta([]any{"old"}), "old", "", Meta{{"id", "a1"}, {"title", "T"}}, true},
		{"non-strings stay", tagsMeta([]any{int64(1), "old", true, nil}), "old", "new", tagsMeta([]any{int64(1), "new", true, nil}), true},
		{"non-strings keep a list alive", tagsMeta([]any{"old", int64(3)}), "old", "", tagsMeta([]any{int64(3)}), true},
		{"no match", tagsMeta([]any{"a", "b"}), "old", "new", tagsMeta([]any{"a", "b"}), false},
		{"case differs", tagsMeta([]any{"Old"}), "old", "new", tagsMeta([]any{"Old"}), false},
		{"prefix is not a match", tagsMeta([]any{"old/b"}), "old", "new", tagsMeta([]any{"old/b"}), false},
		{"no tags key", Meta{{"id", "a1"}}, "old", "new", Meta{{"id", "a1"}}, false},
		{"same name", tagsMeta("old"), "old", "old", tagsMeta("old"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := tc.in.Clone()
			got, ok := ReplaceTag(tc.in, tc.from, tc.to)
			if ok != tc.changed || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v %v, want %v %v", got, ok, tc.want, tc.changed)
			}
			if !reflect.DeepEqual(tc.in, orig) {
				t.Fatalf("input changed: %v", tc.in)
			}
		})
	}
}

// The rest of the file stays as it was: only the tags line is rewritten.
func TestReplaceTagKeepsTheRestOfTheFile(t *testing.T) {
	src := "---\n# kept comment\nid: a1\ntags:\n  - old\n  - keep\ntitle: \"T\"   # tail\n---\n\nbody\n"
	doc := Parse([]byte(src))
	meta, ok := ReplaceTag(doc.Meta(), "old", "new")
	if !ok {
		t.Fatal("no change")
	}
	if err := doc.SetMeta(meta); err != nil {
		t.Fatal(err)
	}
	got := string(doc.Bytes())
	if !strings.Contains(got, "# kept comment") || !strings.Contains(got, "# tail") || !strings.HasSuffix(got, "\n\nbody\n") || !strings.Contains(got, "new") || strings.Contains(got, "old") {
		t.Fatalf("file:\n%s", got)
	}
}

// Seeded random lists: replacing twice changes nothing more, and the target
// never stands twice.
func TestReplaceTagRandomLists(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	names := []string{"a", "b", "c", "d", ""}
	for n := 0; n < 500; n++ {
		list := make([]any, rng.Intn(7))
		for i := range list {
			if rng.Intn(6) == 0 {
				list[i] = int64(i)
			} else {
				list[i] = names[rng.Intn(len(names)-1)]
			}
		}
		from := names[rng.Intn(4)]
		to := names[rng.Intn(5)]
		if from == to {
			continue
		}
		once, changed := ReplaceTag(tagsMeta(list), from, to)
		if !changed {
			continue
		}
		twice, again := ReplaceTag(once, from, to)
		if again || !reflect.DeepEqual(once, twice) {
			t.Fatalf("not idempotent: %v -> %v -> %v", list, once, twice)
		}
		count := 0
		for _, tag := range once.Tags() {
			if tag == to {
				count++
			}
			if tag == from {
				t.Fatalf("from stays: %v -> %v", list, once)
			}
		}
		if count > 1 {
			t.Fatalf("target twice: %v -> %v", list, once)
		}
	}
}

// The tags value of a file is edited where it is written: only the matching
// elements change or go, and what is around them (comments, the other
// elements as written, an anchor) stays, as does every other line of the file.
func TestDocReplaceTagEditsTheFileInPlace(t *testing.T) {
	for _, tc := range []struct {
		name, src, from, to, want string
	}{
		{"flow list with a comment",
			"---\nid: a1\ntags: [old, x] # c\ntitle: 'T'   # tail\n\nlist:\n    - a\n---\nbody\n", "old", "new",
			"---\nid: a1\ntags: [new, x] # c\ntitle: 'T'   # tail\n\nlist:\n    - a\n---\nbody\n"},
		{"block list with comments",
			"---\n# head\nid: a1\ntags:\n  - old # c1\n  - x # c2\nnote:   \"kept\"\n---\nbody\n", "old", "new",
			"---\n# head\nid: a1\ntags:\n  - new # c1\n  - x # c2\nnote:   \"kept\"\n---\nbody\n"},
		{"elements that are not text stay as written",
			"---\nid: a1\ntags: [old, 1, true, 0x10]\n---\n", "old", "new",
			"---\nid: a1\ntags: [new, 1, true, 0x10]\n---\n"},
		{"an anchor stays on the value its aliases name",
			"---\nid: a1\ntags: &t [old, x]\nalso: *t\n---\n", "old", "new",
			"---\nid: a1\ntags: &t [new, x]\nalso: *t\n---\n"},
		{"merge drops the second and keeps the comment of the first",
			"---\nid: a1\ntags:\n  - old # c1\n  - new # c2\n---\n", "old", "new",
			"---\nid: a1\ntags:\n  - new # c1\n---\n"},
		{"delete from a list",
			"---\nid: a1\ntags: [a, old, 2]  # c\nz: 1\n---\n", "old", "",
			"---\nid: a1\ntags: [a, 2] # c\nz: 1\n---\n"},
		{"delete the last drops the key and keeps the lines around it",
			"---\nid: a1\n\n# about the tags\ntags: [old]\n\nz:   1\n---\n", "old", "",
			"---\nid: a1\n\n# about the tags\n\nz:   1\n---\n"},
		{"a scalar keeps its comment",
			"---\nid: a1\ntags: old # c\nz: 1\n---\n", "old", "new",
			"---\nid: a1\ntags: new # c\nz: 1\n---\n"},
		{"the last field, with a comment after it",
			"---\nid: a1\ntags:\n- x\n- old\n\n# the end\n---\nbody\n", "old", "z",
			"---\nid: a1\ntags:\n  - x\n  - z\n\n# the end\n---\nbody\n"},
		{"an alias as the value is not changed where its anchor is",
			"---\nid: a1\nkinds: &k [old, x]\ntags: *k\n---\n", "old", "new",
			"---\nid: a1\nkinds: &k [old, x]\ntags: [new, x]\n---\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := Parse([]byte(tc.src))
			want, _ := ReplaceTag(doc.Meta(), tc.from, tc.to)
			changed, err := doc.ReplaceTag(tc.from, tc.to)
			if err != nil || !changed {
				t.Fatalf("%v %v", changed, err)
			}
			if got := string(doc.Bytes()); got != tc.want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, tc.want)
			}
			again := Parse(doc.Bytes())
			if !again.HasHeader() {
				t.Fatalf("problems %v", again.Problems())
			}
			if !reflect.DeepEqual(again.Meta().Tags(), want.Tags()) || !reflect.DeepEqual(doc.Meta().Tags(), want.Tags()) {
				t.Fatalf("tags %v, want %v", again.Meta().Tags(), want.Tags())
			}
		})
	}
}

// No matching tag: nothing changes, not a byte.
func TestDocReplaceTagWithoutAMatch(t *testing.T) {
	src := "---\nid: a1\ntags: [a,b]   # c\n---\nbody\n"
	doc := Parse([]byte(src))
	if changed, err := doc.ReplaceTag("old", "new"); changed || err != nil {
		t.Fatalf("%v %v", changed, err)
	}
	if got := string(doc.Bytes()); got != src {
		t.Fatalf("%s", got)
	}
}

// A header written as one {…} mapping has no lines of its own for the tags:
// it is written again from its nodes, and reads with the new tag.
func TestDocReplaceTagInAFlowHeader(t *testing.T) {
	doc := Parse([]byte("---\n{id: a1, tags: [old, 1], t: x} # c\n---\nbody\n"))
	if changed, err := doc.ReplaceTag("old", "new"); !changed || err != nil {
		t.Fatalf("%v %v", changed, err)
	}
	again := Parse(doc.Bytes())
	if !again.HasHeader() || !reflect.DeepEqual(again.Meta().Tags(), []string{"new", "1"}) || again.Body != "body\n" || !strings.Contains(string(doc.Bytes()), "# c") {
		t.Fatalf("%s", doc.Bytes())
	}
}
