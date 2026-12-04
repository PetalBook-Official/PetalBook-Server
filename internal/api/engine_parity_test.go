package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/drafts"
	"petalbook.app/server/internal/localapi"
	"petalbook.app/server/internal/space"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store/storetest"
)

// The client-only engine (localapi.NewLocal) answers as the single-user server
// does. Both are given a new space of the same name and the same requests, in
// one scripted sequence; every answer must have the same status, the same
// headers that matter to a client, and the same JSON, but for the times.
// The sequence grows as routes move into localapi.

// parityHeaders are the headers compared: what a client reads.
var parityHeaders = []string{"Content-Type", "Cache-Control", "Allow", "WWW-Authenticate", "Retry-After", "X-Content-Type-Options"}

// parityTimes are the keys whose values are times, compared by form only: the
// two were made a moment apart.
var parityTimes = map[string]bool{"created": true, "updated": true}

type parityStep struct {
	name, method, path, body string
	// headers are name, value pairs; the request is sent to 127.0.0.1:8080 as
	// a JSON request unless they say otherwise.
	headers []string
}

func TestEngineAnswersAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	open := func(name string) *space.Space {
		sp, err := space.Open(space.Options{Root: filepath.Join(t.TempDir(), name), Name: "同名", CommitIdle: time.Hour, CommitMax: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sp.Close() })
		return sp
	}
	// The server in single-user mode, as "petalbook serve --space" makes it on a loopback address.
	ssp := open("server")
	st := storetest.Open(t, "sqlite")
	mgr, err := spaces.NewSingle(context.Background(), st, ssp, nil)
	if err != nil {
		t.Fatal(err)
	}
	drf, err := drafts.New(context.Background(), st, mgr, drafts.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := api.New(api.Options{Store: st, Spaces: mgr, Drafts: drf, Version: "parity-1", RestrictHost: true})
	t.Cleanup(server.Close)
	engine := localapi.NewLocal(localapi.LocalOptions{Space: open("engine"), Version: "parity-1"})
	t.Cleanup(engine.Close)

	steps := []parityStep{
		{name: "meta", method: "GET", path: "/api/meta"},
		{name: "session", method: "GET", path: "/api/session"},
		{name: "spaces", method: "GET", path: "/api/spaces"},
		{name: "another scheme of Authorization is not a token", method: "GET", path: "/api/session", headers: []string{"Authorization", "Basic YTpi"}},
		{name: "the tenant header is ignored", method: "GET", path: "/api/spaces", headers: []string{"X-PetalBook-Tenant", "elsewhere"}},
		{name: "loopback origin on the port", method: "GET", path: "/api/meta", headers: []string{"Origin", "http://localhost:8080"}},

		{name: "unknown route", method: "GET", path: "/api/nothing"},
		{name: "a route of accounts mode", method: "GET", path: "/api/users"},
		{name: "a route of accounts mode, written", method: "PUT", path: "/api/users/x", body: "{}"},
		{name: "wrong method", method: "POST", path: "/api/meta", body: "{}"},
		{name: "wrong method where accounts mode has it", method: "DELETE", path: "/api/spaces"},
		{name: "a route of accounts mode beside one the engine has", method: "POST", path: "/api/spaces", body: "{}"},
		{name: "a route of accounts mode beside one the engine has, in a view", method: "POST", path: "/api/spaces", body: "{}", headers: []string{"PetalBook-View-As", "v1"}},
		{name: "no JSON type", method: "POST", path: "/api/meta", headers: []string{"Content-Type", ""}},
		{name: "a form's type", method: "POST", path: "/api/spaces", body: "a=b", headers: []string{"Content-Type", "application/x-www-form-urlencoded"}},
		{name: "cross-site", method: "GET", path: "/api/meta", headers: []string{"Sec-Fetch-Site", "cross-site"}},
		{name: "another site's origin", method: "GET", path: "/api/meta", headers: []string{"Origin", "http://evil.example"}},
		{name: "loopback origin on another port", method: "GET", path: "/api/meta", headers: []string{"Origin", "http://127.0.0.1:9999"}},
		{name: "a name that is not loopback", method: "GET", path: "/api/meta", headers: []string{"Host", "evil.example"}},
		{name: "an unknown token", method: "GET", path: "/api/meta", headers: []string{"Authorization", "Bearer pbt_unknown"}},
		{name: "an unknown token on the person's own route", method: "GET", path: "/api/spaces", headers: []string{"Authorization", "Bearer x"}},
		{name: "a view as a person", method: "GET", path: "/api/session", headers: []string{"PetalBook-View-As", "v1"}},
		{name: "a view as a person with a token", method: "GET", path: "/api/meta", headers: []string{"PetalBook-View-As", "v1", "Authorization", "Bearer x"}},
		{name: "an administration scope", method: "GET", path: "/api/spaces", headers: []string{"PetalBook-Scope", "tenant:x"}},
	}
	for _, s := range steps {
		want := paritySend(t, server, s)
		got := paritySend(t, engine, s)
		if want.status != got.status {
			t.Errorf("%s: status %d, the server's %d\n  engine: %s\n  server: %s", s.name, got.status, want.status, got.raw, want.raw)
			continue
		}
		for _, h := range parityHeaders {
			if got.header.Get(h) != want.header.Get(h) {
				t.Errorf("%s: %s %q, the server's %q", s.name, h, got.header.Get(h), want.header.Get(h))
			}
		}
		if !reflect.DeepEqual(got.body, want.body) {
			t.Errorf("%s: answers\n  %s\nthe server answers\n  %s", s.name, got.raw, want.raw)
		}
	}
}

