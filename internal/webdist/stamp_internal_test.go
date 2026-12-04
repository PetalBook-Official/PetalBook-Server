package webdist

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCheck(t *testing.T) {
	for _, c := range []struct {
		stamp, core string
		ok          bool
		says        string
	}{
		{"v0.1.0", "v0.1.0", true, ""},
		{"v0.1.0", Devel, true, ""},
		{"", Devel, true, ""},
		{"v0.1.0", "v0.2.0", false, "built from Core v0.1.0, but this binary from Core v0.2.0"},
		{"", "v0.1.0", false, StampName},
		{"v0.1.0", "", false, "does not record"},
	} {
		err := check(c.stamp, c.core)
		if (err == nil) != c.ok || (err != nil && !strings.Contains(err.Error(), c.says)) {
			t.Errorf("check(%q, %q) = %v, want ok=%v saying %q", c.stamp, c.core, err, c.ok, c.says)
		}
	}
}

// The stamp is not a file of the web app: it cannot be opened, read or
// listed through FS, while every other file still can.
func TestTheStampIsHidden(t *testing.T) {
	fsys := withoutStamp{fstest.MapFS{
		"index.html":    {Data: []byte("<div id=\"root\">")},
		StampName:       {Data: []byte("v0.1.0\n")},
		"a.txt":         {Data: []byte("a")},
		"assets/app.js": {Data: []byte("js")},
	}}
	if _, err := fs.ReadFile(fsys, StampName); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("reading the stamp: %v, want not found", err)
	}
	if _, err := fs.Stat(fsys, StampName); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat of the stamp: %v, want not found", err)
	}
	if err := fstest.TestFS(fsys, "index.html", "a.txt", "assets/app.js"); err != nil {
		t.Error(err)
	}
	// One entry at a time, so a batch holds only the stamp.
	d, err := fsys.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var names []string
	for {
		list, err := d.(fs.ReadDirFile).ReadDir(1)
		for _, e := range list {
			names = append(names, e.Name())
		}
		if err != nil {
			break
		}
	}
	if got := strings.Join(names, " "); got != "a.txt assets index.html" {
		t.Errorf("listed one at a time: %s", got)
	}
}
