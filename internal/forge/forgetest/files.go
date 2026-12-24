package forgetest

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// reaches says whether the signed-in person may read the repository named the signed-in person may read by its id or
// by its id or its "owner/name".
func (f *Fake) reaches(w http.ResponseWriter, r *http.Request, key string) bool {
	me, ok := f.who(w, r)
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	repo := f.repos[strings.ToLower(key)]
	if id, err := strconv.ParseInt(key, 10, 64); err == nil {
		for _, x := range f.repos {
			if x.ID == id {
				repo = x
			}
		}
	}
	if repo == nil || f.levelLocked(me.Login, repo) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "404 Project Not Found"})
		return false
	}
	return true
}

// glFile serves GET projects/{id}/repository/blobs/{sha}/raw and HEAD
// projects/{id}/repository/files/{path}.
func (f *Fake) glFile(w http.ResponseWriter, r *http.Request, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	blob := len(seg) == 6 && seg[0] == "projects" && seg[3] == "blobs" && seg[5] == "raw" && r.Method == http.MethodGet
	head := len(seg) == 5 && seg[0] == "projects" && seg[3] == "files" && r.Method == http.MethodHead
	if !blob && !head {
		return false
	}
	f.Files.Record(r)
	if f.Files.Intercept(w, r) || !f.reaches(w, r, seg[1]) {
		return true
	}
	if blob {
		f.Files.Serve(w, r, seg[4])
		return true
	}
	p, _ := url.PathUnescape(seg[4])
	id := f.Files.ID(r.URL.Query().Get("ref"), p)
	n, ok := f.Files.Size(id)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return true
	}
	w.Header().Set("X-Gitlab-Size", strconv.Itoa(n))
	w.Header().Set("X-Gitlab-Blob-Id", id)
	return true
}

// gtFile serves GET repos/{owner}/{repo}/raw/{path}?ref=.
func (f *Fake) gtFile(w http.ResponseWriter, r *http.Request, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	if len(seg) < 5 || seg[0] != "repos" || seg[3] != "raw" || r.Method != http.MethodGet {
		return false
	}
	f.Files.Record(r)
	o, _ := url.PathUnescape(seg[1])
	n, _ := url.PathUnescape(seg[2])
	if f.Files.Intercept(w, r) || !f.reaches(w, r, o+"/"+n) {
		return true
	}
	parts := make([]string, 0, len(seg)-4)
	for _, s := range seg[4:] {
		p, _ := url.PathUnescape(s)
		parts = append(parts, p)
	}
	f.Files.Serve(w, r, f.Files.ID(r.URL.Query().Get("ref"), strings.Join(parts, "/")))
	return true
}
