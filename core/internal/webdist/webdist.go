// Package webdist holds the built web app embedded in the binary.
//
// The files are copied into dist/ by "make release"; in the repository the
// directory holds only a placeholder, so the binary builds on a fresh clone
// and then serves the API alone. The embed is a package of its own, and
// webui takes the file system as an argument, so that each binary can embed
// its own copy of the build.
package webdist

import (
	"embed"
	"io/fs"
)

// all: keeps names that start with a dot or an underscore.
//
//go:embed all:dist
var embedded embed.FS

// FS is the embedded web app, rooted at its index.html (or at the placeholder
// when it has not been built in; see webui.Built).
func FS() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil { // cannot happen: dist is part of the embed pattern
		return nil
	}
	return sub
}
