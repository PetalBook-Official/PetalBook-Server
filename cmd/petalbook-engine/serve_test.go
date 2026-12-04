package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"petalbook.app/server/internal/localstate"
	"petalbook.app/server/internal/userstate"
	"petalbook.app/server/internal/webdist"
	"petalbook.app/server/internal/webui"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestVersion(t *testing.T) {
	for _, args := range [][]string{{"version"}, {"--version"}} {
		if out, err := run(t, args...); err != nil || out != "petalbook-engine dev\n" {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
}

func TestServeNeedsASpace(t *testing.T) {
	if _, err := run(t, "serve"); err == nil || !strings.Contains(err.Error(), "--space") {
		t.Fatalf("%v", err)
	}
}

// The engine has no sign-in: it never listens beyond this machine, whatever it
// is told, by flag or by the environment.
func TestServeListensOnLoopbackOnly(t *testing.T) {
	if _, err := run(t, "serve", "--space", filepath.Join(t.TempDir(), "x"), "--listen", "0.0.0.0:0"); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("%v", err)
	}
	t.Setenv("PETALBOOK_LISTEN", "0.0.0.0:0")
	if _, err := run(t, "serve", "--space", filepath.Join(t.TempDir(), "x")); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("PETALBOOK_LISTEN not applied: %v", err)
	}
}

func TestServeChecksItsFlags(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "x")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--allow-origin", "localhost:5173"}, "--allow-origin"},
		{[]string{"--inbox", "../out"}, "--inbox"},
		{[]string{"--draft-idle", "10m", "--draft-max", "1m"}, "--draft-max"},
		{[]string{"--draft-idle", "-1s"}, "--draft-max"},
		// The server's flags that make no sense for a client are not there.
		{[]string{"--data", dir}, "unknown flag"},
		{[]string{"--insecure-no-auth"}, "unknown flag"},
		{[]string{"--mcp=false"}, "unknown flag"},
	} {
		args := append([]string{"serve", "--space", dir, "--listen", "127.0.0.1:0"}, tc.args...)
		if _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v", tc.args, err)
		}
	}
}

