package api

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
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
	"POST /api/shared/{space}/{id}/assets":       true,
	"POST /api/drop/files":                       true,
	"POST /api/feedback/uploads":                 true,
	// Downloads and exports.
	"GET /api/spaces/{space}/files/{path...}":          true,
	"GET /api/shared/{space}/{id}/files/{path...}":     true,
	"GET /api/spaces/{space}/export":                   true,
	"GET /api/drop/{id}/file":                          true,
	"POST /api/app/spaces/{space}/files":               true,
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

// requestLine is the line a request gets, if it gets one. route is "" for a request that matched none; gone is that
// the client went away before the answer.
func requestLine(status int, route string, took time.Duration, gone bool) (level slog.Level, msg string, ok bool) {
	switch {
	case status >= 500 && !gone:
		return slog.LevelWarn, "request failed", true
	case status >= 400 && !gone && status != http.StatusUnauthorized && status != http.StatusTooManyRequests && route != "":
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
	sw := &statusRecorder{ResponseWriter: w, ctx: r.Context()}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &timedBody{r.Body, sw}
	}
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
		level, msg, ok := requestLine(status, route, took, sw.givenUp())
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
	ctx    context.Context // the request's
	// late: a deadline of the server's own ended the reading or the writing.
	late atomic.Bool
}

// givenUp says whether the client went away before the answer: its request was cancelled, and not by a deadline or
// the shutdown of the server (which have causes of their own). net/http cancels a request too when reading or
// writing runs into the connection's deadline.
func (w *statusRecorder) givenUp() bool {
	return context.Cause(w.ctx) == context.Canceled && !w.late.Load()
}

// ofLeaving says whether err is only that the client of the request w answers went away. Any other error is a fault,
// whoever still waits for the answer.
func ofLeaving(w http.ResponseWriter, err error) bool {
	return errors.Is(err, context.Canceled) && clientGone(w)
}

// clientGone is givenUp for the request that w, which may wrap the recorder, answers.
func clientGone(w http.ResponseWriter) bool {
	for {
		switch v := w.(type) {
		case *statusRecorder:
			return v.givenUp()
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return false
		}
	}
}

// noteLate notes an error that is the connection's deadline, and returns it.
func (w *statusRecorder) noteLate(err error) error {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		w.late.Store(true)
	}
	return err
}

// timedBody is a request's body that tells the recorder when its deadline passed.
type timedBody struct {
	io.ReadCloser
	w *statusRecorder
}

func (b *timedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	return n, b.w.noteLate(err)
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
	n, err := w.ResponseWriter.Write(b)
	return n, w.noteLate(err)
}

// ReadFrom keeps the writer's own way of sending a file.
func (w *statusRecorder) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := io.Copy(w.ResponseWriter, r)
	return n, w.noteLate(err)
}

// Flush sends what is buffered.
func (w *statusRecorder) Flush() { _ = w.FlushError() }

// FlushError is Flush for http.ResponseController.
func (w *statusRecorder) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.noteLate(http.NewResponseController(w.ResponseWriter).Flush())
}

// Unwrap lets a handler move the deadlines of its connection.
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }
