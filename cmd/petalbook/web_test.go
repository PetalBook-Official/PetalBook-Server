package main

import (
	"bytes"
	"errors"
	"log/slog"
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
