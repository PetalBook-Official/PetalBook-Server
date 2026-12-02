package space

import "testing"

// The guards of a settings file besides those of anchors.go: it is one
// mapping, in one document, and a key written twice counts as its last writing.
func TestASettingsFileIsOneMapping(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{"folders:\n  A: {type: t}\n", true},
		{"- a\n- b\n", false},
		{"just words\n", false},
		{"&a [x]\n", false},
		{"name: x\n--- \nname: y\n", false},
		{"folders: [A, B]\n", false},
		{"# only a comment\n", true},
		{"---\n# after the marker\n", true},
	} {
		_, err := spaceSettings.parse([]byte(c.text))
		if (err == nil) != c.ok {
			t.Errorf("%q: %v, want usable = %v", c.text, err, c.ok)
		}
	}
	doc, err := spaceSettings.parse([]byte("folders:\n  A: {type: first}\n  A: {type: last}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if b := bindingsOf(doc); len(b) != 1 || b[0].Type != "last" {
		t.Errorf("%+v", b)
	}
}
