package api

import (
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
)

// Every answer of the API carries a number of its own, and a request that failed, was refused or was slow gets
// one line of the log with that number, so what a person quotes can be found. The line says what the client says
// it is and the route's pattern, and nothing of the request itself: no path, query, person, address, title,
// search words, token or User-Agent.

// slowRequest is how long a request takes before it is written down as slow.
const slowRequest = 2 * time.Second

// slowByNature are the routes that take as long as what they carry or wait for: streams, uploads, imports,
// downloads, exports and MCP. A long one is not written down. Every upload route is here (a test says so).
var slowByNature = map[string]bool{
	// Streams.
	"GET /api/drop/events": true,
	// Uploads and imports.
	"POST /api/spaces/{space}/pages/{id}/assets": true,
	"POST /api/spaces/{space}/import":            true,
	"POST /api/drop/files":                       true,
	"POST /api/feedback/uploads":                 true,
	// Downloads and exports.
	"GET /api/spaces/{space}/files/{path...}":          true,
	"GET /api/spaces/{space}/export":                   true,
	"GET /api/drop/{id}/file":                          true,
	"GET /api/exports/{id}/download":                   true,
	"GET /api/admin/exports/{id}/download":             true,
	"GET /api/admin/audit/download":                    true,
	"GET /api/admin/tenants/{tenant}/usage/export":     true,
	"GET /api/admin/reports/{id}/copies/{n}/files/{m}": true,
	"GET /api/admin/feedback/{id}/screenshot":          true,
	mcpPath: true,
}

// numberAlphabet is Crockford's base 32.
const numberAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newRequestNumber is 10 random characters. A number a client sends is never used.
func newRequestNumber() string {
	var b [10]byte
	_, _ = rand.Read(b[:]) // does not fail
	for i, v := range b {
		b[i] = numberAlphabet[v&31]
	}
	return string(b[:])
}

// apiPath says whether a path is the API's, or one of the other protocols served beside it.
func apiPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || p == mcpPath || strings.HasPrefix(p, "/scim/") || strings.HasPrefix(p, "/oauth/")
}

// requestLine is the line a request gets, if it gets one. route is "" for a request that matched none.
func requestLine(status int, route string, took time.Duration) (level slog.Level, msg string, ok bool) {
	switch {
	case status >= 500:
		return slog.LevelWarn, "request failed", true
	case status >= 400 && status != http.StatusUnauthorized && status != http.StatusTooManyRequests && route != "":
		return slog.LevelInfo, "request refused", true
	case took > slowRequest && !slowByNature[route]:
		return slog.LevelInfo, "slow request", true
	}
	return 0, "", false
}

// traced gives a request of the API its number and its client, and returns what to call when it has been
// answered.
func (h *Handler) traced(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, *http.Request, func()) {
	number := newRequestNumber()
	w.Header().Set(localapi.RequestNumberHeader, number)
	client := clientinfo.FromHeader(r.Header)
	r = r.WithContext(auth.WithClientInfo(r.Context(), client))
	sw := &statusRecorder{ResponseWriter: w}
	start := time.Now()
	return sw, r, func() {
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		took := time.Since(start)
		if status < 400 && took <= slowRequest {
			return
		}
		route := h.routeOf(r, status)
		level, msg, ok := requestLine(status, route, took)
		if !ok {
			return
		}
		name := "unknown"
		if client.Known() {
			name = client.Platform + "." + client.OS
		}
		h.s.log.LogAttrs(r.Context(), level, msg, slog.String("number", number), slog.String("client", name),
			slog.String("version", client.Version), slog.String("route", route), slog.Int("status", status),
			slog.Int64("ms", took.Milliseconds()))
	}
}

// routeOf is the pattern a request matched, "" for none. It is never the path: the pattern of a redirect can be
// one, so a redirect names none.
func (h *Handler) routeOf(r *http.Request, status int) string {
	if status >= 300 && status < 400 {
		return ""
	}
	if _, pattern := h.mux.Handler(r); pattern != "/" {
		return pattern
	}
	return ""
}

// statusRecorder notes the status a request was answered with. It can be flushed and unwrapped, as the writer
// underneath.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the writer's own way of sending a file.
func (w *statusRecorder) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return io.Copy(w.ResponseWriter, r)
}

// Flush sends what is buffered.
func (w *statusRecorder) Flush() { _ = w.FlushError() }

// FlushError is Flush for http.ResponseController.
func (w *statusRecorder) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets a handler move the deadlines of its connection.
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }
