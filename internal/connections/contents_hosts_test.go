package connections_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/connections/conntest"
	"petalbook.app/server/internal/forge"
	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/githubapp/githubapptest"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

type logSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *logSink) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

const commit = "0123456789abcdef0123456789abcdef01234567"

const filePath = "page one/pictures/a b#%?.bin"

type fileHost struct {
	name    string
	reader  connections.ContentReader
	remote  *store.Remote
	files   *conntest.Files
	url     string
	now     func() time.Time
	logs    *logSink
	secrets func() []string
	data    []byte
	id      string
}

func (h *fileHost) ref() connections.FileRef {
	return connections.FileRef{BlobID: h.id, Path: filePath, Commit: commit,
		Times: connections.StreamTimes{Headers: 2 * time.Second, Idle: 2 * time.Second}}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func space(t *testing.T, st *store.Store, r store.Remote, now time.Time) *store.Remote {
	t.Helper()
	must(t, store.InsertUser(ctx, st.Q(), store.User{ID: "U1", Username: "tang", Name: "tang", Role: "member", Created: now}))
	must(t, store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, now))
	must(t, store.AddMember(ctx, st.Q(), "S1", "U1", "owner", now))
	r.SpaceID, r.Branch, r.CredType, r.State, r.Updated = "S1", "main", "connection", "ok", now
	return &r
}

func forgeHost(t *testing.T, st *store.Store, kind string) *fileHost {
	t.Helper()
	clk := forgetest.NewClock()
	var f *forgetest.Fake
	if kind == "gitlab" {
		f = forgetest.NewGitLab(t, clk)
	} else {
		f = forgetest.NewGitea(t, clk)
	}
	logs := &logSink{}
	reg := connections.NewRegistry(connections.NewGit())
	mgr, err := forge.NewManager(ctx, forge.Options{Store: st, Secrets: secret.NewBoxWithKey([32]byte{7}), Registry: reg,
		PublicURL: "https://notes.example.com", Now: clk.Now, Unsafe: true,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	must(t, err)
	body, _ := json.Marshal(map[string]any{"id": "h", "type": kind, "host": f.HostURL(), "name": "Host", "clientId": f.ClientID, "clientSecret": f.ClientSecret})
	p, _, err := mgr.CreateProvider(ctx, "", body)
	must(t, err)
	f.AddUser("tang")
	repo := f.AddRepo("tang", "notes-assets", true)
	rem := space(t, st, store.Remote{Role: store.RoleAssets, Provider: "h", Via: "user", CredUserID: "U1", RepoID: repo.ID,
		URL: p.RepoURL("tang", "notes-assets")}, clk.Now())
	start, err := p.StartConnect(ctx, "U1", connections.StartRequest{Return: "/"})
	must(t, err)
	u, _ := url.Parse(f.Authorize(start.URL, "tang"))
	p.CompleteConnect(ctx, start.Binding, "U1", u.Query())
	return &fileHost{name: kind, reader: p.(connections.ContentReader), remote: rem, files: f.Files, url: f.URL, now: clk.Now, logs: logs,
		secrets: f.AllTokens}
}

func githubHost(t *testing.T, st *store.Store, via string) *fileHost {
	t.Helper()
	clk := githubapptest.NewClock()
	f := githubapptest.New(t, clk)
	c, err := githubapp.New(githubapp.Config{API: f.URL, Web: f.URL, Now: clk.Now})
	must(t, err)
	logs := &logSink{}
	reg := connections.NewRegistry()
	reg.SetRequire(func() string { return "any" })
	box := secret.NewBoxWithKey([32]byte{1})
	tok := connections.NewTokens(connections.TokenOptions{Store: st, Secrets: box, Registry: reg, Now: clk.Now})
	svc, err := github.New(github.Options{Store: st, Secrets: box, Client: c, PublicURL: "https://notes.example.com", Now: clk.Now, Tokens: tok,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), SettingsTTL: time.Nanosecond})
	must(t, err)
	reg.Add(svc)
	id := f.ClientID
	_, err = svc.Save(ctx, github.SaveRequest{AppID: "424242", PrivateKey: f.KeyPEM(), ClientID: &id, ClientSecret: f.ClientSecret, WebhookSecret: f.WebhookSecret})
	must(t, err)
	f.AddUser("tang")
	repo := f.AddRepo("tang", "notes-assets", true)
	install := f.Install("tang", "all")
	rem := space(t, st, store.Remote{Role: store.RoleAssets, Provider: "github", Via: via, CredUserID: "U1", RepoID: repo.ID,
		InstallationID: install, URL: f.URL + "/tang/notes-assets.git"}, clk.Now())
	authURL, binding, err := svc.StartAuthorization(ctx, "U1", "/")
	must(t, err)
	u, _ := url.Parse(f.Authorize(authURL, "tang"))
	svc.CompleteAuthorization(ctx, binding, "U1", u.Query())
	if via == "app" {
		must(t, store.ClaimGitHubInstallation(ctx, st.Q(), store.GitHubInstallation{Provider: "github", ID: install, Account: "tang", AccountType: "User",
			OwnerUser: "U1", ClaimedBy: "U1", Created: clk.Now(), Updated: clk.Now()}))
	}
	return &fileHost{name: "github-" + via, reader: svc, remote: rem, files: f.Files, url: f.URL, now: clk.Now, logs: logs, secrets: f.AllTokens}
}

var hosts = []struct {
	name string
	make func(*testing.T, *store.Store) *fileHost
}{
	{"github-app", func(t *testing.T, st *store.Store) *fileHost { return githubHost(t, st, "app") }},
	{"github-user", func(t *testing.T, st *store.Store) *fileHost { return githubHost(t, st, "user") }},
	{"gitlab", func(t *testing.T, st *store.Store) *fileHost { return forgeHost(t, st, "gitlab") }},
	{"gitea", func(t *testing.T, st *store.Store) *fileHost { return forgeHost(t, st, "gitea") }},
}

func eachHost(t *testing.T, fn func(t *testing.T, h *fileHost)) {
	for _, x := range hosts {
		t.Run(x.name, func(t *testing.T) {
			h := x.make(t, storetest.Open(t, "sqlite"))
			h.data = make([]byte, 100_000)
			for i := range h.data {
				h.data[i] = byte(i * 7 / 3)
			}
			h.id = h.files.Put(commit, filePath, h.data)
			fn(t, h)
		})
	}
}

func (h *fileHost) read(t *testing.T, c context.Context, ref connections.FileRef, from, n int64) ([]byte, *connections.Contents, error) {
	t.Helper()
	got, err := h.reader.OpenContents(c, h.remote, ref, from, n)
	if err != nil {
		return nil, nil, err
	}
	defer got.Body.Close()
	b, err := io.ReadAll(got.Body)
	return b, got, err
}

// fails checks the code of an error and that nothing of the host is in it, nor
// in the log.
func (h *fileHost) fails(t *testing.T, err error, code string) *connections.Error {
	t.Helper()
	var e *connections.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("error %v, want code %s", err, code)
	}
	u, _ := url.Parse(h.url)
	text := err.Error()
	if e.Err != nil {
		text += " / " + e.Err.Error()
	}
	never := []string{"fake host"}
	for _, tok := range h.secrets() {
		if len(tok) > 6 {
			never = append(never, tok)
		}
	}
	for _, s := range never {
		if strings.Contains(text, s) || strings.Contains(h.logs.String(), s) {
			t.Fatalf("%q is in the error or the log: %s", s, text)
		}
	}
	for _, s := range []string{u.Host, "127.0.0.1", "http://", "elsewhere"} {
		if strings.Contains(text, s) {
			t.Fatalf("%q is in the error: %s", s, text)
		}
	}
	return e
}

