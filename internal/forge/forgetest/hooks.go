package forgetest

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Hook is a webhook as the fake keeps it: what a client asked for.
type Hook struct {
	ID     int64
	Repo   string // lower "owner/name"
	URL    string
	Secret string
	Branch string
	Events []string
	// Token is what GitLab calls the secret (sent as X-Gitlab-Token).
	SSL bool
}

// HookTests is how many test deliveries were asked for.
func (f *Fake) HookTests() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hookTests }

// Hooks lists the hooks of a repository ("owner/name").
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

// hookLevel is the level a person needs on a repository to manage its hooks.
const hookLevel = Maintainer

func (f *Fake) repoByKeyLocked(key string) *Repo {
	if n, err := strconv.ParseInt(key, 10, 64); err == nil {
		for _, x := range f.repos {
			if x.ID == n {
				return x
			}
		}
		return nil
	}
	if p, err := url.PathUnescape(key); err == nil {
		return f.repos[strings.ToLower(p)]
	}
	return nil
}

// hookCreate and hookDelete serve both platforms; the callers hold f.mu. gitlab
// says which shape the request and the answer have.
func (f *Fake) hookCreate(w http.ResponseWriter, r *http.Request, me *User, repo *Repo, gitlab bool) {
	if repo == nil || f.levelLocked(me.Login, repo) == 0 {
		writeJSON(w, 404, map[string]any{"message": "404 Not Found"})
		return
	}
	if f.levelLocked(me.Login, repo) < hookLevel {
		writeJSON(w, 403, map[string]any{"message": "You do not have permission to manage hooks"})
		return
	}
	if f.HookLimit > 0 && f.countHooksLocked(repo) >= f.HookLimit {
		writeJSON(w, 422, map[string]any{"message": "Validation Failed: too many hooks"})
		return
	}
	h := &Hook{ID: f.id(), Repo: strings.ToLower(repo.Owner + "/" + repo.Name)}
	if gitlab {
		var b struct {
			URL    string `json:"url"`
			Token  string `json:"token"`
			Push   bool   `json:"push_events"`
			Filter string `json:"push_events_branch_filter"`
			SSL    bool   `json:"enable_ssl_verification"`
		}
		readJSON(r, &b)
		h.URL, h.Secret, h.Branch, h.SSL = b.URL, b.Token, b.Filter, b.SSL
		if b.Push {
			h.Events = []string{"push"}
		}
	} else {
		var b struct {
			Type   string            `json:"type"`
			Events []string          `json:"events"`
			Filter string            `json:"branch_filter"`
			Config map[string]string `json:"config"`
		}
		readJSON(r, &b)
		h.URL, h.Secret, h.Branch, h.Events = b.Config["url"], b.Config["secret"], b.Filter, b.Events
	}
	f.hooks[h.ID] = h
	writeJSON(w, 201, map[string]any{"id": h.ID, "url": h.URL})
}

func (f *Fake) hookDelete(w http.ResponseWriter, me *User, repo *Repo, id string) {
	n, _ := strconv.ParseInt(id, 10, 64)
	h := f.hooks[n]
	if repo == nil || h == nil || h.Repo != strings.ToLower(repo.Owner+"/"+repo.Name) || f.levelLocked(me.Login, repo) < hookLevel {
		writeJSON(w, 404, map[string]any{"message": "404 Not Found"})
		return
	}
	delete(f.hooks, n)
	w.WriteHeader(204)
}

func (f *Fake) countHooksLocked(repo *Repo) int {
	n := 0
	for _, h := range f.hooks {
		if h.Repo == strings.ToLower(repo.Owner+"/"+repo.Name) {
			n++
		}
	}
	return n
}

// hookTest serves the request for a test delivery of a hook.
func (f *Fake) hookTest(w http.ResponseWriter, me *User, repo *Repo, id string) {
	n, _ := strconv.ParseInt(id, 10, 64)
	h := f.hooks[n]
	if repo == nil || h == nil || f.levelLocked(me.Login, repo) < hookLevel {
		writeJSON(w, 404, map[string]any{"message": "404 Not Found"})
		return
	}
	f.hookTests++
	w.WriteHeader(204)
}
