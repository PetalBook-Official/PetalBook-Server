package api

import (
	"log/slog"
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
		level, msg, ok := requestLine(c.status, c.route, c.took)
		if msg != c.msg || level != c.level || ok != (c.msg != "") {
			t.Errorf("%d %q %s: %v %q %v", c.status, c.route, c.took, level, msg, ok)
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
