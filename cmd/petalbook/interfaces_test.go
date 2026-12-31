package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The interface updates of the apps, through the whole server: offered at the
// first answer, to anybody, without a cookie; and said not to be there by a
// server that has none.
func TestInterfaceUpdatesAreServed(t *testing.T) {
	ask := func(r *running, path string) (*http.Response, string) {
		t.Helper()
		res, err := http.Get(r.base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.Header.Get("Set-Cookie") != "" {
			t.Errorf("%s sets a cookie", path)
		}
		return res, string(b)
	}

	dir := tempDir(t)
	public, private, err := ed25519.GenerateKey(nil) // for this test only
	if err != nil {
		t.Fatal(err)
	}
	archive, name := "an archive", "/app/ui/ios/20261201.080000.zip"
	body := fmt.Sprintf(`{"platform":"ios","serial":1,"interfaces":[{"version":"20261201.080000","app":{"from":"1.0"},"url":"%s","size":%d,"sha256":"%x"}]}`,
		name, len(archive), sha256.Sum256([]byte(archive)))
	list := base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(body))) + "\n" + body
	if err := os.Mkdir(filepath.Join(dir, "ios"), 0o755); err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{"ios.list": list, "ios/20261201.080000.zip": archive} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := start(t, serveConfig{data: tempDir(t), interfaceDir: dir, interfaceKey: fmt.Sprintf("%x", public)})
	if res, got := ask(r, "/app/ui/ios.list"); res.StatusCode != 200 || got != list {
		t.Errorf("the list: %d %q", res.StatusCode, got)
	}
	if res, got := ask(r, name); res.StatusCode != 200 || got != archive || res.Header.Get("Content-Type") != "application/zip" {
		t.Errorf("the archive: %d %q", res.StatusCode, got)
	}
	if !strings.Contains(r.log.String(), "interface updates are offered") {
		t.Errorf("the log: %s", r.log)
	}

	for mode, c := range map[string]serveConfig{"accounts": {data: tempDir(t)}, "single-user": {space: tempDir(t)}} {
		r := start(t, c)
		if res, got := ask(r, "/app/ui/ios.list"); res.StatusCode != 404 || !strings.Contains(got, "This server offers no interface updates.") {
			t.Errorf("%s, without updates: %d %q", mode, res.StatusCode, got)
		}
	}
}
