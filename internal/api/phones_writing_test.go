package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/client/copies"
	"petalbook.app/core/client/phone"
	"petalbook.app/server/internal/store"
)

// Two phones with Core's own engine, written in without a network, and a browser.
// Core plays the same against a server of its tests; here it is this one, with its
// sign-ins, roles, quotas and drafts.

type phonesWorld struct {
	t   *testing.T
	a   *acc
	tm  team
	url string

	serving sync.RWMutex // held to exchange the handler (restart)
	lose    atomic.Bool  // the answer to the next change does not arrive
}

func newPhonesWorld(t *testing.T, a *acc) *phonesWorld {
	t.Helper()
	w := &phonesWorld{t: t, a: a, tm: newTeam(t, a)}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.serving.RLock()
		defer w.serving.RUnlock()
		if strings.HasSuffix(r.URL.Path, "/apply") && w.lose.CompareAndSwap(true, false) {
			rec := httptest.NewRecorder()
			a.h.ServeHTTP(rec, r)
			if rec.Code != http.StatusOK {
				t.Errorf("the change whose answer is lost: %d %s", rec.Code, rec.Body)
			}
			panic(http.ErrAbortHandler)
		}
		a.h.ServeHTTP(rw, r)
	}))
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w
}

// restart is a server that starts anew: it knows what is on the disk and in the
// database.
func (w *phonesWorld) restart() {
	w.t.Helper()
	w.serving.Lock()
	defer w.serving.Unlock()
	if err := w.a.mgr.CloseSpace(context.Background(), w.tm.sid); err != nil {
		w.t.Fatal(err)
	}
	w.a.restart(w.t)
}

func (w *phonesWorld) page(id string) string { return spacePath(w.tm.sid) + "/pages/" + id }

// create makes a page in the browser of the space's owner.
func (w *phonesWorld) create(title, body string) string {
	w.t.Helper()
	return w.tm.owner.do("POST", spacePath(w.tm.sid)+"/pages", obj{"meta": obj{"title": title}, "body": body}).want(w.t, 201, "").body["id"].(string)
}

func (w *phonesWorld) write(id, old, now string) {
	w.t.Helper()
	pg := w.tm.owner.do("GET", w.page(id), nil).want(w.t, 200, "").body
	w.tm.owner.do("PUT", w.page(id), obj{"baseRev": pg["rev"], "meta": pg["meta"], "body": replaced(w.t, pg["body"].(string), old, now)}).want(w.t, 200, "")
}

func (w *phonesWorld) body(id string) string {
	w.t.Helper()
	return w.tm.owner.do("GET", w.page(id), nil).want(w.t, 200, "").body["body"].(string)
}

func (w *phonesWorld) root() string {
	w.t.Helper()
	w.a.flush(w.tm.sid)
	sp, release, err := w.a.mgr.Acquire(context.Background(), w.tm.sid)
	if err != nil {
		w.t.Fatal(err)
	}
	defer release()
	return sp.Root()
}

func (w *phonesWorld) commits() string {
	w.t.Helper()
	return rg(w.t, w.root(), "rev-list", "--count", "HEAD")
}

