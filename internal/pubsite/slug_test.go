package pubsite

import (
	"reflect"
	"testing"

	"petalbook.app/core/engine/page"
)

func TestSlugsFromTitles(t *testing.T) {
	for in, want := range map[string]string{
		"Hello World":           "hello-world",
		"  Spaces   and_under ": "spaces-and-under",
		"Team: Q4 plans (2027)": "team-q4-plans-2027",
		"中文 标题":                 "中文-标题",
		"../etc/passwd":         "etcpasswd",
		"A/B?C#D%E":             "abcde",
		"":                      "",
		"---":                   "",
		"Ünïcode Ñame":          "ünïcode-ñame",
	} {
		if got := MakeSlug(in); got != want {
			t.Errorf("MakeSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSlugsCollideInOrderAndKeepOffTheRoutes(t *testing.T) {
	got := assign([]string{"notes", "notes", "Notes", "assets", "a", "notes"})
	want := []string{"notes", "notes-2", "Notes-3", "assets-2", "a", "notes-4"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestAPageAsksForItsHeadersSlugElseItsTitles(t *testing.T) {
	m := page.Meta{{Key: "title", Value: "A Title"}, {Key: "slug", Value: "my-own"}}
	if baseSlug(m) != "my-own" {
		t.Fatal(baseSlug(m))
	}
	m = page.Meta{{Key: "title", Value: "A Title"}, {Key: "slug", Value: "bad/slug"}}
	if baseSlug(m) != "a-title" {
		t.Fatal(baseSlug(m))
	}
	if baseSlug(page.Meta{}) != "page" {
		t.Fatal("untitled")
	}
}
