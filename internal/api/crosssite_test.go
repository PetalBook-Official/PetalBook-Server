package api_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth"
)

func TestCrossSiteRulesInAccountsMode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{public: "https://Notes.Example.test"}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.personalSpace()
		own := "https://notes.example.test"
		for _, tc := range []struct {
			name    string
			method  string
			path    string
			headers []string
			want    int
		}{
			{"own origin", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", own}, 201},
			{"own origin, upper case", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "https://NOTES.example.test"}, 201},
			{"same-origin fetch", "POST", "/api/spaces/" + sid + "/pages", []string{"Sec-Fetch-Site", "same-origin", "Origin", own}, 201},
			{"navigation", "GET", "/api/session", []string{"Sec-Fetch-Site", "none"}, 200},
			{"no headers (curl)", "POST", "/api/spaces/" + sid + "/pages", nil, 201},
			{"foreign origin", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "https://evil.example"}, 403},
			{"http version of our origin", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "http://notes.example.test"}, 403},
			{"other port", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "https://notes.example.test:8443"}, 403},
			{"subdomain", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "https://evil.notes.example.test"}, 403},
			{"null origin", "POST", "/api/spaces/" + sid + "/pages", []string{"Origin", "null"}, 403},
			{"cross-site fetch metadata", "POST", "/api/spaces/" + sid + "/pages", []string{"Sec-Fetch-Site", "cross-site"}, 403},
			{"same-site fetch metadata", "POST", "/api/spaces/" + sid + "/pages", []string{"Sec-Fetch-Site", "same-site"}, 403},
			{"cross-site read", "GET", "/api/session", []string{"Sec-Fetch-Site", "cross-site"}, 403},
			{"foreign origin read", "GET", "/api/spaces", []string{"Origin", "https://evil.example"}, 403},
			{"cross-site login", "POST", "/api/login", []string{"Origin", "https://evil.example"}, 403},
			{"no content type", "POST", "/api/spaces/" + sid + "/pages", []string{"Content-Type", ""}, 415},
		} {
			r := c.do(tc.method, tc.path, "{}", tc.headers...)
			if r.code != tc.want {
				t.Errorf("%s: %d %s", tc.name, r.code, r.raw)
			}
			if tc.want == 403 && r.body["error"] != "forbidden" {
				t.Errorf("%s: %s", tc.name, r.raw)
			}
		}
		// A refused request did nothing: only the four accepted creates above.
		if items := c.do("GET", "/api/spaces/"+sid+"/pages", nil).body["items"].([]any); len(items) != 4 {
			t.Fatalf("%d pages", len(items))
		}
	})
}

func TestOIDCCallbackIsExemptFromTheCrossSiteRules(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.newClient("")
		// The provider's redirect is cross-site by nature: it must get through to
		// the handler (here no provider is configured, so the handler refuses).
		r := c.do("GET", "/api/auth/oidc/x/callback?state=x&code=y", nil, "Sec-Fetch-Site", "cross-site", "Origin", "https://idp.example")
		if r.code != 303 || r.resp.Header.Get("Location") != "/login?sso_error=provider_unavailable" {
			t.Fatalf("%d %s %s", r.code, r.resp.Header.Get("Location"), r.raw)
		}
		// The answer a provider posts (form_post) is cross-site too; it is
		// taken only for a provider that asked for it (none here).
		r = c.do("POST", "/api/auth/oidc/x/callback", "state=x&code=y", "Sec-Fetch-Site", "cross-site", "Origin", "https://idp.example", "Content-Type", "application/x-www-form-urlencoded")
		if r.code != 303 || r.resp.Header.Get("Location") != "/login?sso_error=provider_unavailable" {
			t.Fatalf("%d %s %s", r.code, r.resp.Header.Get("Location"), r.raw)
		}
		// Only those routes are exempt.
		c.do("GET", "/api/session", nil, "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")
		c.do("POST", "/api/auth/github/x/callback", "{}", "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")
		c.do("POST", "/api/auth/oidc/x/start", "{}", "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")
		c.do("POST", "/api/auth/oidc/x/y/callback", "{}", "Sec-Fetch-Site", "cross-site").want(t, 403, "forbidden")
		c.do("GET", "/api/auth/oidc/x/callback", nil, "Origin", "https://idp.example").want(t, 303, "")
	})
}

func TestWrongMethodAndUnknownRoutes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		r := c.do("GET", "/api/invites/accept", nil).want(t, 405, "invalid")
		if r.resp.Header.Get("Allow") != "POST" {
			t.Fatalf("Allow %q", r.resp.Header.Get("Allow"))
		}
		r = c.do("POST", "/api/invites/some-id", "{}").want(t, 405, "invalid")
		if r.resp.Header.Get("Allow") != "DELETE" {
			t.Fatalf("Allow %q", r.resp.Header.Get("Allow"))
		}
		c.do("PUT", "/api/session", "{}").want(t, 405, "invalid")
		c.do("GET", "/api/nothing", nil).want(t, 404, "not_found")
		c.do("GET", "/", nil).want(t, 404, "not_found")
	})
}

