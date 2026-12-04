package localapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A handler that takes long by its nature (an upload, an import) asks for
// more time through the writer it is given. That writer is this wrapper, so
// the request has to reach the connection underneath.
func TestStatusWriterLetsAHandlerMoveItsDeadlines(t *testing.T) {
	var readErr, writeErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &StatusWriter{ResponseWriter: w}
		rc := http.NewResponseController(sw)
		readErr = rc.SetReadDeadline(time.Now().Add(time.Minute))
		writeErr = rc.SetWriteDeadline(time.Now().Add(time.Minute))
		sw.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if readErr != nil || writeErr != nil {
		t.Fatalf("the deadlines could not be moved through the wrapper: read %v, write %v", readErr, writeErr)
	}
}
