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
