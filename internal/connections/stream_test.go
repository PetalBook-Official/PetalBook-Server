package connections_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
)

// A host that answers an error and then stops in the middle of its text holds
// the reader no longer than one that does not answer.
func TestAnErrorAnswerThatStallsEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "half")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	start := time.Now()
	_, err := connections.OpenStream(srv.Client(), connections.StreamRequest{Provider: "h", Request: req, N: -1,
		Times: connections.StreamTimes{Headers: 200 * time.Millisecond}})
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

// What the host sends before the part is told, so that a caller can keep the
// file instead of having it sent again for each part.
func TestTheSkippedBytesAreTold(t *testing.T) {
	ignore := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ignore {
			w.Header().Set("Content-Length", "10")
			io.WriteString(w, "0123456789")
			return
		}
		w.Header().Set("Content-Range", "bytes 4-9/10")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "456789")
	}))
	defer srv.Close()
	for _, want := range []int64{4, 0} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		c, err := connections.OpenStream(srv.Client(), connections.StreamRequest{Provider: "h", Request: req, From: 4, N: -1})
		must(t, err)
		b, err := io.ReadAll(c.Body)
		c.Body.Close()
		if err != nil || string(b) != "456789" || c.Skip != want || c.Size != 10 {
			t.Fatalf("%q %v skip %d size %d", b, err, c.Skip, c.Size)
		}
		ignore = false
	}
}