func (h *fileHost) last() conntest.FileRequest {
	r := h.files.Requests()
	return r[len(r)-1]
}

func TestContentsOfAFileFromAHost(t *testing.T) {
	ranges := []struct {
		name    string
		from, n int64
		header  string
	}{
		{"whole", 0, -1, ""},
		{"from the middle", 60_000, -1, "bytes=60000-"},
		{"a part", 1000, 500, "bytes=1000-1499"},
		{"a part from the start", 0, 10, "bytes=0-9"},
		{"past the end", 99_990, 500, "bytes=99990-100489"},
	}
	eachHost(t, func(t *testing.T, h *fileHost) {
		for _, ignored := range []bool{false, true} {
			h.files.Fail(conntest.FileFaults{IgnoreRange: ignored})
			for _, r := range ranges {
				got, c, err := h.read(t, ctx, h.ref(), r.from, r.n)
				if err != nil {
					t.Fatalf("%s (ignored %v): %v", r.name, ignored, err)
				}
				end := int64(len(h.data))
				if r.n >= 0 && r.from+r.n < end {
					end = r.from + r.n
				}
				if !bytes.Equal(got, h.data[r.from:end]) || c.Size != int64(len(h.data)) {
					t.Fatalf("%s (ignored %v): %d bytes, size %d", r.name, ignored, len(got), c.Size)
				}
				req := h.last()
				if req.Header.Get("Range") != r.header || req.Header.Get("Accept-Encoding") != "identity" {
					t.Fatalf("%s: asked %q %q", r.name, req.Header.Get("Range"), req.Header.Get("Accept-Encoding"))
				}
				if c.Rate.Remaining != 4999 || c.Rate.Limit != 5000 || c.Rate.Reset.Unix() != 1900000000 {
					t.Fatalf("rate %+v", c.Rate)
				}
			}
		}
		h.files.Fail(conntest.FileFaults{})
		size, _, err := h.reader.ContentSize(ctx, h.remote, h.ref())
		if err != nil || size != int64(len(h.data)) {
			t.Fatalf("size %d %v", size, err)
		}
		for _, bad := range [][2]int64{{-1, -1}, {0, 0}} {
			_, _, err := h.read(t, ctx, h.ref(), bad[0], bad[1])
			h.fails(t, err, connections.CodeInvalid)
		}
		empty := h.files.Put(commit, "empty", nil)
		ref := h.ref()
		ref.BlobID, ref.Path = empty, "empty"
		if got, c, err := h.read(t, ctx, ref, 0, -1); err != nil || len(got) != 0 || c.Size != 0 {
			t.Fatalf("empty: %v", err)
		}
		if size, _, err := h.reader.ContentSize(ctx, h.remote, ref); err != nil || size != 0 {
			t.Fatalf("empty size: %d %v", size, err)
		}
	})
}