// having are the files of the server's space with a text in them, sorted.
func (w *phonesWorld) having(text string) []string {
	w.t.Helper()
	var out []string
	for p, s := range textsIn(w.t, w.root()) {
		if strings.Contains(s, text) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// textsIn are the pages below root, and the files that keep folders.
func textsIn(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".md") && d.Name() != ".gitkeep" {
			return nil
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// writer is a phone that may write, with the team's space on it. It is the app
// around the engine too: it has the sign-in, and there is a network or none.
type writer struct {
	w            *phonesWorld
	t            *testing.T
	dir, id      string
	device       string
	off          atomic.Bool
	e            *phone.Engine
	mu           sync.Mutex
	app          *app
	username, at string
}

// phone gives a person a phone that keeps the space.
func (w *phonesWorld) phone(username, device string) *writer {
	w.t.Helper()
	p := &writer{w: w, t: w.t, dir: filepath.Join(w.t.TempDir(), "phone"), id: mustUserID(w.t, w.a, username), username: username, device: device,
		app: w.a.signInApp(w.t, username), at: spacePath(w.tm.sid)}
	p.open()
	w.t.Cleanup(func() { _ = p.e.Close(context.Background()) })
	w.a.flush(w.tm.sid)
	if _, err := p.e.Keep(context.Background(), w.tm.sid); err != nil {
		w.t.Fatal(err)
	}
	p.sync()
	return p
}

func (p *writer) open() {
	p.t.Helper()
	var err error
	if p.e, err = phone.Open(context.Background(), phone.Options{Dir: p.dir, Origin: p.w.url, Person: p.id, Name: p.username, Host: p, Device: p.device, Transport: p, Writes: true,
		FreeDisk: func() (int64, error) { return 10 << 30, nil },
		Client:   copies.Client{Platform: "ios", Version: "0.1.0", OS: "26.1", Bridge: 1, Engine: "0.3.0"}}); err != nil {
		p.t.Fatal(err)
	}
}

// restart ends the app, and starts it again.
func (p *writer) restart() {
	p.t.Helper()
	if err := p.e.Close(context.Background()); err != nil {
		p.t.Fatal(err)
	}
	p.open()
}

func (p *writer) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.off.Load() {
		return nil, errors.New("there is no network")
	}
	p.w.a.clock.Advance(10 * time.Second) // the limits are a test of their own
	return http.DefaultTransport.RoundTrip(r)
}

func (p *writer) Token(_ context.Context, fresh bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !fresh {
		return p.app.tok, nil
	}
	if p.off.Load() {
		return "", errors.New("there is no network")
	}
	p.w.serving.RLock()
	r := p.app.refreshWith(p.app.refresh)
	p.w.serving.RUnlock()
	if r.code != http.StatusOK {
		why, _ := r.body["petalbook_reason"].(string)
		keep, _ := r.body["copies"].(string)
		return "", &phone.Ended{Code: why, Copies: keep, Msg: r.raw}
	}
	p.app.tok, p.app.refresh = r.body["access_token"].(string), r.body["refresh_token"].(string)
	return p.app.tok, nil
}

func (p *writer) signInAgain() {
	p.t.Helper()
	next := p.w.a.signInApp(p.t, p.username)
	p.mu.Lock()
	p.app = next
	p.mu.Unlock()
	p.e.Event(phone.SignedInAgain)
}

// ask sends a request of the web app to the engine.
func (p *writer) ask(method, path string, in any) (int, obj) {
	p.t.Helper()
	var b []byte
	if in != nil {
		var err error
		if b, err = json.Marshal(in); err != nil {
			p.t.Fatal(err)
		}
	}
	r, err := p.e.Handle(context.Background(), phone.Request{Method: method, Path: "/device" + path, Header: map[string]string{"Content-Type": "application/json"}, Body: b})
	if err != nil {
		p.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Fatalf("%s %s: %v", method, path, err)
	}
	out := obj{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			out["raw"] = string(raw)
		}
	}
	return r.Status, out
}

func (p *writer) ok(method, path string, in any) obj {
	p.t.Helper()
	code, out := p.ask(method, path, in)
	if code < 200 || code > 299 {
		p.t.Fatalf("%s %s on %s: %d %v", method, path, p.device, code, out)
	}
	return out
}

func (p *writer) refused(method, path string, in any, code int, word string) {
	p.t.Helper()
	if got, out := p.ask(method, path, in); got != code || out["error"] != word {
		p.t.Errorf("%s %s on %s: %d %v, not %d %s", method, path, p.device, got, out, code, word)
	}
}

func (p *writer) page(id string) obj { p.t.Helper(); return p.ok("GET", p.at+"/pages/"+id, nil) }

func (p *writer) body(id string) string { p.t.Helper(); return p.page(id)["body"].(string) }

// edited is the save of a page with other words in it.
func (p *writer) edited(id, old, now string) obj {
	p.t.Helper()
	pg := p.page(id)
	return obj{"baseRev": pg["rev"], "meta": pg["meta"], "body": replaced(p.t, pg["body"].(string), old, now)}
}

func (p *writer) write(id, old, now string) {
	p.t.Helper()
	p.ok("PUT", p.at+"/pages/"+id, p.edited(id, old, now))
}

func (p *writer) create(folder, title, body string) string {
	p.t.Helper()
	return p.ok("POST", p.at+"/pages", obj{"folder": folder, "meta": obj{"title": title}, "body": body})["id"].(string)
}

func (p *writer) sync() {
	p.t.Helper()
	p.w.a.flush(p.w.tm.sid) // a phone is told of what is committed
	if err := p.e.SyncNow(context.Background()); err != nil {
		p.t.Fatalf("%s: %v", p.device, err)
	}
}

func (p *writer) unsent() []any {
	p.t.Helper()
	return p.ok("GET", "/api/copies/"+p.w.tm.sid+"/unsent", nil)["items"].([]any)
}

func (p *writer) state() phone.SpaceState {
	p.t.Helper()
	l := p.e.State().Spaces
	if len(l) != 1 {
		p.t.Fatalf("%s has %+v", p.device, l)
	}
	return l[0]
}

// settle is what the app asks for before it goes back to the server.
func (p *writer) settle() {
	p.t.Helper()
	if s := p.ok("POST", "/api/copies/"+p.w.tm.sid+"/settle", obj{}); s["settled"] != true {
		p.t.Fatalf("%s: %v, with %v", p.device, s, p.unsent())
	}
}

// inStep says that the phone has the files of the server, and nothing else.
func (p *writer) inStep() {
	p.t.Helper()
	dirs, err := filepath.Glob(filepath.Join(p.dir, "*", "spaces", "*"))
	if err != nil || len(dirs) != 1 {
		p.t.Fatalf("%v %v", dirs, err)
	}
	if here, there := textsIn(p.t, dirs[0]), textsIn(p.t, p.w.root()); !maps.Equal(here, there) {
		p.t.Errorf("%s has\n%q\nand the server\n%q", p.device, here, there)
	}
	if l := p.unsent(); len(l) != 0 {
		p.t.Errorf("%s has not sent %v", p.device, l)
	}
}

// add puts a file into a page on the phone, in parts as the page of the app does.
func (p *writer) add(page, name string, data []byte) string {
	p.t.Helper()
	up := p.at + "/uploads/" + strings.ReplaceAll(name, ".", "-")
	for at := 0; at < len(data); at += 2 << 20 {
		p.ok("PUT", up, obj{"at": at, "size": len(data), "data": base64.StdEncoding.EncodeToString(data[at:min(len(data), at+2<<20)])})
	}
	return p.ok("POST", p.at+"/pages/"+page+"/assets?name="+name, obj{"upload": path.Base(up), "size": len(data)})["path"].(string)
}

// Files added without a network, small and large, to a page and to a new one: here at
// once, and on the server once with their pages, though an answer is lost and both start anew.
func TestPhonesAddFilesWithoutANetwork(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		a.setup("root", pw)
		w := newPhonesWorld(t, a)
		one := w.create("One", "one\n")
		p := w.phone("edith", "Edith's phone")
		p.inStep()

		p.off.Store(true)
		large := bytes.Repeat([]byte("0123456789abcdef"), 3<<20/16)
		made := p.create("Fresh", "Made", "made\n")
		files := map[string][]byte{}
		for _, f := range []struct {
			page, last, name string
			data             []byte
		}{{one, "one\n", "small.png", pngBytes}, {made, "made\n", "large.bin", large}} {
			at := strings.TrimPrefix(p.add(f.page, f.name, f.data), "/")
			p.write(f.page, f.last, f.last+"[f](../"+at+")\n")
			files[at] = f.data
		}
		p.restart()
		for at, data := range files {
			if code, b := phoneReads(t, p.e, "/device"+p.at+"/files/"+at); code != http.StatusOK || b != string(data) {
				t.Errorf("%s without a network: %d, %d bytes", at, code, len(b))
			}
		}

		w.lose.Store(true)
		p.off.Store(false)
		_ = p.e.SyncNow(t.Context()) // it fails, unless the engine had begun by itself
		if w.lose.Load() {
			t.Fatal("nothing was sent")
		}
		w.restart()
		p.restart()
		p.settle()
		for at, data := range files {
			if code, _, b := fileGet(w.tm.owner, spacePath(w.tm.sid)+"/files/"+at); code != http.StatusOK || b != string(data) {
				t.Errorf("%s on the server: %d, %d bytes", at, code, len(b))
			}
			if l := w.having(path.Base(at)); len(l) != 1 {
				t.Errorf("%s is shown by %v", at, l)
			}
		}
		if n := rowCount(t, a, `SELECT COUNT(*) FROM attachments WHERE space_id = '`+w.tm.sid+`'`); n != len(files) {
			t.Errorf("%d files on the server, want %d", n, len(files))
		}
	})
}

