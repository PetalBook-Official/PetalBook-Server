package appui

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

const (
	v1 = "20261201.080000"
	v2 = "20261202.090000"
)

// world is a folder of updates, the keys that sign them (made here, for the
// test only) and a server that offers them.
type world struct {
	t              *testing.T
	dir            string
	first, reserve ed25519.PrivateKey
	st             *store.Store
	log            *bytes.Buffer
	o              *Offers
}

func public(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

func newWorld(t *testing.T, st *store.Store) *world {
	t.Helper()
	key := func() ed25519.PrivateKey {
		_, k, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	w := &world{t: t, dir: t.TempDir(), first: key(), reserve: key(), st: st}
	w.restart()
	return w
}

func sqlite(t *testing.T) *world { return newWorld(t, storetest.Open(t, "sqlite")) }

// restart is a server started anew on the same database and folder.
func (w *world) restart() {
	w.log = &bytes.Buffer{}
	w.o = New(Options{Dir: w.dir, Keys: Keys{public(w.first), public(w.reserve)}, Store: w.st,
		ClientAddr: func(r *http.Request) string { return r.RemoteAddr }, Log: slog.New(slog.NewTextHandler(w.log, nil))})
	w.check()
}

func (w *world) check() { w.o.Check(context.Background()) }

// write replaces a file in one step, as a careful operator does.
func (w *world) write(name string, data []byte) {
	w.t.Helper()
	file := filepath.Join(w.dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(file+".new", data, 0o644); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Rename(file+".new", file); err != nil {
		w.t.Fatal(err)
	}
}

func content(version string) []byte { return bytes.Repeat([]byte("archive "+version+"\n"), 100) }

// entry is an interface of a list, with its archive described as content makes it.
func entry(version string, app map[string]any) map[string]any {
	sum := sha256.Sum256(content(version))
	return map[string]any{"version": version, "app": app, "url": "/app/ui/ios/" + version + ".zip", "size": len(content(version)), "sha256": hex.EncodeToString(sum[:])}
}

func signed(key ed25519.PrivateKey, body []byte) []byte {
	return append([]byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, body))+"\n"), body...)
}

func listOf(serial int, entries ...map[string]any) map[string]any {
	if entries == nil {
		entries = []map[string]any{}
	}
	return map[string]any{"platform": "ios", "serial": serial, "interfaces": entries}
}

// list signs a list, puts it in place and returns the file.
func (w *world) list(key ed25519.PrivateKey, l any) []byte {
	w.t.Helper()
	body, err := json.Marshal(l)
	if err != nil {
		w.t.Fatal(err)
	}
	file := signed(key, body)
	w.write("ios.list", file)
	return file
}

func (w *world) get(path string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/", nil)
	r.URL.Path = path
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	w.o.ServeHTTP(rec, r)
	return rec
}

