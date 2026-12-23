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
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/localapi"
	"petalbook.app/core/client/localstate"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store/storetest"
)

// The client-only engine (localapi.NewLocal) answers as the single-user server
// does. Both are given a new space of the same name and the same requests, in
// one scripted sequence; every answer must have the same status, the same
// headers that matter to a client, and the same JSON, but for the times.
// The sequence grows as routes move into localapi.

// parityHeaders are the headers compared: what a client reads.
var parityHeaders = []string{"Content-Type", "Cache-Control", "Allow", "WWW-Authenticate", "Retry-After", "X-Content-Type-Options",
	"Location", "Content-Disposition", "Content-Security-Policy"}

// parityTimes are the keys whose values are times, compared by form only: the
// two were made a moment apart.
var parityTimes = map[string]bool{"created": true, "updated": true, "time": true}

// parityOpaque are the keys of values the API gives out to be handed back
// unread (a cursor, a rev of the pins): they carry what the two hosts made at
// different moments, so only whether there is one is compared.
var parityOpaque = map[string]bool{"next": true, "pinsRev": true}

// parityDurations are the keys of how long something took, in the units of
// the answer: only that they are numbers is compared.
var parityDurations = map[string]bool{"ms": true}

type parityStep struct {
	name, method, path, body string
	// headers are name, value pairs; the request is sent to 127.0.0.1:8080 as
	// a JSON request unless they say otherwise.
	headers []string
	// capture names what to keep of the answer for the steps after it: a key
	// of its JSON object ("id") or a header ("header:ETag"), under a name.
	capture map[string]string
}

// parityPair is the single-user server and the engine, each on a new space of
// the same name. vars are the values the two differ in (ids, revs, commits),
// by name, for each host: a step names one as {name} and the answers are
// compared with every var replaced by its name.
type parityPair struct {
	server, engine         http.Handler
	serverSp, engineSp     *space.Space
	serverVars, engineVars map[string]string
}

func newParityPair(t *testing.T) *parityPair {
	t.Helper()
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
	esp := open("engine")
	est, err := localstate.Open(context.Background(), filepath.Join(t.TempDir(), "local.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { est.Close() })
	engine, err := localapi.NewLocal(context.Background(), localapi.LocalOptions{Space: esp, State: est, Version: "parity-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return &parityPair{server: server, engine: engine, serverSp: ssp, engineSp: esp, serverVars: map[string]string{}, engineVars: map[string]string{}}
}

// each runs f on both hosts' spaces and variables, in turn.
func (p *parityPair) each(f func(sp *space.Space, vars map[string]string)) {
	f(p.serverSp, p.serverVars)
	f(p.engineSp, p.engineVars)
}

// run sends every step to both hosts and compares the answers.
func (p *parityPair) run(t *testing.T, steps []parityStep) {
	t.Helper()
	for _, s := range steps {
		want := paritySend(t, p.server, s, p.serverVars)
		got := paritySend(t, p.engine, s, p.engineVars)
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

func TestEngineAnswersAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)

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
	pair.run(t, steps)
}

type parityAnswer struct {
	status int
	header http.Header
	body   any // the JSON, with times normalised; the raw text when it is not JSON
	raw    string
}

func paritySend(t *testing.T, h http.Handler, s parityStep, vars map[string]string) parityAnswer {
	t.Helper()
	fill := func(in string) string {
		for k, v := range vars {
			in = strings.ReplaceAll(in, "{"+k+"}", v)
		}
		return in
	}
	req := httptest.NewRequest(s.method, fill(s.path), strings.NewReader(fill(s.body)))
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
			req.Header.Set(s.headers[i], fill(s.headers[i+1]))
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var v any
	jerr := json.Unmarshal(rec.Body.Bytes(), &v)
	for name, from := range s.capture {
		switch {
		case strings.HasPrefix(from, "header:"):
			vars[name] = rec.Header().Get(strings.TrimPrefix(from, "header:"))
		case jerr == nil:
			if str, ok := jsonAt(v, from).(string); ok {
				vars[name] = str
			}
		}
		if vars[name] == "" {
			t.Errorf("%s: the answer has no %s to keep: %s", s.name, from, rec.Body.String())
		}
	}
	// What the two hosts make differently is told by name.
	names := make([]string, 0, len(vars))
	for k := range vars {
		names = append(names, k)
	}
	// Longest values first, and by name among equals, so that the same
	// value is always called by the same name.
	slices.SortFunc(names, func(a, b string) int {
		if d := len(vars[b]) - len(vars[a]); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	named := func(in string) string {
		for _, k := range names {
			if vars[k] != "" {
				in = strings.ReplaceAll(in, vars[k], "{"+k+"}")
			}
		}
		return in
	}
	header := http.Header{}
	for k, vs := range rec.Header() {
		// A request's number is the server's own, random; the engine has none.
		if k == http.CanonicalHeaderKey(localapi.RequestNumberHeader) {
			continue
		}
		for _, x := range vs {
			header.Add(k, named(x))
		}
	}
	a := parityAnswer{status: rec.Code, header: header, raw: named(strings.TrimSpace(withoutNumber(t, rec.Header(), rec.Body.String())))}
	var out any
	if err := json.Unmarshal([]byte(a.raw), &out); err == nil {
		a.body = normaliseTimes(t, out)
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
				// A page's created is a day, the rest are moments.
				if _, err := time.Parse(time.RFC3339, s); err != nil {
					if _, err := time.Parse("2006-01-02", s); err != nil {
						t.Errorf("%s: %q is not a time", k, s)
					}
				}
				x[k] = "<time>"
				continue
			}
			if s, ok := e.(string); ok && parityOpaque[k] && s != "" {
				x[k] = "<opaque>"
				continue
			}
			if _, ok := e.(float64); ok && parityDurations[k] {
				x[k] = "<duration>"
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

// jsonAt is the value at a dotted path of a decoded JSON value: object keys
// and list indexes ("items.0.commit"); nil when there is none.
func jsonAt(v any, path string) any {
	for _, k := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			v = x[k]
		case []any:
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}