// Everything a person does, by two people on their phones and one of them at a
// computer: without a network, with the app ended and started, with the answer lost and
// the server started anew before it is asked again.
func TestPhonesWriteWithoutANetwork(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		w := newPhonesWorld(t, a)
		web, sid := w.tm.owner, w.tm.sid
		one, two, three := w.create("One", crossedBody), w.create("Two", "two\n"), w.create("Three", "three\n")
		web.do("PUT", w.page(two), obj{"baseRev": web.do("GET", w.page(two), nil).body["rev"], "meta": obj{"title": "Two"}, "body": "See [One](One.md).\n"}).want(t, 200, "")
		web.do("POST", spacePath(sid)+"/folders", obj{"path": "Old"}).want(t, 201, "")
		pic := strings.TrimPrefix(web.upload(spacePath(sid), one, "pic.png", pngBytes).want(t, 201, "").body["path"].(string), "/")
		p, q := w.phone("edith", "Edith's phone"), w.phone("olive", "Olive's phone")
		p.inStep()
		picture := "/device" + p.at + "/files/" + pic
		if code, b := phoneReads(t, p.e, picture); code != http.StatusOK || b != string(pngBytes) {
			t.Fatalf("the picture: %d %q", code, b)
		}

		p.off.Store(true)
		p.write(one, "l2", "of Edith")
		made := p.create("Fresh", "Made", "made\n![](../"+pic+")\n")
		d := p.edited(made, "made\n", "made\nand drafted\n")
		d["prev"] = ""
		p.ok("PUT", p.at+"/pages/"+made+"/draft", d)
		p.ok("POST", p.at+"/folders", obj{"path": "Empty"})
		p.ok("POST", p.at+"/folders", obj{"path": "Drawer"})
		p.ok("POST", p.at+"/pages/"+two+"/move", obj{"folder": "Drawer"})
		p.ok("POST", p.at+"/folders/move", obj{"from": "Drawer", "to": "Chest"})
		p.ok("DELETE", p.at+"/folders?path=Old", nil)
		p.ok("DELETE", p.at+"/pages/"+three, nil)
		p.refused("GET", p.at+"/pages/"+one+"/history", nil, 409, "online_only")

		q.write(one, "l2", "of Olive")
		q.write(one, "l6", "six of Olive")
		q.sync()
		w.write(one, "l4", "of the browser")

		p.restart()
		if got := p.body(one); !strings.Contains(got, "of Edith\n") {
			t.Errorf("after a start: %q", got)
		}
		if code, b := phoneReads(t, p.e, picture); code != http.StatusOK || b != string(pngBytes) {
			t.Errorf("the picture without a network: %d %q", code, b)
		}
		before := w.commits()
		p.ok("POST", p.at+"/pages/"+made+"/commit", obj{"version": p.page(made)["draft"].(obj)["version"]})
		w.lose.Store(true)
		p.off.Store(false)
		_ = p.e.SyncNow(t.Context()) // it fails, unless the engine had begun by itself
		if w.lose.Load() {
			t.Fatal("nothing was sent")
		}
		w.restart()
		p.restart()
		p.settle()
		if n := rg(t, w.root(), "rev-list", "--count", "--grep=Changed-via: offline", "HEAD"); n != "2" { // and that of Olive
			t.Errorf("%s commits of two changes; there were %s in all, now %s", n, before, w.commits())
		}
		q.sync()
		p.inStep()
		q.inStep()

		all := strings.NewReplacer("l2", "of Olive", "l4", "of the browser", "l6", "six of Olive").Replace(crossedBody)
		files := textsIn(t, w.root())
		for _, f := range []string{"Empty/.gitkeep", "Chest/Two.md", "Fresh/Made.md"} {
			if _, ok := files[f]; !ok {
				t.Errorf("no %s in %q", f, slices.Sorted(maps.Keys(files)))
			}
		}
		if len(w.having("id: "+three)) != 0 || files["Old/.gitkeep"] != "" || !strings.Contains(files["Chest/Two.md"], "(../One.md ") || !strings.Contains(files["Fresh/Made.md"], "and drafted\n") {
			t.Errorf("%q", files)
		}
		copied := w.having("of Edith\n")
		if len(copied) != 1 || !strings.Contains(files[copied[0]], "conflict_of: "+one) || w.body(one) != all {
			t.Fatalf("both versions: %q, the page %q", copied, w.body(one))
		}
		for _, x := range []*writer{p, q} {
			if got := x.body(one); got != all {
				t.Errorf("%s: %q", x.device, got)
			}
		}
		if n := p.state().Conflicts; n != 1 || q.state().Conflicts != 0 {
			t.Errorf("%d conflicts are told of", n)
		}

		// The history says who, whichever device it was, and that it was one.
		author := func(path, text string) string {
			return rg(t, w.root(), "log", "-1", "--format=%an, %(trailers:key=Changed-via,valueonly,separator=)", "-S"+text, "--", path)
		}
		if got := author(copied[0], "of Edith"); got != "edith, offline" {
			t.Errorf("Edith's: %q", got)
		}
		if got := author("One.md", "six of Olive"); got != "olive, offline" {
			t.Errorf("Olive's: %q", got)
		}
		hist := web.do("GET", w.page(made)+"/history", nil).want(t, 200, "").body["items"].([]any)
		if len(hist) != 1 || hist[0].(obj)["author"] != "edith" || hist[0].(obj)["via"] != "offline" {
			t.Errorf("%v", hist)
		}
		devices := map[string]string{}
		for _, it := range root.do("GET", "/api/admin/audit?kind=offline_copy_added", nil).want(t, 200, "").body["items"].([]any) {
			x := it.(obj)
			devices[jsonText(x["detail"])] = jsonText(x["actor"])
		}
		if len(devices) != 2 {
			t.Errorf("the audit log: %v", devices)
		}
		for who, device := range map[string]string{w.tm.editorID: "Edith's phone", w.tm.ownerID: "Olive's phone"} {
			if !slices.ContainsFunc(slices.Collect(maps.Keys(devices)), func(k string) bool {
				return strings.Contains(k, device) && strings.Contains(devices[k], who)
			}) {
				t.Errorf("no %s of %s in %v", device, who, devices)
			}
		}

		// One deletes what the other writes in: the text stays. A folder goes on both.
		p.off.Store(true)
		p.write(two, "See", "Edith says: see")
		q.ok("DELETE", q.at+"/pages/"+two, nil)
		q.ok("DELETE", q.at+"/folders?path=Empty", nil)
		q.sync()
		p.off.Store(false)
		p.sync()
		q.sync()
		p.inStep()
		q.inStep()
		if got := q.body(two); !strings.Contains(got, "Edith says") || len(w.having("id: "+two)) != 1 {
			t.Errorf("%q in %q", got, w.having("id: "+two))
		}
		if _, ok := textsIn(t, w.root())["Empty/.gitkeep"]; ok {
			t.Error("the folder is there")
		}
	})
}