// offers fails unless the list the apps get is want; nil: none.
func (w *world) offers(want []byte) {
	w.t.Helper()
	rec := w.get("/app/ui/ios.list")
	if want == nil {
		if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"not_found"`) || !strings.Contains(rec.Body.String(), "offers no interface updates") {
			w.t.Fatalf("a list is offered, or the answer does not say that there is none: %d %s", rec.Code, rec.Body)
		}
		return
	}
	if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), want) {
		w.t.Fatalf("not the list as it was signed: %d %s\n%s", rec.Code, rec.Body, w.log)
	}
}

func open(from string) map[string]any { return map[string]any{"from": from} }

func TestAnOfferedInterface(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	w.write("ios/"+v1+".zip", content(v1))
	w.write("ios/"+v2+".zip", content(v2))
	w.write("ios/20261203.100000.zip", []byte("packed, not in the list"))
	w.write("notes.txt", []byte("not public"))
	file := w.list(w.first, listOf(3, entry(v2, open("1.3")), entry(v1, map[string]any{"from": "1.2", "before": "1.3"})))
	w.check()
	w.offers(file)

	rec := w.get("/app/ui/ios.list")
	h := rec.Header()
	if h.Get("Cache-Control") != "public, max-age=60, no-transform" || h.Get("ETag") == "" || h.Get("Content-Type") != "application/octet-stream" ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Set-Cookie") != "" {
		t.Errorf("the list's headers: %v", h)
	}
	if rec := w.get("/app/ui/ios.list", "If-None-Match", h.Get("ETag")); rec.Code != 304 {
		t.Errorf("the list again: %d, want 304", rec.Code)
	}
	// Every line of app versions gets its archive.
	for _, v := range []string{v1, v2} {
		path := "/app/ui/ios/" + v + ".zip"
		rec := w.get(path)
		h := rec.Header()
		if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), content(v)) || h.Get("Content-Type") != "application/zip" ||
			h.Get("Cache-Control") != "public, max-age=31536000, immutable, no-transform" || h.Get("Content-Length") != fmt.Sprint(len(content(v))) {
			t.Errorf("%s: %d %v", path, rec.Code, h)
		}
		part := w.get(path, "Range", "bytes=10-19", "If-Range", h.Get("ETag"))
		if part.Code != 206 || part.Body.String() != string(content(v)[10:20]) {
			t.Errorf("a part of %s: %d %q", path, part.Code, part.Body)
		}
		if rec := w.get(path, "Range", "bytes=999999-"); rec.Code != 416 {
			t.Errorf("a part past the end: %d", rec.Code)
		}
	}
	// What the list does not name is not there, whatever lies in the folder.
	for _, path := range []string{"/app/ui", "/app/ui/", "/app/ui/ios", "/app/ui/ios/", "/app/ui/ios/20261203.100000.zip", "/app/ui/notes.txt", "/app/ui/../notes.txt",
		"/app/ui/ios/../notes.txt", "/app/ui/ios/../ios/" + v1 + ".zip", "/app/ui/android/" + v1 + ".zip", "/app/ui/android.list", "/app/ui/web.list", "/app/ui/.list", "/app/ui/ios/" + v1 + ".zip/"} {
		if rec := w.get(path); rec.Code != 404 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"not_found"`) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	post := httptest.NewRecorder()
	w.o.ServeHTTP(post, httptest.NewRequest("POST", "/app/ui/ios.list", nil))
	if post.Code != 405 {
		t.Errorf("POST: %d", post.Code)
	}
}