func TestCommitsCarryTheOwnerAsAuthor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		c := a.setup("kazuha", pw)
		sid := c.personalSpace()
		h, err := a.mgr.Open(ctx, mustUser(t, a, "kazuha"), sid)
		if err != nil {
			t.Fatal(err)
		}
		last := func() string {
			out, err := exec.Command("git", "-C", filepath.Join(a.dir, "spaces", sid), "log", "-1", "--format=%an <%ae>|%cn <%ce>").Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.TrimSpace(string(out))
		}
		const service = "PetalBook Test <svc@example.test>"
		id := mustUserID(t, a, "kazuha")
		person := func(name string) string { return name + " <" + id + "+kazuha@users.petalbook.invalid>|" + service }
		c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "one"}}).want(t, 201, "")
		h.Space.Flush()
		if got := last(); got != person("kazuha") {
			t.Fatalf("%q", got)
		}
		// A profile change applies to the next commit of the open space; the
		// address is not in it.
		c.unproved("k@example.test")
		c.do("PATCH", "/api/account", map[string]any{"name": "Kazuha Z"}).want(t, 200, "")
		c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "two"}}).want(t, 201, "")
		h.Space.Flush()
		if got := last(); got != person("Kazuha Z") {
			t.Fatalf("%q", got)
		}
		// Characters that would break the identity are dropped, not passed to Git.
		c.do("PATCH", "/api/account", map[string]any{"name": "A <b> C", "email": ""}).want(t, 200, "")
		c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "three"}}).want(t, 201, "")
		h.Space.Flush()
		if got := last(); got != person("A b C") {
			t.Fatalf("%q", got)
		}
		// A space created later gets the same treatment from its first commit.
		r := c.do("POST", "/api/spaces", map[string]any{"name": "More"}).want(t, 201, "")
		nsid := r.body["id"].(string)
		c.do("POST", "/api/spaces/"+nsid+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 201, "")
		nh, _ := a.mgr.Open(ctx, mustUser(t, a, "kazuha"), nsid)
		nh.Space.Flush()
		out, _ := exec.Command("git", "-C", filepath.Join(a.dir, "spaces", nsid), "log", "-1", "--format=%an|%cn").Output()
		if strings.TrimSpace(string(out)) != "A b C|PetalBook Test" {
			t.Fatalf("%q", out)
		}
	})
}

// The first commit of a new account's space is made before the account's row.
// It names the account that was made, also when the first choice of a username
// was taken, and never its address.
func TestTheFirstCommitOfAnAccountNamesItAndNotItsAddress(t *testing.T) {
	needGit(t)
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		a.setup("kazuha", pw)
		a.usernames.note("Li Wen", "kazuha")
		for _, verified := range []bool{true, false} {
			u, err := a.auth.CreateUser(ctx, auth.CreateParams{Name: "Li Wen", Role: "member", Password: pw,
				Email: fmt.Sprintf("secret-%v@mail.example", verified), EmailVerified: verified})
			if err != nil {
				t.Fatal(err)
			}
			if u.Email == "" || u.Username == "kazuha" {
				t.Fatalf("%+v", u)
			}
			l, err := a.mgr.List(ctx, u.ID)
			if err != nil || len(l) != 1 {
				t.Fatalf("%+v %v", l, err)
			}
			h, err := a.mgr.Open(ctx, *u, l[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			h.Space.Flush()
			h.Release()
			out, err := exec.Command("git", "-C", filepath.Join(a.dir, "spaces", l[0].ID), "log", "--all", "--format=%an <%ae>").Output()
			if err != nil {
				t.Fatal(err)
			}
			want := "Li Wen <" + u.ID + "+" + u.Username + "@users.petalbook.invalid>"
			n := 0
			for line := range strings.Lines(string(out)) {
				n++
				if got := strings.TrimSpace(line); got != want && got != "PetalBook Test <svc@example.test>" {
					t.Fatalf("%q, want %q", got, want)
				}
			}
			if n == 0 || !strings.Contains(string(out), want) {
				t.Fatalf("no commit of the person:\n%s", out)
			}
		}
		// Nothing staged is left of the tries that were given up.
		if ents, err := os.ReadDir(filepath.Join(a.dir, "staging")); err != nil || len(ents) != 0 {
			t.Fatalf("%v %v", ents, err)
		}
	})
}