// A person has a draft of a page at the server and another on the phone. Each is a
// text of its own: sending the one leaves the other as it is, with the person.
func TestAPhoneAndTheServerHaveADraftOfOnePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		w := newPhonesWorld(t, a)
		body := strings.ReplaceAll(crossedBody, "\n", "\n\n") // the browser merges by paragraphs
		one := w.create("One", body)
		p := w.phone("edith", "Edith's phone")
		edith, url := w.tm.editor, w.page(one)
		rev := edith.do("GET", url, nil).want(t, 200, "").body["rev"]
		edith.draft(url, rev, "One", strings.Replace(body, "l1", "at the computer", 1)).want(t, 200, "")

		p.off.Store(true)
		d := p.edited(one, "l7", "on the phone")
		d["prev"] = ""
		p.ok("PUT", p.at+"/pages/"+one+"/draft", d)
		w.write(one, "l4", "of Olive")
		p.off.Store(false)
		p.settle()
		p.inStep()
		if got, want := w.body(one), strings.NewReplacer("l4", "of Olive", "l7", "on the phone").Replace(body); got != want {
			t.Errorf("the page: %q", got)
		}
		dr, err := store.GetDraft(t.Context(), a.st.Q(), w.tm.sid, one, w.tm.editorID)
		if err != nil || !strings.Contains(dr.Body, "at the computer") || strings.Contains(dr.Body, "on the phone") {
			t.Fatalf("the draft at the server: %+v %v", dr, err)
		}
		if p.page(one)["draft"] != nil {
			t.Error("the phone has its draft still")
		}

		// At the computer it is shown with what the phone wrote, and saved so.
		if d, _ := edith.do("GET", url, nil).want(t, 200, "").body["draft"].(obj); d["merged"] != true || !strings.Contains(d["body"].(string), "on the phone") {
			t.Errorf("shown at the computer: %v", d)
		}
		edith.commit(url).want(t, 200, "")
		p.sync()
		p.inStep()
		if got, want := p.body(one), strings.NewReplacer("l1", "at the computer", "l4", "of Olive", "l7", "on the phone").Replace(body); got != want {
			t.Errorf("both: %q", got)
		}

		// The page is deleted at the computer while the phone has a draft of it: the
		// draft stays, and brings the page back when it is sent.
		p.off.Store(true)
		d = p.edited(one, "l2", "in a draft")
		d["prev"] = ""
		p.ok("PUT", p.at+"/pages/"+one+"/draft", d)
		w.tm.owner.do("DELETE", url, nil).want(t, 204, "")
		p.off.Store(false)
		p.sync()
		if got, _ := p.page(one)["draft"].(obj); got == nil || !strings.Contains(got["body"].(string), "in a draft") {
			t.Fatalf("the draft on the phone: %v", got)
		}
		p.settle()
		p.inStep()
		if got := w.body(one); !strings.Contains(got, "in a draft") {
			t.Errorf("the page: %q", got)
		}
	})
}

