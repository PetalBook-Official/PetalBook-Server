package githubapp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// Blob requests go through a guarded client of their own, unless the Client was
// made with one (tests); the server's takes the place of the default only.
func TestStreamClient(t *testing.T) {
	own, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if hc := own.StreamClient(); hc == own.http || hc.Timeout != 0 || hc.CheckRedirect == nil {
		t.Fatal("the default client is not guarded")
	}
	req, err := own.NewBlobRequest(t.Context(), "tok", 7, "0123456789012345678901234567890123456789")
	if err != nil || req.URL.String() != DefaultAPI+"/repositories/7/git/blobs/0123456789012345678901234567890123456789" {
		t.Fatal(err)
	}
	// An address inside is refused when it is dialled.
	in, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:1/", nil)
	if _, err := own.StreamClient().Do(in); err == nil {
		t.Fatal("a loopback address was connected to")
	}
	shared := &http.Client{}
	own.GuardStreams(shared)
	if own.StreamClient() != shared {
		t.Fatal("the server's client is not used")
	}
	given := &http.Client{}
	test, err := New(Config{HTTP: given})
	if err != nil {
		t.Fatal(err)
	}
	test.GuardStreams(shared)
	if test.StreamClient() != given {
		t.Fatal("a client that was given was replaced")
	}
}

// Behind a proxy files are read through it, as everything else GitHub is asked is.
func TestStreamClientUsesTheProxy(t *testing.T) {
	var asked string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String()
		w.Write([]byte("film"))
	}))
	defer proxy.Close()
	at, _ := url.Parse(proxy.URL)
	c, err := New(Config{API: "http://localhost:1", Proxy: func(*http.Request) (*url.URL, error) { return at, nil }})
	if err != nil {
		t.Fatal(err)
	}
	c.GuardStreams(&http.Client{}) // the server's, which uses no proxy
	req, err := c.NewBlobRequest(t.Context(), "tok", 7, "0123456789012345678901234567890123456789")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.StreamClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "film" || asked != req.URL.String() {
		t.Fatalf("%q through %q", b, asked)
	}
	if c.StreamClient().CheckRedirect == nil || c.StreamClient().Timeout != 0 {
		t.Fatal("the client follows redirects, or limits the whole of a file")
	}
}