type parityAnswer struct {
	status int
	header http.Header
	body   any // the JSON, with times normalised; the raw text when it is not JSON
	raw    string
}

func paritySend(t *testing.T, h http.Handler, s parityStep) parityAnswer {
	t.Helper()
	var body *strings.Reader
	if s.body != "" {
		body = strings.NewReader(s.body)
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(s.method, s.path, body)
	req.Host = "127.0.0.1:8080"
	if s.method != "GET" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(s.headers); i += 2 {
		switch {
		case s.headers[i] == "Host":
			req.Host = s.headers[i+1]
		case s.headers[i+1] == "":
			req.Header.Del(s.headers[i])
		default:
			req.Header.Set(s.headers[i], s.headers[i+1])
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	a := parityAnswer{status: rec.Code, header: rec.Header(), raw: strings.TrimSpace(rec.Body.String())}
	var v any
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err == nil {
		a.body = normaliseTimes(t, v)
	} else {
		a.body = a.raw
	}
	return a
}

// normaliseTimes replaces the value of every key of parityTimes by its form,
// after checking that it is a time as the API writes one.
func normaliseTimes(t *testing.T, v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if s, ok := e.(string); ok && parityTimes[k] {
				if _, err := time.Parse(time.RFC3339, s); err != nil {
					t.Errorf("%s: %q is not a time", k, s)
				}
				x[k] = "<time>"
				continue
			}
			x[k] = normaliseTimes(t, e)
		}
	case []any:
		for i, e := range x {
			x[i] = normaliseTimes(t, e)
		}
	}
	return v
}

// The engine's routes are routes of single-user mode, and it says of each what
// the server's route table says: whether it is on a space, takes a file, and
// is reached by a view as a person. (Whether a token may use it is checked
// against the server's own rule in engine_routes_internal_test.go.)
func TestEngineRoutesAreSingleUserRoutes(t *testing.T) {
	t.Parallel()
	server := map[string]api.RouteInfo{}
	for _, r := range api.Routes() {
		server[r.Method+" "+r.Pattern] = r
	}
	var served []localapi.Endpoint
	absent := map[string]bool{}
	for _, r := range localapi.LocalRoutes() {
		k := r.Method + " " + r.Pattern
		s, ok := server[k]
		switch {
		case !ok:
			t.Errorf("%s: the server has no such route", k)
		case s.AccountsOnly != r.Absent:
			t.Errorf("%s: the engine says it is a route of accounts mode it answers 404: %v; the server says accounts mode only: %v", k, r.Absent, s.AccountsOnly)
		case s.Viewable != r.Viewable:
			t.Errorf("%s: the engine says viewable %v; the server %v", k, r.Viewable, s.Viewable)
		case !r.Absent && (s.Space != r.Space || s.Upload != r.Upload):
			t.Errorf("%s: the engine says space %v, upload %v; the server %v, %v", k, r.Space, r.Upload, s.Space, s.Upload)
		}
		if r.Absent {
			absent[k] = true
		} else {
			served = append(served, localapi.Endpoint{Method: r.Method, Pattern: r.Pattern})
		}
	}
	// A route of accounts mode at a path the engine answers with another method
	// is one the engine must answer 404, as the single-user server does, and
	// not 405: it is listed as absent. One the engine does not need to list is
	// not listed.
	for k, s := range server {
		if !s.AccountsOnly {
			continue
		}
		methods := localapi.MethodsFor(served, samplePath(s.Pattern))
		if need := len(methods) > 0 && !slices.Contains(methods, s.Method); need != absent[k] {
			t.Errorf("%s: answered 405 by the engine unless listed as absent; listed: %v, needed: %v", k, absent[k], need)
		}
	}
}

// samplePath is a path the pattern matches.
func samplePath(pattern string) string {
	segs := strings.Split(pattern, "/")
	for i, s := range segs {
		if strings.HasSuffix(s, "...}") {
			segs[i] = "x/y"
		} else if strings.HasPrefix(s, "{") {
			segs[i] = "x"
		}
	}
	return strings.Join(segs, "/")
}
