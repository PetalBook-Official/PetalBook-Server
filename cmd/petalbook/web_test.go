package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
)

// A web app built from another version of Core than the binary is not served,
// and the log says why; one that agrees is served as it is.
func TestAWebAppOfAnotherCoreIsNotServed(t *testing.T) {
	built := fstest.MapFS{"index.html": {Data: []byte("<div id=\"root\">")}}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	if got := checkedWeb(log, built, func() error { return errors.New("built from Core v0.1.0, but this binary from Core v0.2.0") }); got != nil {
		t.Error("a web app of another Core is served")
	}
	if out := buf.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "Core v0.1.0, but this binary from Core v0.2.0") {
		t.Errorf("the log says %q", out)
	}

	buf.Reset()
	if got := checkedWeb(log, built, func() error { return nil }); got == nil {
		t.Error("a web app of the same Core is not served")
	}
	if buf.Len() != 0 {
		t.Errorf("the log says %q", buf.String())
	}

	buf.Reset()
	if got := checkedWeb(log, fstest.MapFS{"placeholder.txt": {}}, func() error { t.Error("verified without a web app"); return nil }); got != nil {
		t.Error("the placeholder is served")
	}
	if !strings.Contains(buf.String(), "no web app built in") {
		t.Errorf("the log says %q", buf.String())
	}
}

// webStatus names each of the three states the web app of a binary can be in,
// in the words "version -v" prints and CI checks the image for.
func TestWebStatus(t *testing.T) {
	built := fstest.MapFS{"index.html": {Data: []byte("<div id=\"root\">")}}
	if got := webStatus(built, func() error { return nil }); got != "built in, stamp ok" {
		t.Errorf("a web app of the same Core: %q", got)
	}
	if got := webStatus(built, func() error { return errors.New("built from Core v0.1.0, but this binary from Core v0.2.0") }); got != "stamp mismatch: built from Core v0.1.0, but this binary from Core v0.2.0" {
		t.Errorf("a web app of another Core: %q", got)
	}
	if got := webStatus(fstest.MapFS{"placeholder.txt": {}}, func() error { t.Error("verified without a web app"); return nil }); got != "not built in" {
		t.Errorf("the placeholder: %q", got)
	}
}

// The page of a link has the headers of a shared page, through everything the server puts before the web app.
func TestThePageOfALinkIsNotKeptAndSendsNoReferrer(t *testing.T) {
	srv := start(t, serveConfig{data: tempDir(t), web: fstest.MapFS{"index.html": {Data: []byte("<div id=\"root\">")}, "icon.svg": {Data: []byte("<svg/>")}}})
	for path, want := range map[string][3]string{
		"/l/01JF6Q2R9T": {"no-store", "no-referrer", "noindex, nofollow, noarchive"},
		"/s/01JF6Q2R9T": {"no-cache", "same-origin", ""},
		"/":             {"no-cache", "same-origin", ""},
		"/icon.svg":     {"no-cache", "same-origin", ""},
	} {
		for _, method := range []string{"GET", "HEAD"} {
			req, _ := http.NewRequest(method, srv.base+path, nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			h := resp.Header
			if got := [3]string{h.Get("Cache-Control"), h.Get("Referrer-Policy"), h.Get("X-Robots-Tag")}; resp.StatusCode != 200 || got != want {
				t.Errorf("%s %s: %d %q, want %q", method, path, resp.StatusCode, got, want)
			}
		}
	}
}
