package githubapptest

import (
	"net/http"
	"strconv"
	"strings"
)

// Hook is a repository webhook as the fake keeps it.
type Hook struct {
	ID          int64
	Repo        string // lower "owner/name"
	URL, Secret string
	Events      []string
	ContentType string
}

// Hooks lists the webhooks of a repository ("owner/name").
func (f *Fake) Hooks(full string) []Hook {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Hook
	for _, h := range f.hooks {
		if h.Repo == strings.ToLower(full) {
			out = append(out, *h)
		}
	}
	return out
}

// serveHook makes and deletes repository webhooks. Only a person's own token
// does (an installation's needs the "Repository webhooks" permission, which the
// App does not ask for); one who cannot push to the repository is told it is not found.
func (f *Fake) serveHook(w http.ResponseWriter, r *http.Request, p principal, seg []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.ToLower(seg[1] + "/" + seg[2])
	rp := f.repos[key]
	if p.kind != "user" {
		apiError(w, 403, "Resource not accessible by integration")
		return
	}
	if rp == nil || !f.canPush(p.login, rp) {
		apiError(w, 404, "Not Found")
		return
	}
	if r.Method == "DELETE" {
		n, _ := strconv.ParseInt(seg[4], 10, 64)
		h := f.hooks[n]
		if h == nil || h.Repo != key {
			apiError(w, 404, "Not Found")
			return
		}
		delete(f.hooks, n)
		w.WriteHeader(204)
		return
	}
	var b struct {
		Name   string            `json:"name"`
		Events []string          `json:"events"`
		Config map[string]string `json:"config"`
	}
	readBody(r, &b)
	h := &Hook{ID: f.id(), Repo: key, URL: b.Config["url"], Secret: b.Config["secret"], Events: b.Events, ContentType: b.Config["content_type"]}
	f.hooks[h.ID] = h
	writeJSON(w, 201, map[string]any{"id": h.ID, "name": "web", "active": true, "events": h.Events})
}