func TestAServerWithoutUpdatesSaysSo(t *testing.T) {
	t.Parallel()
	o := New(Options{})
	o.Check(context.Background())
	rec := httptest.NewRecorder()
	o.ServeHTTP(rec, httptest.NewRequest("GET", "/app/ui/ios.list", nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "This server offers no interface updates.") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	w := sqlite(t) // a folder without a list
	w.offers(nil)
	if !strings.Contains(w.log.String(), "platform=ios") || strings.Contains(w.log.String(), "level=ERROR") {
		t.Errorf("the log: %s", w.log)
	}
}

// Every list that is wrong is refused, with one good offer beside the wrong one.
func TestAWrongListIsNotOffered(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	w.write("ios/"+v1+".zip", content(v1))
	w.write("ios/"+v2+".zip", content(v2))
	good := func() map[string]any { return listOf(5, entry(v1, open("1.0"))) }
	with := func(key string, value any) map[string]any {
		e := entry(v2, open("1.1"))
		if value == nil {
			delete(e, key)
		} else {
			e[key] = value
		}
		return listOf(5, entry(v1, open("1.0")), e)
	}
	change := func(key string, value any) map[string]any {
		l := maps.Clone(good())
		if value == nil {
			delete(l, key)
		} else {
			l[key] = value
		}
		return l
	}
	body, _ := json.Marshal(good())
	file := signed(w.first, body)
	stranger := ed25519.NewKeyFromSeed(make([]byte, 32))
	sign := func(l any) []byte {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		return signed(w.first, b)
	}
	flipped := bytes.Clone(file)
	flipped[len(flipped)-3] ^= 1
	_, unsigned, _ := bytes.Cut(file, []byte("\n"))
	crlf := bytes.Replace(file, []byte("\n"), []byte("\r\n"), 1)

	for name, data := range map[string][]byte{
		"empty":                   {},
		"cut in the signature":    file[:50],
		"cut after the signature": file[:88],
		"cut in the list":         file[:len(file)-10],
		"one byte changed":        flipped,
		"one byte more":           append(bytes.Clone(file), '\n'),
		"no signature":            unsigned,
		"another line end":        crlf,
		"another key":             signed(stranger, body),
		"too large":               signed(w.first, append(bytes.Clone(body), bytes.Repeat([]byte(" "), maxList)...)),
		"no JSON":                 signed(w.first, []byte("hello")),
		"another platform":        sign(change("platform", "android")),
		"no serial":               sign(change("serial", nil)),
		"serial 0":                sign(change("serial", 0)),
		"no interfaces":           sign(change("interfaces", nil)),
		"no version":              sign(with("version", nil)),
		"a version that is none":  sign(with("version", "../"+v2)),
		"no app":                  sign(with("app", nil)),
		"for no app version":      sign(with("app", map[string]any{"from": "1.3", "before": "1.3.0"})),
		"an empty before":         sign(with("app", map[string]any{"from": "1.3", "before": ""})),
		"engine below 0":          sign(with("engine", -1)),
		"another address":         sign(with("url", "https://example.com/app/ui/ios/"+v2+".zip")),
		"another archive":         sign(with("url", "/app/ui/ios/"+v1+".zip")),
		"size 0":                  sign(with("size", 0)),
		"another size":            sign(with("size", len(content(v2))-1)),
		"too large an archive":    sign(with("size", maxArchive+1)),
		"another hash":            sign(with("sha256", strings.Repeat("0", 64))),
		"a hash in capitals":      sign(with("sha256", strings.ToUpper(entry(v2, nil)["sha256"].(string)))),
		"an archive missing":      sign(listOf(5, entry(v1, open("1")), entry("20261205.000000", open("2")))),
	} {
		// Nothing seen yet: each is refused for its own fault, not for the serial of another.
		if err := w.o.remember(t.Context(), "ios", mark{}); err != nil {
			t.Fatal(err)
		}
		w.write("ios.list", data)
		w.check()
		if rec := w.get("/app/ui/ios.list"); rec.Code != 404 {
			t.Errorf("%s: %d", name, rec.Code)
		}
		if rec := w.get("/app/ui/ios/" + v1 + ".zip"); rec.Code != 404 {
			t.Errorf("%s: its archive is served: %d", name, rec.Code)
		}
		if !strings.Contains(w.log.String(), "level=ERROR") {
			t.Errorf("%s: the log says nothing: %s", name, w.log)
		}
		w.log.Reset()
		w.o.said = map[string]string{}
	}
	if err := w.o.remember(t.Context(), "ios", mark{}); err != nil {
		t.Fatal(err)
	}
	w.write("ios.list", file)
	w.check()
	w.offers(file)
}

func TestAnOlderListIsNeverOffered(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.write("ios/"+v1+".zip", content(v1))
		w.write("ios/"+v2+".zip", content(v2))
		old := w.list(w.first, listOf(4, entry(v1, open("1"))))
		w.check()
		w.offers(old)
		now := w.list(w.first, listOf(5, entry(v2, open("1"))))
		w.check()
		w.offers(now)

		// Put back: the newer one stays on offer, and after a restart nothing is.
		w.write("ios.list", old)
		w.check()
		w.offers(now)
		if !strings.Contains(w.log.String(), "serial 4 is older than 5") {
			t.Errorf("the log: %s", w.log)
		}
		w.restart()
		w.offers(nil)
		// The same serial on another list.
		w.list(w.first, listOf(5, entry(v1, open("1"))))
		w.check()
		w.offers(nil)
		w.write("ios.list", now)
		w.check()
		w.offers(now)
		w.restart()
		w.offers(now)

		// The reserve takes over, with a serial of its own, and the first key is refused for good.
		w.list(w.first, listOf(1<<40, entry(v1, open("1"))))
		w.check()
		taken := w.list(w.reserve, listOf(1, entry(v2, open("1"))))
		w.check()
		w.offers(taken)
		w.list(w.first, listOf(1<<41, entry(v1, open("1"))))
		w.check()
		w.offers(taken)
		w.restart()
		w.offers(nil)

		// The reserve becomes the key in use, with a new one behind it.
		w.first, w.reserve = w.reserve, w.first
		w.write("ios.list", taken)
		w.restart()
		w.offers(taken)
	})
}

