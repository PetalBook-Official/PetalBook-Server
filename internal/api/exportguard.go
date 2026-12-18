package api

import (
	"errors"
	"net/http"
	"time"
)

// The write deadline and the minimum rate of a download of a file that is ready
// (docs/api.md, "Large exports as jobs"): the same as a streamed export's, so that
// a reader that stalls or crawls does not keep a connection for long.
const (
	exportFileIdle    = 30 * time.Second
	exportFileGrace   = 30 * time.Second
	exportFileMinRate = 64 << 10
)

var errReaderTooSlow = errors.New("export: the reader is too slow")

// guardedResponse renews the write deadline before each write and ends a download
// that is slower than the minimum rate after the grace.
type guardedResponse struct {
	http.ResponseWriter
	rc    *http.ResponseController
	start time.Time
	n     int64
	idle  time.Duration
	grace time.Duration
	min   int64
}

func newGuardedResponse(w http.ResponseWriter) *guardedResponse {
	return &guardedResponse{ResponseWriter: w, rc: http.NewResponseController(w), start: time.Now(), idle: exportFileIdle, grace: exportFileGrace, min: exportFileMinRate}
}

func (g *guardedResponse) Write(p []byte) (int, error) {
	if g.idle > 0 {
		_ = g.rc.SetWriteDeadline(time.Now().Add(g.idle))
	}
	n, err := g.ResponseWriter.Write(p)
	g.n += int64(n)
	if err != nil {
		return n, err
	}
	if el := time.Since(g.start); g.min > 0 && el > g.grace && float64(g.n) < float64(g.min)*el.Seconds() {
		return n, errReaderTooSlow
	}
	return n, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (g *guardedResponse) Unwrap() http.ResponseWriter { return g.ResponseWriter }
