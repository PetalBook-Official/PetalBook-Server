package githubapptest

import (
	"net/http"
	"strings"
)

// blobRaw serves GET repositories/{id}/git/blobs/{sha}.
func (f *Fake) blobRaw(w http.ResponseWriter, r *http.Request, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	if len(seg) != 5 || seg[0] != "repositories" || seg[2] != "git" || seg[3] != "blobs" || r.Method != http.MethodGet {
		return false
	}
	f.Files.Record(r)
	if f.Files.Intercept(w, r) {
		return true
	}
	if _, ok := f.who(w, r); !ok {
		return true
	}
	if r.Header.Get("Accept") != "application/vnd.github.raw+json" {
		apiError(w, http.StatusBadRequest, "the fake serves raw blobs only")
		return true
	}
	f.Files.Serve(w, r, seg[4])
	return true
}