// Whatever keeps a phone from sending, what was written stays on it, is counted, and
// goes once when it may.
func TestAPhoneThatMayNotSendKeepsWhatWasWritten(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		w := newPhonesWorld(t, a)
		olive, members := w.tm.owner, spacePath(w.tm.sid)+"/members"
		one, other := w.create("One", crossedBody), w.create("Other", "other\n")
		p := w.phone("edith", "Edith's phone")

		// stays asks that the text is here and not there, and that the space cannot be
		// written in, for that reason.
		stays := func(text string) {
			t.Helper()
			if got := p.body(one); !strings.Contains(got, text) || len(p.unsent()) != 1 {
				t.Errorf("%q, with %v", got, p.unsent())
			}
			if l := w.having(text); len(l) != 0 {
				t.Errorf("it was sent: %q", l)
			}
		}
		readOnly := func(reason string) {
			t.Helper()
			if s := p.state(); s.State != copies.StateReadOnly || s.Reason != reason {
				t.Errorf("%+v, not %s", s, reason)
			}
			p.refused("PUT", p.at+"/pages/"+one, p.edited(one, "l7", "too late"), 403, "no_permission")
		}
		goes := func(text string) {
			t.Helper()
			p.sync()
			p.inStep()
			if l := w.having(text); !slices.Equal(l, []string{"One.md"}) {
				t.Errorf("%q is in %q", text, l)
			}
		}

		p.off.Store(true)
		p.write(one, "l1", "before the end")
		olive.do("DELETE", members+"/"+w.tm.editorID, nil).want(t, 204, "")
		p.off.Store(false)
		_ = p.e.SyncNow(t.Context())
		stays("before the end")
		readOnly(copies.ReasonUnshared)
		olive.adds(t, w.tm.sid, "edith", "viewer")
		w.write(other, "other", "others go on")
		p.sync()
		stays("before the end")
		readOnly(copies.ReasonNoPermission)
		if got := p.body(other); got != "others go on\n" {
			t.Errorf("%q", got)
		}
		olive.do("PATCH", members+"/"+w.tm.editorID, obj{"role": "editor"}).want(t, 200, "")
		goes("before the end")

		// The space is over its owner's quota.
		root.reverify(t)
		root.putSetting("quota.bytesPerPerson", 1).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+w.tm.sid+"/size", nil).want(t, 200, "")
		p.write(one, "l2", "without room")
		if err := p.e.SyncNow(t.Context()); err == nil {
			t.Error("it was sent without room")
		}
		if s := p.state(); s.Reason != copies.ReasonServerFull || s.Held != 0 {
			t.Errorf("%+v", s)
		}
		stays("without room")
		root.putSetting("quota.bytesPerPerson", 1<<30).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+w.tm.sid+"/size", nil).want(t, 200, "")
		goes("without room")

		// The sign-in is ended from the computer.
		p.off.Store(true)
		p.write(one, "l3", "signed out")
		w.tm.editor.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		p.off.Store(false)
		var ended *phone.Ended
		if err := p.e.SyncNow(t.Context()); !errors.As(err, &ended) {
			t.Errorf("%v", err)
		}
		stays("signed out")
		readOnly(copies.ReasonSignedOut)
		p.restart()
		stays("signed out")
		p.signInAgain()
		goes("signed out")
	})
}