func TestContentsFailures(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed, with authorization %q", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	table := []struct {
		name   string
		faults conntest.FileFaults
		from   int64
		code   string
	}{
		{"416", conntest.FileFaults{Unsatisfied: true}, 10, connections.CodeRangeNotSatisfiable},
		{"200 for a part past the end", conntest.FileFaults{IgnoreRange: true}, 200_000, connections.CodeRangeNotSatisfiable},
		{"gzip", conntest.FileFaults{Gzip: true}, 0, connections.CodeUnavailable},
		{"redirect", conntest.FileFaults{Redirect: other.URL + "/elsewhere"}, 0, connections.CodeUnavailable},
		{"not found", conntest.FileFaults{Status: 404, Body: `{"message":"fake host"}`}, 0, connections.CodeNotFound},
		{"refused", conntest.FileFaults{Status: 403, Body: `{"message":"fake host"}`}, 0, connections.CodeRefused},
		{"too large", conntest.FileFaults{Status: 403, Body: `{"message":"This API returns blobs up to 100 MB","errors":[{"code":"too_large"}]}`}, 0, connections.CodeTooLarge},
		{"payload too large", conntest.FileFaults{Status: 413}, 0, connections.CodeTooLarge},
		{"down", conntest.FileFaults{Status: 502, Body: "fake host"}, 0, connections.CodeUnavailable},
		{"401 twice", conntest.FileFaults{Unauthorized: 2}, 0, connections.CodeRefused},
	}
	eachHost(t, func(t *testing.T, h *fileHost) {
		for _, x := range table {
			before := len(h.files.Requests())
			h.files.Fail(x.faults)
			_, _, err := h.read(t, ctx, h.ref(), x.from, -1)
			t.Log(x.name)
			h.fails(t, err, x.code)
			if x.name == "401 twice" && len(h.files.Requests())-before != 2 {
				t.Fatalf("%d requests for two refusals", len(h.files.Requests())-before)
			}
		}
	})
}

func TestContentsRenewTheTokenOnce(t *testing.T) {
	eachHost(t, func(t *testing.T, h *fileHost) {
		h.files.Fail(conntest.FileFaults{Unauthorized: 1})
		got, _, err := h.read(t, ctx, h.ref(), 0, -1)
		if err != nil || !bytes.Equal(got, h.data) {
			t.Fatal(err)
		}
		r := h.files.Requests()
		if len(r) != 2 || r[0].Header.Get("Authorization") == r[1].Header.Get("Authorization") {
			t.Fatalf("%d requests; the token was not renewed", len(r))
		}
	})
}