// A newer list counts from the moment its signature held, also when it could
// not be offered: the one before may hold just what it withdrew.
func TestAWithdrawalCountsBeforeItsArchivesAreThere(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		for _, restart := range []bool{false, true} {
			w := newWorld(t, st)
			if err := w.o.remember(t.Context(), "ios", mark{}); err != nil {
				t.Fatal(err)
			}
			next := func() {
				if restart {
					w.restart()
				} else {
					w.check()
				}
			}
			w.write("ios/"+v1+".zip", content(v1))
			old := w.list(w.first, listOf(1, entry(v1, open("1"))))
			w.check()
			w.offers(old)
			now := w.list(w.first, listOf(2, entry(v2, open("1"))))
			w.check()
			w.offers(nil)
			w.write("ios.list", old)
			next()
			w.offers(nil)
			if !strings.Contains(w.log.String(), "serial 1 is older than 2") {
				t.Errorf("the log: %s", w.log)
			}
			w.write("ios.list", now)
			w.write("ios/"+v2+".zip", content(v2))
			next()
			w.offers(now)

			// The reserve key, too, takes over at once.
			w.list(w.reserve, listOf(1, entry("20261205.000000", open("1"))))
			w.check()
			w.offers(nil)
			w.write("ios.list", now)
			next()
			w.offers(nil)
		}
	})
}

// The folder copied again: the same bytes in other files stay on offer.
func TestTheSameArchiveWrittenAgain(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	w.write("ios/"+v1+".zip", content(v1))
	file := w.list(w.first, listOf(1, entry(v1, open("1"))))
	w.check()
	w.offers(file)
	w.write("ios/"+v1+".zip", content(v1))
	w.check()
	w.offers(file)
	if rec := w.get("/app/ui/ios/" + v1 + ".zip"); rec.Code != 200 {
		t.Errorf("its archive: %d", rec.Code)
	}
}

// What changes in the folder while the server runs.
func TestAChangeOfTheFolder(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	w.write("ios/"+v1+".zip", content(v1))
	first := w.list(w.first, listOf(1, entry(v1, open("1"))))
	w.check()
	w.offers(first)

	// The list came before its archive: nothing until it is there whole.
	second := w.list(w.first, listOf(2, entry(v2, open("1"))))
	w.check()
	w.offers(nil)
	w.write("ios/"+v2+".zip", content(v2)[:100])
	w.check()
	w.offers(nil)
	w.write("ios/"+v2+".zip", content(v2))
	w.check()
	w.offers(second)
	if rec := w.get("/app/ui/ios/" + v1 + ".zip"); rec.Code != 404 {
		t.Errorf("an archive that was taken off the list: %d", rec.Code)
	}

	// A list that is still being written leaves the one before.
	w.write("ios.list", first[:100])
	w.check()
	w.offers(second)

	// Another file under the archive's name is not sent, even before the next look.
	w.write("ios.list", second)
	w.check()
	w.write("ios/"+v2+".zip", bytes.ToUpper(content(v2)))
	if rec := w.get("/app/ui/ios/" + v2 + ".zip"); rec.Code != 404 {
		t.Errorf("a changed archive: %d", rec.Code)
	}
	w.check()
	w.offers(nil)
	w.check()
	w.offers(nil)
	w.write("ios/"+v2+".zip", content(v2))
	w.check()
	w.offers(second)

	// Everything withdrawn is a list too: it tells the apps.
	none := w.list(w.first, listOf(3))
	w.check()
	w.offers(none)

	if err := os.Remove(filepath.Join(w.dir, "ios.list")); err != nil {
		t.Fatal(err)
	}
	w.check()
	w.offers(nil)

	// A folder that is gone, and back.
	w.write("ios.list", none)
	if err := os.Rename(w.dir, w.dir+".away"); err != nil {
		t.Fatal(err)
	}
	w.check()
	w.offers(nil)
	if err := os.Rename(w.dir+".away", w.dir); err != nil {
		t.Fatal(err)
	}
	w.check()
	w.offers(none)
}

