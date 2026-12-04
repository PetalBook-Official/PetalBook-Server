package main

import (
	"io/fs"
	"log/slog"

	"petalbook.app/core/client/webui"
	"petalbook.app/server/internal/webdist"
)

// webFS is the web app to serve: the one built in, unless there is none or it
// was built from another version of Core than this binary (webdist.Verify),
// in which case only the API is served and the log says why.
func webFS(log *slog.Logger) fs.FS {
	return checkedWeb(log, webdist.FS(), webdist.Verify)
}

func checkedWeb(log *slog.Logger, fsys fs.FS, verify func() error) fs.FS {
	if !webui.Built(fsys) {
		log.Warn("this binary has no web app built in (build it with make release); only the API is served")
		return nil
	}
	if err := verify(); err != nil {
		log.Error("the web app built into this binary is not served, only the API", "reason", err.Error())
		return nil
	}
	return fsys
}

// webStatus says, in one line, what webFS would do with the web app built
// into this binary: "built in, stamp ok" (it is served), "not built in", or
// "stamp mismatch: " and why it is not served.
func webStatus(fsys fs.FS, verify func() error) string {
	if !webui.Built(fsys) {
		return "not built in"
	}
	if err := verify(); err != nil {
		return "stamp mismatch: " + err.Error()
	}
	return "built in, stamp ok"
}
