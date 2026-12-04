package localapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/space"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// answer is the status, the error code (when the body is an error) and the
// headers of an answer.
func answer(t *testing.T, h http.Handler, r *http.Request) (int, string, http.Header) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var b struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	return w.Code, b.Error, w.Header()
}

func guarded(o GuardOptions) http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) { WriteJSON(w, http.StatusOK, map[string]bool{"ok": true}) }
	mux.HandleFunc("GET /api/things", ok)
	mux.HandleFunc("POST /api/things", ok)
	mux.HandleFunc("PUT /api/files/{path...}", ok)
	mux.HandleFunc("GET /api/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	o.Log = quiet
	o.BodyType = BodyTypeOf(mux, map[string]bool{"PUT /api/files/{path...}": true}, nil)
	return Wrap(mux, o)
}

func TestWrapRestrictsTheHost(t *testing.T) {
	t.Parallel()
	h := guarded(GuardOptions{RestrictHost: true, OriginHosts: map[string]bool{"notes.example": true}})
	for host, want := range map[string]int{
		"127.0.0.1:8080": 200, "localhost:8080": 200, "[::1]:8080": 200, "app.localhost": 200,
		"notes.example": 200, "evil.example": 403, "192.168.1.2:8080": 403,
	} {
		r := httptest.NewRequest("GET", "/api/things", nil)
		r.Host = host
		if got, code, _ := answer(t, h, r); got != want || (want == 403 && code != "forbidden") {
			t.Errorf("Host %s: %d %s, want %d", host, got, code, want)
		}
	}
	// Without the restriction any Host is answered.
	r := httptest.NewRequest("GET", "/api/things", nil)
	r.Host = "evil.example"
	if got, _, _ := answer(t, guarded(GuardOptions{}), r); got != 200 {
		t.Errorf("unrestricted: %d", got)
	}
}

func TestCrossSite(t *testing.T) {
	t.Parallel()
	origins := map[string]bool{"http://localhost:5173": true}
	for _, tc := range []struct {
		site, origin, host string
		restrict           bool
		refused            bool
	}{
		{"", "", "127.0.0.1:8080", true, false},                        // curl
		{"same-origin", "", "127.0.0.1:8080", true, false},             // the app itself
		{"none", "", "127.0.0.1:8080", true, false},                    // typed into the address bar
		{"cross-site", "", "127.0.0.1:8080", true, true},               // another site's page
		{"same-site", "", "127.0.0.1:8080", true, true},                // a sibling site is another site
		{"", "null", "127.0.0.1:8080", true, true},                     // a sandboxed page
		{"", "http://127.0.0.1:8080", "127.0.0.1:8080", true, false},   // loopback, the request's port
		{"", "http://localhost:8080", "127.0.0.1:8080", true, false},   // another loopback name, same port
		{"", "http://127.0.0.1:9999", "127.0.0.1:8080", true, true},    // another port
		{"", "https://127.0.0.1:8080", "127.0.0.1:8080", true, true},   // not plain http
		{"", "http://127.0.0.1:8080", "127.0.0.1:8080", false, true},   // no own origin without the restriction
		{"", "http://localhost:5173/", "127.0.0.1:8080", false, false}, // allowed, normalised
		{"", "http://evil.example", "evil.example", false, true},       // Origin equal to Host is not enough
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = tc.host
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := CrossSite(r, origins, tc.restrict) != ""; got != tc.refused {
			t.Errorf("%+v: refused %v", tc, got)
		}
	}
}

func TestWrapRefusesCrossSiteUnlessExempt(t *testing.T) {
	t.Parallel()
	cross := func(path string) *http.Request {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "127.0.0.1:8080"
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		return r
	}
	if got, code, _ := answer(t, guarded(GuardOptions{RestrictHost: true}), cross("/api/things")); got != 403 || code != "forbidden" {
		t.Errorf("cross-site: %d %s", got, code)
	}
	exempt := guarded(GuardOptions{RestrictHost: true, CrossSiteExempt: func(r *http.Request) bool { return r.URL.Path == "/api/things" }})
	if got, _, _ := answer(t, exempt, cross("/api/things")); got != 200 {
		t.Errorf("exempt: %d", got)
	}
	// A host's own shape for the refusal, where it has one.
	own := guarded(GuardOptions{RestrictHost: true, Refuse: func(w http.ResponseWriter, r *http.Request, status int, msg string) bool {
		WriteJSON(w, status, map[string]string{"error": fmt.Sprintf("own_%d", status)})
		return true
	}})
	if got, code, _ := answer(t, own, cross("/api/things")); got != 403 || code != "own_403" {
		t.Errorf("own refusal: %d %s", got, code)
	}
}

