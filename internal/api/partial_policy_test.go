package api_test

import (
	"context"
	"encoding/json"
	"testing"

	"petalbook.app/server/internal/remotehosts"
)

// A host the server has found unable to send contents on demand is refused
// unless the administrator allows complete copies, also by a plain address;
// GET /api/account/links says which hosts there are (docs/api.md, remoteHosts).
func TestAHostKnownNotToFilterIsNamedAndRefused(t *testing.T) {
	t.Parallel()
	opts := remoteOpts(&netSwitch{}, []string{"github.com", "git.example.org", "git.example.net:8443"}, false)
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		c := a.setup("root", pw)
		hosts := func() []any {
			return c.do("GET", "/api/account/links", nil).want(t, 200, "").body["remoteHosts"].([]any)
		}
		is := func(got []any, want string) {
			t.Helper()
			if b, err := json.Marshal(got); err != nil || string(b) != want {
				t.Fatalf("%s %v, want %s", b, err, want)
			}
		}
		is(hosts(), `[{"host":"github.com"},{"host":"git.example.org"},{"host":"git.example.net:8443"}]`)

		book := remotehosts.Of(a.st)
		for _, k := range []string{"git.example.org", "git.example.net:8443", "not.listed.example"} {
			if err := book.Put(context.Background(), k, remotehosts.No, a.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := book.Put(context.Background(), "github.com", remotehosts.Yes, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		is(hosts(), `[{"host":"github.com"},{"host":"git.example.org","partialSync":"no"},{"host":"git.example.net:8443","partialSync":"no"}]`)

		const url = "https://git.example.org/a/b.git"
		refused := func(r result) {
			t.Helper()
			r.want(t, 409, "partial_unsupported")
			if r.body["host"] != "git.example.org" {
				t.Fatal(r.raw)
			}
		}
		refused(c.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody(url)}))
		refused(c.do("PUT", "/api/spaces/"+c.personalSpace()+"/remote", connectBody(url)))
		// Allowed: the address gets as far as the host, which is not there.
		c.putSetting("storage.partial.unsupported", "allow").want(t, 200, "")
		if r := c.do("PUT", "/api/spaces/"+c.personalSpace()+"/remote", connectBody(url)); r.body["code"] == "partial_unsupported" {
			t.Fatal(r.raw)
		}
	})
}
