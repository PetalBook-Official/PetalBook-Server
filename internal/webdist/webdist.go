// Package webdist holds the built web app embedded in the binary.
//
// The files are copied into dist/ by "make release"; in the repository the
// directory holds only a placeholder, so the binary builds on a fresh clone
// and then serves the API alone. The embed is a package of its own, and
// webui takes the file system as an argument, so that each binary can embed
// its own copy of the build.
//
// The web app is Core's (module petalbook.app/core). "make release" builds it
// from the source of the Core version the server is built against and writes
// that version into dist/.core-version (StampName). Verify compares the two, so
// a binary never serves a web app of another Core than its own Go code.
package webdist

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"runtime/debug"
	"strings"
)

// all: keeps names that start with a dot or an underscore.
//
//go:embed all:dist
var embedded embed.FS

// StampName is the file in dist/ that names the version of Core the web app
// was built from. FS does not serve it.
const StampName = ".core-version"

// Devel is the version of Core when the server was built against a directory
// of Core instead of a version (a go.work that replaces it with a checkout):
// any web app goes with it.
const Devel = "(devel)"

// coreModule is the module path of Core.
const coreModule = "petalbook.app/core"

// FS is the embedded web app, rooted at its index.html (or at the placeholder
// when it has not been built in; see webui.Built). The stamp is not part of it.
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil { // cannot happen: dist is part of the embed pattern
		return nil
	}
	return withoutStamp{sub}
}

// Stamp is the version of Core the embedded web app was built from, or ""
// when there is no stamp (only the placeholder is embedded).
func Stamp() string {
	b, err := embedded.ReadFile("dist/" + StampName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// CoreVersion is the version of Core this binary was built against, from the
// build information Go records: the version of the module that replaces
// petalbook.app/core when go.mod replaces it with one (the GitHub module),
// Devel when a directory replaces it, and "" when the binary does not record
// Core at all.
func CoreVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, d := range info.Deps {
		if d.Path != coreModule {
			continue
		}
		if r := d.Replace; r != nil {
			if r.Version == "" {
				return Devel
			}
			return r.Version
		}
		return d.Version
	}
	return ""
}

// Verify says why the embedded web app must not be served: it was built from
// another version of Core than the binary, or has no stamp. It is nil when the
// two agree, and whenever the binary was built against a directory of Core.
// Call it only when a web app is built in (webui.Built of FS).
func Verify() error {
	return check(Stamp(), CoreVersion())
}

func check(stamp, core string) error {
	switch {
	case core == Devel:
		return nil
	case core == "":
		return errors.New("this binary does not record which version of Core it was built against")
	case stamp == "":
		return fmt.Errorf("the web app has no %s, so which version of Core it was built from is unknown; build the binary with make release", StampName)
	case stamp != core:
		return fmt.Errorf("the web app was built from Core %s, but this binary from Core %s; build it again with make release", stamp, core)
	}
	return nil
}

// withoutStamp is a file system with the stamp left out: opening it fails as
// for a missing file, and directory listings skip it.
type withoutStamp struct{ fsys fs.FS }

func (w withoutStamp) Open(name string) (fs.File, error) {
	if name == StampName {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	f, err := w.fsys.Open(name)
	if err != nil || name != "." {
		return f, err
	}
	if d, ok := f.(fs.ReadDirFile); ok {
		return rootWithoutStamp{d}, nil
	}
	return f, nil
}

// rootWithoutStamp is the root directory, listed without the stamp.
type rootWithoutStamp struct{ fs.ReadDirFile }

func (r rootWithoutStamp) ReadDir(n int) ([]fs.DirEntry, error) {
	for {
		list, err := r.ReadDirFile.ReadDir(n)
		kept := list[:0]
		for _, e := range list {
			if e.Name() != StampName {
				kept = append(kept, e)
			}
		}
		// A batch that held only the stamp would read as the end of the
		// directory to a caller asking for n > 0 entries; read on instead.
		if n > 0 && len(kept) == 0 && len(list) > 0 && err == nil {
			continue
		}
		return kept, err
	}
}