func TestServeEndToEndAndGracefulShutdown(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := filepath.Join(t.TempDir(), "notes") // not a repository, does not exist
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, serveConfig{
			space: dir, listen: "127.0.0.1:0", name: "我的笔记", nameSet: true,
			committer: "Test <t@example.com>", commitIdle: time.Hour, commitMax: time.Hour, inbox: "收件箱",
			onReady: func(a net.Addr) { ready <- a },
		})
	}()
	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("engine stopped: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not start")
	}
	base := "http://" + addr.String()
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, raw := get("/api/meta")
	var meta struct {
		Spaces []struct{ ID, Name, Inbox string } `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(raw), &meta); code != 200 || err != nil || len(meta.Spaces) != 1 ||
		meta.Spaces[0].ID != "default" || meta.Spaces[0].Name != "我的笔记" || meta.Spaces[0].Inbox != "收件箱" {
		t.Fatalf("%d %s", code, raw)
	}
	// MCP is not part of the engine: /mcp is the API's, and answers 404.
	if code, raw := get("/mcp"); code != 404 || !strings.Contains(raw, `"not_found"`) {
		t.Fatalf("/mcp: %d %s", code, raw)
	}
	// Any other path is the web app's: its page when it is built in (the
	// release build), else the page that says it is not.
	wantPage, wantCode := "web app", 404
	if webui.Built(webdist.FS()) {
		wantPage, wantCode = "<!doctype html>", 200
	}
	if pageCode, raw := get("/some/page"); pageCode != wantCode || strings.Contains(raw, `"not_found"`) || !strings.Contains(strings.ToLower(raw), wantPage) {
		t.Fatalf("a page of the web app: %d %s", pageCode, raw)
	}
	// The Host check is on: a foreign Host is refused.
	req, _ := http.NewRequest("GET", base+"/api/meta", nil)
	req.Host = "evil.example.com"
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 403 {
		t.Fatalf("foreign host: %v %v", r, err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not stop")
	}
	// The space was closed, which commits what it wrote: its settings file.
	files, err := exec.Command("git", "-C", dir, "ls-files").Output()
	if err != nil || !strings.Contains(string(files), ".petalbook/space.yml") {
		t.Fatalf("%s %v", files, err)
	}
	if _, err := http.Get(base + "/api/meta"); err == nil {
		t.Fatal("still serving")
	}
}

// At SIGTERM the engine stops as the single-user server does: what was saved
// is committed, and a draft that is not yet due is neither written to its
// file nor lost, but kept for the next run.
func TestSigtermCommitsTheSavesAndKeepsThePendingDraft(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir, stateDir := filepath.Join(t.TempDir(), "notes"), t.TempDir()
	// The context the serve command makes (newServe).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, serveConfig{
			space: dir, stateDir: stateDir, listen: "127.0.0.1:0", committer: "Test <t@example.com>",
			commitIdle: time.Hour, commitMax: time.Hour, draftIdle: time.Hour, draftMax: 2 * time.Hour, draftTick: 10 * time.Millisecond,
			onReady: func(a net.Addr) { ready <- a },
		})
	}()
	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("engine stopped: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not start")
	}
	base := "http://" + addr.String() + "/api/spaces/default/pages"
	send := func(method, url, body string, want int) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		json.Unmarshal(raw, &m)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, url, resp.StatusCode, raw)
		}
		return m
	}
	p := send("POST", base, `{"meta":{"title":"Kept"},"body":"created\n"}`, 201)
	id, rev := p["id"].(string), p["rev"].(string)
	saved := send("PUT", base+"/"+id, `{"baseRev":"`+rev+`","meta":{"title":"Kept"},"body":"saved before the signal\n"}`, 200)
	draft := send("PUT", base+"/"+id+"/draft", `{"baseRev":"`+saved["rev"].(string)+`","meta":{"title":"Kept"},"body":"typed, not yet due\n"}`, 200)

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not stop")
	}
	// The save is committed, and the draft is not in the file.
	out, err := exec.Command("git", "-C", dir, "show", "HEAD:Kept.md").Output()
	if err != nil || !strings.Contains(string(out), "saved before the signal") {
		t.Fatalf("the save was not committed: %q %v", out, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "Kept.md")); err != nil || strings.Contains(string(b), "typed") {
		t.Fatalf("the draft was forced into the file: %q %v", b, err)
	}
	// The draft waits in the engine's state, as it was stored.
	st, err := localstate.Open(context.Background(), filepath.Join(stateDir, "local.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d, err := userstate.GetDraft(context.Background(), st.Q(), userstate.LocalSpaceID, id, userstate.LocalUserID)
	if err != nil || d.Body != "typed, not yet due\n" || d.Version != draft["version"] || d.Held {
		t.Fatalf("%+v %v", d, err)
	}
}

// A preference is kept in memory for minutes before it is committed to the
// space's file; at SIGTERM it is committed at once, as the single-user server
// does, and not lost.
func TestSigtermCommitsPendingPreferences(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := filepath.Join(t.TempDir(), "notes")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, serveConfig{
			space: dir, stateDir: t.TempDir(), listen: "127.0.0.1:0", committer: "Test <t@example.com>",
			commitIdle: time.Hour, commitMax: time.Hour, draftIdle: time.Hour, draftMax: 2 * time.Hour, draftTick: 10 * time.Millisecond,
			onReady: func(a net.Addr) { ready <- a },
		})
	}()
	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("engine stopped: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not start")
	}
	req, _ := http.NewRequest("PATCH", "http://"+addr.String()+"/api/prefs", strings.NewReader(`{"set":{"table.cols":["title","status"]}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"personal":true`) {
		t.Fatalf("%d %s", resp.StatusCode, raw)
	}
	// Written, and still only in memory: the quiet time of a batch is minutes.
	if _, err := os.Stat(filepath.Join(dir, ".petalbook", "prefs.yml")); err == nil {
		t.Fatal("the preference was committed before the signal")
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not stop")
	}
	out, err := exec.Command("git", "-C", dir, "show", "HEAD:.petalbook/prefs.yml").Output()
	if err != nil || !strings.Contains(string(out), "table.cols") || !strings.Contains(string(out), "status") {
		t.Fatalf("the preference was not committed: %q %v", out, err)
	}
}

// What the engine leaves out of single-user mode answers 404 (the web never
// asks for it there: it offers no tokens and shows every feature), and the web
// app, when the binary has it, is served at the root with its policy.
func TestServeLeavesOutMCPAndSettingsAndServesTheWebApp(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// Made before the cleanup below is registered, so they are removed after the engine has stopped.
	dir, stateDir := filepath.Join(t.TempDir(), "notes"), t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- runServe(ctx, serveConfig{
			space: dir, stateDir: stateDir, listen: "127.0.0.1:0", committer: "Test <t@example.com>",
			commitIdle: time.Hour, commitMax: time.Hour, draftIdle: time.Hour, draftMax: 2 * time.Hour, draftTick: time.Hour,
			onReady: func(a net.Addr) { ready <- a },
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("engine did not stop")
		}
	})
	var addr net.Addr
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatalf("engine stopped: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("engine did not start")
	}
	get := func(path string) (*http.Response, string) {
		t.Helper()
		resp, err := http.Get("http://" + addr.String() + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	for _, path := range []string{"/mcp", "/api/settings"} {
		if resp, raw := get(path); resp.StatusCode != 404 || !strings.Contains(raw, `"not_found"`) {
			t.Errorf("%s: %d %s", path, resp.StatusCode, raw)
		}
	}
	if !webui.Built(webdist.FS()) {
		t.Log("the web app is not embedded in this build; its root is not checked")
		return
	}
	resp, raw := get("/")
	csp := resp.Header.Get("Content-Security-Policy")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") ||
		!strings.Contains(strings.ToLower(raw), "<!doctype html>") || !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("GET /: %d %q\n%s\n%.200s", resp.StatusCode, resp.Header.Get("Content-Type"), csp, raw)
	}
}
