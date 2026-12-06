package avatar

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"petalbook.app/server/internal/images"
)

func TestDefaultInitials(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, username, want string }{
		{"Tang Wei", "tw", "TW"},
		{"kazuha", "k", "K"},
		{"  ada   king lovelace ", "x", "AL"},
		{"何小明", "x", "小明"}, // the given name: two characters
		{"张伟", "x", "张伟"},
		{"王", "x", "王"},
		{"欧阳娜娜", "x", "娜娜"},
		{"田中 太郎", "x", "田中太郎"[3*2:]}, // a space-separated Han name is taken whole: last two characters
		{"山田花子", "x", "花子"},
		{"김민수", "x", "민수"},
		{"Élodie", "x", "É"},
		{"", "kazuha", "K"},
		{"🌸", "tang", "T"},
		{"", "", "?"},
	} {
		if got, _ := Default(c.name, c.username, "id"); got != c.want {
			t.Errorf("%q: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDefaultColourIsStableAndInRange(t *testing.T) {
	t.Parallel()
	seen := map[int]bool{}
	for _, id := range []string{"01JD3K8Q7Z", "01JD3K8Q7Y", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"} {
		_, a := Default("Name", "", id)
		_, b := Default("Another name", "", id)
		if a != b || a < 0 || a >= Colours {
			t.Fatalf("%s: %d %d", id, a, b)
		}
		seen[a] = true
	}
	if len(seen) < 6 {
		t.Fatalf("only %d colours in use", len(seen))
	}
}

func TestFilesKeepReadAndRemove(t *testing.T) {
	t.Parallel()
	f := Files{Dir: t.TempDir()}
	if _, _, err := f.Get(Users, "u1"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := f.Put(Users, "u1", images.Image{Data: []byte("one")}); err != nil {
		t.Fatal(err)
	}
	if err := f.Put(Users, "u1", images.Image{Data: []byte("two")}); err != nil {
		t.Fatal(err)
	}
	if b, ext, err := f.Get(Users, "u1"); err != nil || string(b) != "two" || ext != "png" {
		t.Fatalf("%q %s %v", b, ext, err)
	}
	for _, bad := range []string{"", "../x", "a/b", ".", "a.b"} {
		if err := f.Put(Users, bad, images.Image{Data: []byte("x")}); err == nil {
			t.Fatalf("%q was accepted as an id", bad)
		}
	}
	if err := f.Remove(Users, "u1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Get(Users, "u1"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := f.Remove(Users, "u1"); err != nil {
		t.Fatal("removing what is not there:", err)
	}
}

func TestFetcherRefusesPrivateAddresses(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	f := NewFetcher(false)
	if _, err := f.Fetch(context.Background(), srv.URL+"/a.png"); !errors.Is(err, ErrFetch) {
		t.Fatalf("a loopback address: %v", err)
	}
	if _, err := f.Fetch(context.Background(), "http://example.test/a.png"); !errors.Is(err, ErrFetch) {
		t.Fatalf("plain http: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("the server was reached")
	}
}

func TestFetcherOnceBoundedAndNoRedirects(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	big := bytes.Repeat([]byte("x"), MaxBytes+10)
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.Write([]byte("PICTURE")) })
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.Write(big) })
	mux.HandleFunc("/chunked", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		for i := 0; i < 20; i++ {
			w.Write(big[:100_000])
			w.(http.Flusher).Flush()
		}
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusFound) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	f := NewFetcher(true)
	ctx := context.Background()
	if b, err := f.Fetch(ctx, srv.URL+"/ok"); err != nil || string(b) != "PICTURE" || hits.Load() != 1 {
		t.Fatalf("%q %v %d", b, err, hits.Load())
	}
	var tl images.ErrTooLarge
	for _, p := range []string{"/big", "/chunked"} {
		if _, err := f.Fetch(ctx, srv.URL+p); !errors.As(err, &tl) || tl.Limit != MaxBytes {
			t.Fatalf("%s: %v", p, err)
		}
	}
	before := hits.Load()
	if _, err := f.Fetch(ctx, srv.URL+"/redirect"); !errors.Is(err, ErrFetch) || hits.Load() != before {
		t.Fatalf("a redirect was followed: %v", err)
	}
}

func TestGitHubURL(t *testing.T) {
	t.Parallel()
	f := NewFetcher(false)
	if u, err := f.GitHubURL("12345", true); err != nil || u != "https://avatars.githubusercontent.com/u/12345?s=256" {
		t.Fatal(u, err)
	}
	for _, c := range []struct {
		id     string
		public bool
	}{{"12345", false}, {"", true}, {"12/../x", true}, {"1e5", true}} {
		if _, err := f.GitHubURL(c.id, c.public); !errors.Is(err, ErrNoSource) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}