// A link that leaves the folder is not followed.
func TestALinkOutOfTheFolder(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	outside := filepath.Join(t.TempDir(), "a.zip")
	if err := os.WriteFile(outside, content(v1), 0o644); err != nil {
		t.Fatal(err)
	}
	w.write("ios/"+v2+".zip", content(v2))
	if err := os.Symlink(outside, filepath.Join(w.dir, "ios", v1+".zip")); err != nil {
		t.Fatal(err)
	}
	w.list(w.first, listOf(1, entry(v1, open("1"))))
	w.check()
	w.offers(nil)
}

// Without the note of the serial an older list could not be told later.
func TestADatabaseThatFails(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	w.write("ios/"+v1+".zip", content(v1))
	w.list(w.first, listOf(1, entry(v1, open("1"))))
	w.st.Close()
	w.check()
	w.offers(nil)
}

func TestOneAddressAsksTooOften(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	last := 0
	for range perMinute + 50 {
		last = w.get("/app/ui/ios.list").Code
	}
	if last != 429 {
		t.Errorf("after %d requests: %d", perMinute+50, last)
	}
}

func TestParseKeys(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	if k, err := ParseKeys(a, ""); err != nil || k.Reserve != nil {
		t.Errorf("%v %v", k, err)
	}
	if _, err := ParseKeys(a, b); err != nil {
		t.Error(err)
	}
	for _, c := range [][2]string{{"", ""}, {"", b}, {a[:62], ""}, {a + "00", ""}, {a, "zz"}, {a, a}} {
		if _, err := ParseKeys(c[0], c[1]); err == nil || strings.Contains(err.Error(), a) {
			t.Errorf("%q: %v", c, err)
		}
	}
}

// What Core's own tool packs and signs is offered, byte for byte.
func TestWhatTheToolMakes(t *testing.T) {
	t.Parallel()
	w := sqlite(t)
	tmp := t.TempDir()
	tool := filepath.Join(tmp, "interface")
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("go", "build", "-o", tool, "petalbook.app/core/scripts/interface")
	built := filepath.Join(tmp, "built")
	if err := os.Mkdir(built, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"index.html": "<p>", "navEntries.json": "[]", "version.txt": v1 + "\n"} {
		if err := os.WriteFile(filepath.Join(built, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keyFile, record := filepath.Join(tmp, "key.pem"), filepath.Join(tmp, "record.json")
	keys, err := ParseKeys(run(tool, "key", "-out", keyFile), "")
	if err != nil {
		t.Fatal(err)
	}
	run(tool, "pack", "-platform", "ios", "-dir", w.dir, "-record", record, "-new-record", built)
	run(tool, "list", "-platform", "ios", "-dir", w.dir, "-record", record, "-key", keyFile, "-offer", v1+":1.2:1.3")
	w.o.opt.Keys = keys
	w.check()
	want, err := os.ReadFile(filepath.Join(w.dir, "ios.list"))
	if err != nil {
		t.Fatal(err)
	}
	w.offers(want)

	// As the tool's check, which reads as an app does, takes what was served.
	srv := httptest.NewServer(w.o)
	defer srv.Close()
	got := t.TempDir()
	for _, name := range []string{"ios.list", "ios/" + v1 + ".zip"} {
		res, err := http.Get(srv.URL + Prefix + name)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(got, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out := run(tool, "check", "-platform", "ios", "-key", hex.EncodeToString(keys.First), "-app", "1.2.5", got); !strings.Contains(out, "takes "+v1) {
		t.Error(out)
	}
}