func TestContentsRateLimited(t *testing.T) {
	eachHost(t, func(t *testing.T, h *fileHost) {
		reset := strconv.FormatInt(h.now().Add(10*time.Minute).Unix(), 10)
		prefix := "X-RateLimit-"
		if h.name == "gitlab" {
			prefix = "RateLimit-"
		}
		table := []struct {
			name   string
			status int
			header map[string]string
			wait   time.Duration
		}{
			{"retry-after", 429, map[string]string{"Retry-After": "90"}, 90 * time.Second},
			{"403 with retry-after", 403, map[string]string{"Retry-After": "7"}, 7 * time.Second},
			{"reset", 429, map[string]string{prefix + "Reset": reset}, 10 * time.Minute},
			{"403 nothing left", 403, map[string]string{prefix + "Remaining": "0", prefix + "Reset": reset}, 10 * time.Minute},
			{"neither", 429, nil, time.Minute},
		}
		for _, x := range table {
			h.files.Fail(conntest.FileFaults{Status: x.status, Header: x.header, Body: `{"message":"fake host"}`})
			_, _, err := h.read(t, ctx, h.ref(), 0, -1)
			if e := h.fails(t, err, connections.CodeRateLimited); e.RetryAfter != x.wait || e.Status != 429 {
				t.Fatalf("%s: wait %v, want %v", x.name, e.RetryAfter, x.wait)
			}
		}
	})
}

func TestContentsCutIdleAndEnded(t *testing.T) {
	eachHost(t, func(t *testing.T, h *fileHost) {
		gone := func(what string) {
			t.Helper()
			select {
			case <-h.files.Gone():
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: the connection to the host stayed open", what)
			}
		}
		for _, ignored := range []bool{false, true} {
			h.files.Fail(conntest.FileFaults{IgnoreRange: ignored, Cut: true, CutAfter: 2000})
			for _, from := range []int64{0, 1000, 50_000} {
				got, _, err := h.read(t, ctx, h.ref(), from, -1)
				h.fails(t, err, connections.CodeUnavailable)
				if len(got) > 2000 {
					t.Fatalf("cut: %d bytes", len(got))
				}
			}
		}

		h.files.Fail(conntest.FileFaults{Stall: true, NoHeaders: true})
		ref := h.ref()
		ref.Times.Headers = 100 * time.Millisecond
		_, _, err := h.read(t, ctx, ref, 0, -1)
		h.fails(t, err, connections.CodeUnavailable)
		gone("no headers")

		h.files.Fail(conntest.FileFaults{Stall: true, StallAfter: 100})
		ref = h.ref()
		ref.Times.Idle = 100 * time.Millisecond
		got, _, err := h.read(t, ctx, ref, 0, -1)
		h.fails(t, err, connections.CodeUnavailable)
		if len(got) != 100 {
			t.Fatalf("idle: %d bytes", len(got))
		}
		gone("idle")

		c, cancel := context.WithCancel(ctx)
		defer cancel()
		open, err := h.reader.OpenContents(c, h.remote, h.ref(), 0, -1)
		must(t, err)
		defer open.Body.Close()
		if _, err := io.ReadFull(open.Body, make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
		var done atomic.Bool
		time.AfterFunc(10*time.Millisecond, func() { done.Store(true); cancel() })
		_, err = io.ReadAll(open.Body)
		if !done.Load() || !errors.Is(err, context.Canceled) {
			t.Fatalf("ended: %v", err)
		}
		gone("context ended")

		c2, cancel2 := context.WithCancel(ctx)
		open, err = h.reader.OpenContents(c2, h.remote, h.ref(), 0, -1)
		must(t, err)
		open.Body.Close()
		cancel2()
		gone("closed")
	})
}

func TestContentsTagAndAccess(t *testing.T) {
	eachHost(t, func(t *testing.T, h *fileHost) {
		if h.name == "gitea" {
			h.files.Fail(conntest.FileFaults{ETag: strings.Repeat("a", 40)})
			_, _, err := h.read(t, ctx, h.ref(), 0, -1)
			h.fails(t, err, connections.CodeUnavailable)
			if !errors.Is(err, connections.ErrContentMismatch) {
				t.Fatalf("%v", err)
			}
			h.files.Fail(conntest.FileFaults{ETag: "not-an-id"})
			if _, _, err := h.read(t, ctx, h.ref(), 0, -1); err != nil {
				t.Fatal(err)
			}
		}
		h.files.Fail(conntest.FileFaults{})
		before := len(h.files.Requests())
		other := *h.remote
		other.Provider = "elsewhere"
		_, err := h.reader.OpenContents(ctx, &other, h.ref(), 0, -1)
		h.fails(t, err, connections.CodeRefused)
		bad := h.ref()
		bad.BlobID = "../../user"
		_, err = h.reader.OpenContents(ctx, h.remote, bad, 0, -1)
		h.fails(t, err, connections.CodeInvalid)
		other = *h.remote
		other.CredUserID = "nobody"
		if h.name != "github-app" {
			_, err = h.reader.OpenContents(ctx, &other, h.ref(), 0, -1)
			h.fails(t, err, connections.CodeRefused)
		}
		if n := len(h.files.Requests()); n != before {
			t.Fatalf("the host was asked %d times", n-before)
		}
	})
}
