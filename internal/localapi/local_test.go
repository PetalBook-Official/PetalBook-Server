package localapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/space"
)

func openSpace(t *testing.T) *space.Space {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	sp, err := space.Open(space.Options{Root: filepath.Join(t.TempDir(), "space"), Name: "Notes", CommitIdle: time.Hour, CommitMax: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sp.Close() })
	return sp
}

func local(t *testing.T, opt LocalOptions, extra ...localRoute) *Local {
	t.Helper()
	opt.Space = openSpace(t)
	st, err := localstate.Open(context.Background(), filepath.Join(t.TempDir(), "local.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	opt.State = st
	l, err := newLocal(context.Background(), opt, append(append([]localRoute{}, localRoutes...), extra...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

func get(t *testing.T, h http.Handler, path string, headers ...string) (int, string, http.Header) {
	t.Helper()
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "127.0.0.1:8080"
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	return answer(t, h, r)
}

// What the engine does not have answers 404 as an unknown route: MCP, the
// settings a server reports, any route of accounts mode.
func TestTheEngineHasNoServerRoutes(t *testing.T) {
	t.Parallel()
	l := local(t, LocalOptions{})
	for _, p := range []string{"/mcp", "/api/settings", "/api/users", "/api/admin/dashboard"} {
		if got, code, _ := get(t, l, p); got != 404 || code != "not_found" {
			t.Errorf("%s: %d %s", p, got, code)
		}
	}
}

// A space route reaches its handler with the one space opened, and only for
// the id the single-user server gives it.
func TestTheEngineOpensItsOneSpace(t *testing.T) {
	t.Parallel()
	var seen *Call
	probe := localRoute{"GET", "/api/spaces/{space}/probe", localSpace, false, false, false, func(h *Handlers, c *Call) {
		seen = c
		WriteJSON(c.W, http.StatusOK, map[string]bool{"ok": true})
	}}
	l := local(t, LocalOptions{Inbox: "收件箱", MaxUpload: 4096}, probe)
	if got, code, _ := get(t, l, "/api/spaces/other/probe"); got != 404 || code != "not_found" || seen != nil {
		t.Fatalf("another space: %d %s", got, code)
	}
	if got, _, _ := get(t, l, "/api/spaces/default/probe"); got != 200 || seen == nil {
		t.Fatalf("the space: %d", got)
	}
	o := seen.Space
	if o == nil || o.Space != l.opt.Space || o.ID != "default" || o.Name != "Notes" || o.Inbox != "收件箱" || !o.CanManage || o.ViaAdmin || seen.UserID != LocalUserID {
		t.Fatalf("%+v %+v", seen, o)
	}
	if n := space.MaxFileFrom(seen.R.Context()); n != 4096 {
		t.Fatalf("the file limit in the context: %d", n)
	}
	// A token on a route a token may not use is refused as such.
	if got, code, _ := get(t, l, "/api/spaces/default/probe", "Authorization", "Bearer x"); got != 403 || code != "token_scope" {
		t.Fatalf("a token: %d %s", got, code)
	}
}

// The engine answers only on loopback names, and to the origins it is told of.
func TestTheEngineGuardsItsDoor(t *testing.T) {
	t.Parallel()
	l := local(t, LocalOptions{AllowOrigins: []string{"http://LOCALHOST:5173/"}})
	if got, _, _ := get(t, l, "/api/meta", "Origin", "http://localhost:5173"); got != 200 {
		t.Errorf("an allowed origin: %d", got)
	}
	if got, code, _ := get(t, l, "/api/meta", "Origin", "http://localhost:5174"); got != 403 || code != "forbidden" {
		t.Errorf("another origin: %d %s", got, code)
	}
	r := httptest.NewRequest("GET", "/api/meta", nil)
	r.Host = "rebound.example"
	if got, code, _ := answer(t, l, r); got != 403 || code != "forbidden" {
		t.Errorf("a name that is not loopback: %d %s", got, code)
	}
}
