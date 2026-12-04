package space

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A float in a view that is a whole number (2.0 from a client) is written so
// that it reads back as a float: in a space.yml with anchors, where what the
// file means is checked after the write, the save keeps the anchors (a float
// read back as an integer counted as a change of meaning), and the view reads
// back with its numbers as they were sent.
func TestAWholeFloatInAViewIsWrittenAndReadAsAFloat(t *testing.T) {
	t.Parallel()
	s := open(t)
	for _, f := range []string{"A", "B", "C", "D", "E"} {
		mustCreate(t, s, f, meta("title", f), "x\n")
	}
	writeSpaceYML(t, s, sharedSettings)
	l, _ := s.Views(folderScope("E"))
	l.Views[0].Filter = []ViewFilter{{Key: "rating", Op: "in", Values: []any{2.0, int64(3)}}}
	l.Views[0].Extra = map[string]any{"width": 1.0}
	if _, err := s.PutViews(Author{}, folderScope("E"), l.Rev, l.Views); err != nil {
		t.Fatal(err)
	}
	got := spaceYML(s.Root())
	if !strings.Contains(got, "values: [2.0, 3]") || !strings.Contains(got, "width: 1.0") || strings.Contains(got, "!!") {
		t.Errorf("written:\n%s", got)
	}
	// The edit means nothing to the other entries, so the anchors stay.
	if !strings.Contains(got, "&defaults") || !strings.Contains(got, "*c") {
		t.Errorf("the anchors were written out:\n%s", got)
	}
	l, _ = s.Views(folderScope("E"))
	v := l.Views[0]
	if len(v.Filter) != 1 || len(v.Filter[0].Values) != 2 {
		t.Fatalf("read back: %+v", v)
	}
	if x, ok := v.Filter[0].Values[0].(float64); !ok || x != 2 {
		t.Errorf("2.0 reads back as %#v", v.Filter[0].Values[0])
	}
	if x, ok := v.Filter[0].Values[1].(int64); !ok || x != 3 {
		t.Errorf("3 reads back as %#v", v.Filter[0].Values[1])
	}
	if x, ok := v.Extra["width"].(float64); !ok || x != 1 {
		t.Errorf("width reads back as %#v", v.Extra["width"])
	}
	// Saved again as it reads, the file stays as it is.
	if _, err := s.PutViews(Author{}, folderScope("E"), l.Rev, l.Views); err != nil {
		t.Fatal(err)
	}
	if again := spaceYML(s.Root()); again != got {
		t.Errorf("saved again:\n%s\nfirst:\n%s", again, got)
	}
}

// Preferences keep the type of a number too.
func TestAWholeFloatInThePreferencesStaysAFloat(t *testing.T) {
	t.Parallel()
	s := open(t)
	if err := s.WritePrefs(Author{}, func(p map[string]any) bool { p["zoom"] = 1.0; p["count"] = int64(1); return true }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(s.Root(), PrefsFile))
	if !strings.Contains(string(b), "zoom: 1.0\n") || !strings.Contains(string(b), "count: 1\n") {
		t.Errorf("written:\n%s", b)
	}
	p, err := s.ReadPrefs()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p["zoom"].(float64); !ok {
		t.Errorf("zoom reads back as %#v", p["zoom"])
	}
}
