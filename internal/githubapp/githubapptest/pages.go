package githubapptest

import (
	"context"
	"net/http"
	"strings"

	"petalbook.app/core/client/ghpages/ghtest"
)

// The Git Data API and the Pages setting of the fake's repositories (what a
// push to GitHub Pages uses): the objects are in client/ghpages/ghtest; this
// file says who may do what to them. A repository has no commit until
// SeedPagesRepo gives it one, as a new one made by the API does not.

type principalKey struct{}

func withPrincipal(r *http.Request, p principal) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
}

// GitData is the fake's repositories' objects, for a test to look at what a push left.
func (f *Fake) GitData() *ghtest.Fake { return f.gd }

// SeedPagesRepo makes the repository (which must exist) hold a first commit on
// its default branch main, or none when empty.
func (f *Fake) SeedPagesRepo(full string, empty bool) *ghtest.Repo {
	f.mu.Lock()
	rp := f.repos[strings.ToLower(full)]
	f.mu.Unlock()
	if rp == nil {
		f.t.Fatalf("githubapptest: no repository %s", full)
	}
	return f.gd.AddRepo(rp.Owner, rp.Name, empty)
}

// authorizeGitData is what the token of the request may do on a repository:
// need is read, write (Contents: write, or push access), pages_read and
// pages_write (Pages: read and write for an installation's token, administrator
// access for a person's).
func (f *Fake) authorizeGitData(r *http.Request, owner, name, need string) int {
	p, _ := r.Context().Value(principalKey{}).(principal)
	f.mu.Lock()
	defer f.mu.Unlock()
	rp := f.repos[strings.ToLower(owner+"/"+name)]
	if rp == nil {
		return 404
	}
	switch p.kind {
	case "user":
		switch need {
		case "read", "pages_read":
			if rp.Private && !f.canPush(p.login, rp) {
				return 404
			}
			return 0
		}
		if !f.canPush(p.login, rp) {
			if rp.Private {
				return 404
			}
			return 403
		}
		return 0
	case "installation":
		if !f.reachesAs(p, rp) {
			return 404
		}
		have := func(k, level string) bool {
			got := p.inst.perms[k]
			return got == "write" || got == "read" && level == "read"
		}
		ok := true
		switch need {
		case "read":
			ok = p.inst.perms["contents"] != ""
		case "write":
			ok = have("contents", "write")
		case "pages_read":
			ok = p.inst.perms["pages"] != ""
		case "pages_write":
			ok = have("pages", "write")
		}
		if !ok {
			return 403
		}
		return 0
	}
	return 403
}
