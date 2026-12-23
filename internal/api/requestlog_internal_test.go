package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWhichRequestsGetALine(t *testing.T) {
	t.Parallel()
	const route = "GET /api/spaces/{space}/pages"
	for _, c := range []struct {
		status int
		route  string
		took   time.Duration
		msg    string
		level  slog.Level
	}{
		{200, route, time.Second, "", 0},
		{200, route, slowRequest, "", 0},
		{200, route, slowRequest + 1, "slow request", slog.LevelInfo},
		{200, "GET /api/spaces/{space}/export", time.Hour, "", 0},
		{200, mcpPath, time.Hour, "", 0},
		{500, route, time.Millisecond, "request failed", slog.LevelWarn},
		{503, "", time.Hour, "request failed", slog.LevelWarn},
		{500, "GET /api/drop/events", time.Hour, "request failed", slog.LevelWarn},
		{404, route, time.Millisecond, "request refused", slog.LevelInfo},
		{404, route, time.Hour, "request refused", slog.LevelInfo},
		{404, "", time.Millisecond, "", 0},
		{401, route, time.Millisecond, "", 0},
		{429, route, time.Millisecond, "", 0},
		{401, route, time.Hour, "slow request", slog.LevelInfo},
	} {
		level, msg, ok := requestLine(c.status, c.route, c.took, false)
		if msg != c.msg || level != c.level || ok != (c.msg != "") {
			t.Errorf("%d %q %s: %v %q %v", c.status, c.route, c.took, level, msg, ok)
		}
	}
}

// What a request ran into because its client went away is no failure, but that it was slow is worth a line: people
// give up on what is slow.
func TestARequestTheClientGaveUpIsSlowOrNothing(t *testing.T) {
	t.Parallel()
	const route = "GET /api/spaces/{space}/pages"
	for _, c := range []struct {
		status int
		route  string
		took   time.Duration
		msg    string
	}{
		{500, route, time.Second, ""},
		{404, route, time.Second, ""},
		{500, route, slowRequest + 1, "slow request"},
		{200, route, slowRequest + 1, "slow request"},
		{500, "GET /api/spaces/{space}/export", time.Hour, ""},
	} {
		if _, msg, ok := requestLine(c.status, c.route, c.took, true); msg != c.msg || ok != (c.msg != "") {
			t.Errorf("%d %q %s: %q %v", c.status, c.route, c.took, msg, ok)
		}
	}
}

// A real fault is logged also when its client has left.
func TestAFaultIsLoggedThoughTheClientLeft(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, answer := range map[string]func(*server, http.ResponseWriter, error){
		"api":  func(s *server, w http.ResponseWriter, err error) { s.fail(w, err) },
		"scim": func(s *server, w http.ResponseWriter, err error) { s.scimFail(w, err) },
	} {
		for err, want := range map[error]bool{
			errors.New("no space left on device"):       true,
			fmt.Errorf("reading: %w", context.Canceled): false,
		} {
			var out strings.Builder
			s := &server{log: slog.New(slog.NewTextHandler(&out, nil))}
			answer(s, &statusRecorder{ResponseWriter: httptest.NewRecorder(), ctx: ctx}, err)
			if got := out.Len() > 0; got != want {
				t.Errorf("%s, %v: logged %v, want %v: %s", name, err, got, want, out.String())
			}
		}
	}
}

func TestTheRoutesThatAreSlowByNatureExist(t *testing.T) {
	t.Parallel()
	routes := map[string]bool{mcpPath: true}
	for _, rt := range routeTable {
		key := rt.method + " " + rt.pattern
		routes[key] = true
		if rt.upload && rt.method == "POST" && !slowByNature[key] {
			t.Errorf("%s takes an upload: add it to slowByNature", key)
		}
		if strings.HasSuffix(rt.pattern, "/download") && !slowByNature[key] {
			t.Errorf("%s is a download: add it to slowByNature", key)
		}
	}
	for key := range slowByNature {
		if !routes[key] {
			t.Errorf("%s is no route", key)
		}
	}
}