func TestWrapAsksTheBodyType(t *testing.T) {
	t.Parallel()
	h := guarded(GuardOptions{})
	send := func(method, path, ct string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		got, code, _ := answer(t, h, r)
		return got, code
	}
	for _, tc := range []struct {
		method, path, ct string
		want             int
	}{
		{"POST", "/api/things", "application/json", 200},
		{"POST", "/api/things", "application/json; charset=utf-8", 200},
		{"POST", "/api/things", "", 415},
		{"POST", "/api/things", "text/plain", 415},
		{"POST", "/api/things", "application/x-www-form-urlencoded", 415},
		{"PUT", "/api/files/a/b.png", "application/octet-stream", 200},
		{"PUT", "/api/files/a/b.png", "application/json", 415},
		{"GET", "/api/things", "", 200}, // a read sends no body
	} {
		if got, code := send(tc.method, tc.path, tc.ct); got != tc.want || (got == 415 && code != "invalid") {
			t.Errorf("%s %s %q: %d %s, want %d", tc.method, tc.path, tc.ct, got, code, tc.want)
		}
	}
	raw := guarded(GuardOptions{RawBody: func(r *http.Request) bool { return r.URL.Path == "/api/things" }})
	if got, _, _ := answer(t, raw, httptest.NewRequest("POST", "/api/things", nil)); got != 200 {
		t.Errorf("a body its handler checks: %d", got)
	}
}

func TestWrapRecoversAndMarks(t *testing.T) {
	t.Parallel()
	got, code, hdr := answer(t, guarded(GuardOptions{}), httptest.NewRequest("GET", "/api/panic", nil))
	if got != 500 || code != "internal" || hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("panic: %d %s %v", got, code, hdr)
	}
}

func TestNotFoundAndMethods(t *testing.T) {
	t.Parallel()
	routes := []Endpoint{
		{"GET", "/api/invites/{id}"}, {"DELETE", "/api/invites/{id}"}, {"POST", "/api/invites/accept"},
		{"GET", "/api/spaces/{space}/files/{path...}"},
	}
	for path, want := range map[string][]string{
		"/api/invites/accept":           {"POST"},
		"/api/invites/x":                {"GET", "DELETE"},
		"/api/invites/":                 nil,
		"/api/spaces/s/files/a/b/c.png": {"GET"},
		"/api/nothing":                  nil,
		"/api/spaces/s/files":           nil,
	} {
		if got := MethodsFor(routes, path); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
	h := NotFound(routes)
	if got, code, hdr := answer(t, h, httptest.NewRequest("PUT", "/api/invites/x", nil)); got != 405 || code != "invalid" || hdr.Get("Allow") != "GET, DELETE" {
		t.Errorf("405: %d %s %q", got, code, hdr.Get("Allow"))
	}
	if got, code, _ := answer(t, h, httptest.NewRequest("GET", "/api/nothing", nil)); got != 404 || code != "not_found" {
		t.Errorf("404: %d %s", got, code)
	}
}

func TestFailAnswersTheEngineErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{space.ErrNotFound, 404, "not_found"},
		{fmt.Errorf("reading: %w", space.ErrNoFolder), 404, "not_found"},
		{space.ErrExists, 409, "exists"},
		{&space.FileTooLargeError{Limit: 1 << 20, Size: 2 << 20, Name: "a.png"}, 413, "file_too_large"},
		{&CodedError{Code: "bad_language", Msg: "No."}, 400, "bad_language"},
		{BadQuery("At most 3 tags."), 400, "invalid"},
		{&space.InvalidError{Msg: "No."}, 400, "invalid"},
		{errors.New("disk on fire"), 500, "internal"},
	} {
		w := httptest.NewRecorder()
		Fail(w, tc.err, quiet)
		var b ErrorBody
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || w.Code != tc.status || b.Error != tc.code {
			t.Errorf("%v: %d %s (%v), want %d %s", tc.err, w.Code, b.Error, err, tc.status, tc.code)
		}
	}
}

func TestErrorMessagesEndInOneStop(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"No such page.": "No such page.", "bad input": "bad input.", "nested..": "nested.", "and so on...": "and so on..."} {
		w := httptest.NewRecorder()
		WriteError(w, 400, "invalid", in)
		var b ErrorBody
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || b.Message != want {
			t.Errorf("%q: %q, want %q", in, b.Message, want)
		}
	}
}
