package space

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The keys the server makes in space.yml, tags.yml and prefs.yml read as their
// text to a YAML 1.1 and a 1.2 reader: a folder, a tag, a key of a view or a
// preference named `yes`, `on`, `=` is quoted.
func TestKeysTheServerMakesInSettingsAreQuotedWhereNeeded(t *testing.T) {
	t.Parallel()
	s := open(t)
	if _, err := putCurrent(s, "wenan", allKinds()); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, s, "yes", meta("title", "x"), "x\n")
	if _, err := s.BindFolder(Author{}, "yes", "wenan"); err != nil {
		t.Fatal(err)
	}
	mustPutViews(t, s, folderScope("yes"), View{Name: "v", Layout: "list", Extra: map[string]any{"=": int64(1), "off": map[string]any{"y": "n"}}})
	if got := spaceYML(s.Root()); !strings.Contains(got, "\n  \"yes\":\n") || !strings.Contains(got, "\n        \"=\": 1\n") || !strings.Contains(got, "\n        \"off\":\n          \"y\": \"n\"\n") {
		t.Errorf("space.yml:\n%s", got)
	}
	if err := s.SetTagColor(Author{}, "on", "blue"); err != nil {
		t.Fatal(err)
	}
	tags, _ := os.ReadFile(filepath.Join(s.Root(), tagsFile))
	if !strings.Contains(string(tags), "\n  \"on\":\n") {
		t.Errorf("tags.yml:\n%s", tags)
	}
	if err := s.WritePrefs(Author{}, func(p map[string]any) bool { p["no"] = "="; p["="] = map[string]any{"1:20": true}; return true }); err != nil {
		t.Fatal(err)
	}
	prefs, _ := os.ReadFile(filepath.Join(s.Root(), PrefsFile))
	if !strings.Contains(string(prefs), "\n\"no\": \"=\"\n") || !strings.Contains(string(prefs), "\n\"=\":\n  \"1:20\": true\n") {
		t.Errorf("prefs.yml:\n%s", prefs)
	}
	// And they read back as their text.
	l, _ := s.Views(folderScope("yes"))
	if len(l.Views) != 1 || l.Views[0].Extra["="] != int64(1) {
		t.Errorf("views: %+v", l.Views)
	}
	if c := s.TagColors(); c["on"] != "blue" {
		t.Errorf("tag colours: %v", c)
	}
	if p, _ := s.ReadPrefs(); p["no"] != "=" {
		t.Errorf("prefs: %v", p)
	}
}