// The space is in a repository elsewhere too, and somebody pushes to that from their own
// clone while a phone writes.
func TestAPhoneAndACloneChangeTheSamePages(t *testing.T) {
	t.Parallel()
	o := remoteOpts(&netSwitch{}, []string{"*"}, true)
	o.oauth = true
	eachAccountsOnce(t, o, func(t *testing.T, a *acc) {
		w := newPhonesWorld(t, a)
		base, remote := spacePath(w.tm.sid), bareRemote(t)
		same, lines := w.create("Same", crossedBody), w.create("Lines", crossedBody)
		w.a.flush(w.tm.sid)
		w.tm.owner.do("PUT", base+"/remote", connectBody(remote)).want(t, 200, "")
		p := w.phone("edith", "Edith's phone")
		clone := filepath.Join(t.TempDir(), "clone")
		rg(t, t.TempDir(), "clone", "-q", remote, clone)
		push := func(files map[string]string) {
			t.Helper()
			for name, text := range files {
				at := filepath.Join(clone, name)
				if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0o755), os.WriteFile(at, []byte(text), 0o644)); err != nil {
					t.Fatal(err)
				}
			}
			rg(t, clone, "add", "-A")
			rg(t, clone, "commit", "-qm", "from a clone")
			rg(t, clone, "push", "-q", "origin", "HEAD:main")
		}
		was := textsIn(t, clone)

		p.off.Store(true)
		p.write(same, "l2", "on the phone")
		p.write(lines, "l2", "on the phone")
		p.ok("POST", p.at+"/folders", obj{"path": "Docs"})
		const kept = "why this folder is here\n"
		push(map[string]string{"Same.md": replaced(t, was["Same.md"], "l2", "in the clone"), "Lines.md": replaced(t, was["Lines.md"], "l6", "in the clone"),
			"Docs/.gitkeep": kept, "Papers/.gitkeep": kept})
		p.off.Store(false)
		p.settle() // the server has not heard of the push, it may be
		eventually(t, "the server to have joined both", func() bool {
			w.a.clock.Advance(time.Minute)
			w.tm.owner.do("POST", base+"/remote/sync", nil).want(t, 200, "")
			return len(w.having("in the clone")) == 2 && len(w.having("on the phone")) >= 2
		})
		p.sync()
		p.inStep()
		if got, want := p.body(lines), strings.NewReplacer("l2", "on the phone", "l6", "in the clone").Replace(crossedBody); got != want {
			t.Errorf("other lines: %q", got)
		}
		texts := textsIn(t, w.root())
		here, there := w.having("on the phone"), w.having("in the clone")
		if len(here) != 2 || len(there) != 2 || len(w.having("conflict_of: "+same)) != 1 {
			t.Errorf("the same line: %q and %q in %q", here, there, slices.Sorted(maps.Keys(texts)))
		}
		if texts["Docs/.gitkeep"] != kept || texts["Papers/.gitkeep"] != kept {
			t.Errorf("%q", texts)
		}

		// A folder kept by a text goes with it.
		p.ok("POST", p.at+"/folders/move", obj{"from": "Papers", "to": "Shelf"})
		p.ok("DELETE", p.at+"/folders?path=Docs", nil)
		p.settle()
		w.tm.owner.do("POST", base+"/remote/sync", nil).want(t, 200, "")
		rg(t, clone, "pull", "-q", "--ff-only", "origin", "main")
		if got := textsIn(t, clone); got["Shelf/.gitkeep"] != kept || len(got) != len(texts)-1 {
			t.Errorf("the clone has %q", got)
		}
		p.inStep()
	})
}
