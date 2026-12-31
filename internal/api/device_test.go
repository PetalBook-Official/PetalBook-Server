package api_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
)

type obj = map[string]any

// device is a phone: it has a token and speaks to the server over a connection.
type device struct {
	t   *testing.T
	a   *acc
	url string
	tok string
	// install is the installation its requests name, "" for none.
	install string
}

func (a *acc) listen() string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.h.ServeHTTP(w, r) }))
	a.t.Cleanup(srv.Close)
	return srv.URL
}

func newDevice(t *testing.T, a *acc, c *client, access, sid string) *device {
	t.Helper()
	_, secret := mkToken(t, c, access, nil, sid)
	return &device{t: t, a: a, url: a.listen(), tok: secret}
}

type devAnswer struct {
	code int
	raw  []byte
	head http.Header
	body obj
	cut  bool // the connection ended before the answer did
}

func (r devAnswer) want(t *testing.T, code int, word string) devAnswer {
	t.Helper()
	if r.code != code || word != "" && r.body["error"] != word {
		t.Fatalf("want %d %s, got %d %.600s", code, word, r.code, r.raw)
	}
	return r
}

func (d *device) send(method, path, kind string, body io.Reader, head ...string) devAnswer {
	d.t.Helper()
	req, err := http.NewRequest(method, d.url+path, body)
	if err != nil {
		d.t.Fatal(err)
	}
	if d.tok != "" {
		req.Header.Set("Authorization", "Bearer "+d.tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}
	if d.install != "" {
		req.Header.Set("PetalBook-Install", d.install)
	}
	for i := 0; i+1 < len(head); i += 2 {
		req.Header.Set(head[i], head[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := devAnswer{code: resp.StatusCode, head: resp.Header}
	out.raw, err = io.ReadAll(resp.Body)
	out.cut = err != nil
	_ = json.Unmarshal(out.raw, &out.body)
	return out
}

func (d *device) apply(sid, change string, files ...obj) devAnswer {
	d.t.Helper()
	d.a.clock.Advance(time.Minute) // the limits are a test of their own
	b, err := json.Marshal(obj{"form": 1, "change": change, "files": files})
	if err != nil {
		d.t.Fatal(err)
	}
	return d.send("POST", "/api/app/spaces/"+sid+"/apply", "application/json", bytes.NewReader(b))
}

func (d *device) stage(data string) string {
	d.t.Helper()
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	d.send("PUT", "/api/app/blobs/"+sum, "application/octet-stream", strings.NewReader(data)).want(d.t, 200, "")
	return sum
}

type devListing struct {
	start, end obj
	files      map[string]obj
	texts      map[string]string
}

// changes reads an answer to its end: one without it is a failure.
func (d *device) changes(sid, query string) devListing {
	d.t.Helper()
	d.a.clock.Advance(time.Minute)
	r := d.send("GET", "/api/app/spaces/"+sid+"/changes?"+query, "", nil).want(d.t, 200, "")
	if ct := r.head.Get("Content-Type"); ct != "application/x-petalbook-changes" {
		d.t.Errorf("it is %q", ct)
	}
	l := devListing{files: map[string]obj{}, texts: map[string]string{}}
	in := bufio.NewReader(bytes.NewReader(r.raw))
	for l.end == nil {
		line, err := in.ReadBytes('\n')
		if err != nil {
			d.t.Fatalf("cut off: %.300s", r.raw)
		}
		var o obj
		if err := json.Unmarshal(line, &o); err != nil {
			d.t.Fatalf("%v: %s", err, line)
		}
		switch {
		case l.start == nil:
			l.start = o
		case o["end"] == true:
			l.end = o
		default:
			p := o["path"].(string)
			if p == "" {
				p = "?" + o["page"].(string) // asked for, and not there
			}
			l.files[p] = o
			if o["text"] == true {
				size, _ := o["size"].(float64)
				text := make([]byte, int(size))
				if _, err := io.ReadFull(in, text); err != nil || gitstore.BlobID(text) != o["blob"] {
					d.t.Fatalf("%s: %v, not what was announced", p, err)
				}
				l.texts[p] = string(text)
			}
		}
	}
	return l
}

func (r devAnswer) file(t *testing.T, i int) obj {
	t.Helper()
	fs, _ := r.body["files"].([]any)
	if i >= len(fs) {
		t.Fatalf("no file %d: %s", i, r.raw)
	}
	return fs[i].(obj)
}

func pageText(id, title, body string) string {
	return fmt.Sprintf("---\nid: %s\ntitle: %s\n---\n%s\n", id, title, body)
}

func newFile(id, path, body string) obj {
	return obj{"page": id, "path": path, "content": pageText(id, strings.TrimSuffix(path, ".md"), body)}
}

func (a *acc) tip(sid string) string {
	a.t.Helper()
	sp, release, err := a.mgr.Acquire(context.Background(), sid)
	if err != nil {
		a.t.Fatal(err)
	}
	defer release()
	return strings.TrimSpace(rg(a.t, sp.Root(), "rev-parse", "HEAD"))
}

// What a phone does from its first copy on, with a person at the web.
func TestADeviceTakesInAndSendsChanges(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		pg := newPage(t, tm.owner, tm.sid, "Alpha")
		id := pg["id"].(string)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		a.flush(tm.sid)
		l := d.changes(tm.sid, "")
		f := l.files["Alpha.md"]
		if f == nil || f["page"] != id || !strings.Contains(l.texts["Alpha.md"], "x\n") {
			t.Fatalf("%v", l)
		}
		tip := l.start["tip"].(string)

		// The web and the phone write to the same page.
		tm.owner.do("PUT", spacePath(tm.sid)+"/pages/"+id, obj{"baseRev": pg["rev"], "meta": pg["meta"], "body": "web\nx\n"}).want(t, 200, "")
		edited := strings.Replace(l.texts["Alpha.md"], "x\n", "x\nphone\n", 1)
		change := []obj{
			{"page": id, "path": "Alpha.md", "content": edited, "base": obj{"commit": tip, "path": "Alpha.md", "blob": f["blob"]}},
			newFile("AAAAAAAAA2", "Beta.md", "new"),
			{"path": "assets/AAAAAAAAA2/photo.jpg", "sha256": d.stage("photo")},
		}
		r := d.apply(tm.sid, "chg-1", change...).want(t, 200, "")
		if got, _ := r.file(t, 0)["content"].(string); !strings.Contains(got, "web\nx\nphone\n") {
			t.Errorf("merged: %s", r.raw)
		}
		if got := tm.owner.do("GET", spacePath(tm.sid)+"/pages/"+id, nil).want(t, 200, "").body["body"]; got != "web\nx\nphone\n" {
			t.Errorf("the page: %q", got)
		}
		if got := tm.owner.do("GET", spacePath(tm.sid)+"/pages?q=Beta", nil).want(t, 200, ""); !strings.Contains(got.raw, "AAAAAAAAA2") {
			t.Errorf("the index does not have it: %s", got.raw)
		}
		if code, _, b := fileGet(tm.owner, spacePath(tm.sid)+"/files/assets/AAAAAAAAA2/photo.jpg"); code != 200 || b != "photo" {
			t.Errorf("the photo: %d %q", code, b)
		}
		// The author is the person, and the commit says how it came.
		sp, release, err := a.mgr.Acquire(context.Background(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		msg := rg(t, sp.Root(), "log", "-1", "--format=%an%n%B", r.body["commit"].(string))
		release()
		if !strings.HasPrefix(msg, "edith\n") || !strings.Contains(msg, "Offline-change: chg-1") {
			t.Errorf("the commit: %q", msg)
		}

		// Sent again, also after others wrote and the server started anew: the same.
		newPage(t, tm.owner, tm.sid, "Later")
		a.flush(tm.sid)
		tipNow := a.tip(tm.sid)
		a.restart(t)
		if again := d.apply(tm.sid, "chg-1", change...).want(t, 200, ""); string(again.raw) != string(r.raw) || a.tip(tm.sid) != tipNow {
			t.Errorf("again:\n%s\n%s", r.raw, again.raw)
		}
		// Its id is not for another change.
		if c := d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA3", "Gamma.md", "c")).want(t, 409, "conflict"); c.body["path"] != nil {
			t.Errorf("%s", c.raw)
		}
		l = d.changes(tm.sid, "since="+tip+"&change=chg-1&ask="+tip+",0000000000000000000000000000000000000001")
		if l.start["change"] != r.body["commit"] || l.start["follows"] != true || fmt.Sprint(l.start["asked"]) != fmt.Sprint([]any{tip}) || l.files["Later.md"] == nil {
			t.Errorf("%v", l.start)
		}
		if l := d.changes(tm.sid, "contents=none"); len(l.texts) != 0 || l.files["Alpha.md"] == nil {
			t.Errorf("%v", l)
		}
	})
}

// Every refusal of the form of a request, with nothing written.
func TestADeviceIsRefusedInTheWordsOfTheContract(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		newPage(t, tm.owner, tm.sid, "Alpha")
		a.flush(tm.sid)
		tip := a.tip(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		no := strings.Repeat("0", 39) + "1"
		at := "/api/app/spaces/" + tm.sid + "/apply"
		post := func(body string) devAnswer {
			a.clock.Advance(time.Minute)
			return d.send("POST", at, "application/json", strings.NewReader(body))
		}
		post(`{"form": 2, "change": "c", "files": []}`).want(t, 400, "form_unknown")
		post(`{"change": "c", "files": []}`).want(t, 400, "form_unknown")
		post(`{"form": 1, "change": "c c", "files": []}`).want(t, 400, "invalid")
		post(`{`).want(t, 400, "invalid")
		post("{\"form\": 1, \"change\": \"\xff\"}").want(t, 400, "invalid")
		for _, bad := range []obj{
			{"page": "AAAAAAAAA1", "path": "../A.md", "content": pageText("AAAAAAAAA1", "A", "a")},
			{"page": "AAAAAAAAA1", "path": ".petalbook/space.yml", "content": pageText("AAAAAAAAA1", "A", "a")},
			{"page": "AAAAAAAAA1", "path": "A.md", "content": pageText("AAAAAAAAA2", "A", "a")},
			{"path": "assets/../A.jpg", "content": "x"},
			{"path": "assets/.x.jpg", "content": "x"},
			{"page": "AAAAAAAAA1", "path": "A.md", "content": pageText("AAAAAAAAA1", "A", "a"), "sha256": strings.Repeat("0", 64)},
			{"path": "assets/x/y.jpg", "sha256": "../../x"},
		} {
			if r := d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA9", "Z.md", "z"), bad).want(t, 400, "invalid"); r.body["path"] != bad["path"] {
				t.Errorf("%v: %s", bad["path"], r.raw)
			}
		}
		if r := d.apply(tm.sid, "chg-1", obj{"path": "assets/x/y.jpg", "sha256": strings.Repeat("0", 64)}).want(t, 400, "blob_unknown"); r.body["path"] != "assets/x/y.jpg" {
			t.Errorf("%s", r.raw)
		}
		// Every file whose base is not there is named, and no other.
		b := func(id, p string) obj {
			f := newFile(id, p, "b")
			f["base"] = obj{"commit": no, "path": p, "blob": no}
			return f
		}
		r := d.apply(tm.sid, "chg-1", b("AAAAAAAAA1", "A.md"), newFile("AAAAAAAAA2", "B.md", "b"), b("AAAAAAAAA3", "C.md")).want(t, 409, "base_unknown")
		if got, want := fmt.Sprint(r.body["files"]), fmt.Sprint([]any{obj{"page": "AAAAAAAAA1", "path": "A.md"}, obj{"page": "AAAAAAAAA3", "path": "C.md"}}); got != want {
			t.Errorf("%s", r.raw)
		}
		d.apply(tm.sid, "chg-0", obj{"path": "assets/x/y.jpg", "sha256": d.stage("one")}).want(t, 200, "")
		tip = a.tip(tm.sid)
		if r := d.apply(tm.sid, "chg-1", obj{"path": "assets/x/y.jpg", "sha256": d.stage("two")}).want(t, 409, "conflict"); r.body["path"] != "assets/x/y.jpg" {
			t.Errorf("%s", r.raw)
		}
		many := make([]obj, 10001)
		for i := range many {
			many[i] = obj{"path": fmt.Sprintf("assets/x/%d", i), "deleted": true}
		}
		d.apply(tm.sid, "chg-1", many...).want(t, 413, "change_too_large")
		if a.tip(tm.sid) != tip {
			t.Error("something was written")
		}
		get := func(q string) devAnswer {
			a.clock.Advance(time.Minute)
			return d.send("GET", "/api/app/spaces/"+tm.sid+"/changes?"+q, "", nil)
		}
		for _, q := range []string{"since=x", "contents=some", "at=1", "also=!", "change=a%20b", "since=" + tip + "&since=" + tip} {
			get(q).want(t, 400, "invalid")
		}
		get("at="+no).want(t, 409, "at_unknown")
		if l := d.changes(tm.sid, "since="+no); l.start["follows"] != false || len(l.files) != 0 {
			t.Errorf("%v", l)
		}
	})
}

// The body is held to a size before it is read, and an attachment to its limit.
func TestADeviceSendsTooMuch(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		// Said in the header: refused before a byte of it is sent.
		req := httptest.NewRequest("POST", "/api/app/spaces/"+tm.sid+"/apply", strings.NewReader("{}"))
		req.Host = "notes.example.test"
		req.ContentLength = 200 << 20
		req.Header.Set("Authorization", "Bearer "+d.tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		a.h.ServeHTTP(rec, req)
		if rec.Code != 413 || !strings.Contains(rec.Body.String(), "change_too_large") {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
		// 70 MiB of text are more than a change has, and the body has room for them.
		big := strings.Repeat("0123456789abcde\n", 70<<16)
		var parts []obj
		for i := range 9 {
			parts = append(parts, newFile(fmt.Sprintf("AAAAAAAAA%d", i), fmt.Sprintf("P%d.md", i), big[:len(big)/9]))
		}
		d.apply(tm.sid, "chg-1", parts...).want(t, 413, "change_too_large")
		sum := d.stage(strings.Repeat("x", 3000))
		a.apiOpts.MaxUpload = 2000
		a.restart(t)
		d.send("PUT", "/api/app/blobs/"+sum, "application/octet-stream", strings.NewReader(strings.Repeat("x", 3000))).want(t, 413, "file_too_large")
		if r := d.apply(tm.sid, "chg-2", newFile("AAAAAAAAA1", "A.md", "a"), obj{"path": "assets/x/y.bin", "sha256": sum}).want(t, 413, "file_too_large"); r.body["path"] != "assets/x/y.bin" {
			t.Errorf("%s", r.raw)
		}
	})
}

// Who is let in: a credential, for the spaces it names, with what its person has
// there now. Whoever is not learns nothing of the space.
func TestADeviceIsLetInByItsCredentialAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		newPage(t, tm.owner, tm.sid, "Alpha")
		a.flush(tm.sid)
		changes, apply := "/api/app/spaces/"+tm.sid+"/changes", "/api/app/spaces/"+tm.sid+"/apply"
		body := obj{"form": 1, "change": "chg-1", "files": []obj{newFile("AAAAAAAAA1", "A.md", "a")}}
		// A session is no credential here, and neither is nothing.
		for _, c := range []*client{tm.owner, a.newClient("")} {
			r := c.do("GET", changes, nil).want(t, 401, "unauthenticated")
			if !strings.HasPrefix(r.resp.Header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%v", r.resp.Header)
			}
			c.do("POST", apply, body).want(t, 401, "unauthenticated")
			c.do("HEAD", "/api/app/blobs/"+strings.Repeat("0", 64), nil).want(t, 401, "")
		}
		if r := (&device{t: t, a: a, url: a.listen(), tok: "pbt_nothing"}).send("GET", changes, "", nil); r.code != 401 {
			t.Errorf("%d %s", r.code, r.raw)
		}
		// Another's space, one that is not there, and one the token does not name.
		outsider := newDevice(t, a, tm.outsider, "write", tm.outsider.personalSpace())
		other := newDevice(t, a, tm.owner, "write", tm.owner.personalSpace())
		var said string
		for _, d := range []*device{outsider, other} {
			for _, sid := range []string{tm.sid, "01JD3K8Q7Z"} {
				g := d.send("GET", "/api/app/spaces/"+sid+"/changes", "", nil).want(t, 404, "not_found")
				p := d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 404, "not_found")
				for _, r := range []devAnswer{g, p} {
					m := r.body["message"].(string)
					if said == "" {
						said = m
					}
					if m != said || len(r.body) > 3 {
						t.Errorf("it tells more: %s", r.raw)
					}
				}
			}
		}
		// Reading is enough to take in, and not to send.
		reader := newDevice(t, a, tm.editor, "read", tm.sid)
		reader.changes(tm.sid, "")
		reader.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 403, "token_scope")
		reader.send("PUT", "/api/app/blobs/"+strings.Repeat("0", 64), "application/octet-stream", strings.NewReader("x")).want(t, 403, "token_scope")
		editor := newDevice(t, a, tm.editor, "write", tm.sid)
		editor.send("GET", changes, "", nil, viewAsHeader, tm.viewerID).want(t, 403, "")
		// The access is lost between two requests: first the writing, then all of it.
		editor.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 200, "")
		member := spacePath(tm.sid) + "/members/" + tm.editorID
		tm.owner.do("PATCH", member, obj{"role": "viewer"}).want(t, 200, "")
		editor.apply(tm.sid, "chg-2", newFile("AAAAAAAAA2", "B.md", "b")).want(t, 403, "no_permission")
		editor.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 403, "no_permission")
		editor.changes(tm.sid, "")
		tm.owner.do("DELETE", member, nil).want(t, 204, "")
		editor.send("GET", changes, "", nil).want(t, 404, "not_found")
		editor.apply(tm.sid, "chg-2", newFile("AAAAAAAAA2", "B.md", "b")).want(t, 404, "not_found")
	})
}

// A space of another organisation is no space, whoever asks; so is one in the
// recycle bin.
func TestADeviceOfAnotherOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		newPage(t, f.admB, f.spaceB, "Theirs")
		a.flush(f.spaceB)
		tip := a.tip(f.spaceB)
		own := f.root.do("POST", "/api/spaces", obj{"name": "Root's"}).want(t, 201, "").body["id"].(string)
		for who, d := range map[string]*device{"a member": newDevice(t, a, f.memA, "write", f.spaceA), "an administrator": newDevice(t, a, f.admA, "write", f.spaceA),
			"the site's administrator": newDevice(t, a, f.root, "write", own)} {
			cut := func(r devAnswer) string { delete(r.body, "request"); return fmt.Sprint(r.code, r.body) }
			for _, ask := range []func(sid string) devAnswer{
				func(sid string) devAnswer { return d.send("GET", "/api/app/spaces/"+sid+"/changes", "", nil) },
				func(sid string) devAnswer { return d.send("GET", "/api/app/spaces/"+sid+"/changes?ask="+tip, "", nil) },
				func(sid string) devAnswer { return d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")) },
			} {
				there, not := cut(ask(f.spaceB)), cut(ask("01JD3K8Q7Z"))
				if there != not || !strings.HasPrefix(there, "404 ") {
					t.Errorf("%s: %s\n%s", who, there, not)
				}
			}
		}
		if a.tip(f.spaceB) != tip {
			t.Error("the space was changed")
		}
		sid := f.memA.do("POST", "/api/spaces", obj{"name": "Bin"}).want(t, 201, "").body["id"].(string)
		d := newDevice(t, a, f.memA, "write", sid)
		a.flush(sid)
		d.changes(sid, "")
		f.root.do("DELETE", "/api/admin/spaces/"+sid, obj{"reason": "tidy up"}).want(t, 200, "")
		d.send("GET", "/api/app/spaces/"+sid+"/changes", "", nil).want(t, 404, "not_found")
		d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, 404, "not_found")
	})
}

// What an administrator decides: the space is switched off, offline copies are.
func TestADeviceOfASpaceThatIsOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		a.flush(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		changes := "/api/app/spaces/" + tm.sid + "/changes"
		root.putSetting("features.offline", false).want(t, 200, "")
		if r := d.send("GET", changes, "", nil).want(t, 403, "feature_off"); r.body["feature"] != "features.offline" {
			t.Errorf("%s", r.raw)
		}
		d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "what was written before")).want(t, 200, "")
		root.putSetting("features.offline", true).want(t, 200, "")
		d.changes(tm.sid, "")
		root.do("POST", "/api/admin/spaces/"+tm.sid+"/disable", "{}").want(t, 204, "")
		d.send("GET", changes, "", nil).want(t, 403, "space_disabled")
		d.apply(tm.sid, "chg-2", newFile("AAAAAAAAA2", "B.md", "b")).want(t, 403, "space_disabled")
	})
}

// A space without room takes what only deletes, and answers what it has made.
func TestADeviceOfASpaceWithoutRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		one := newFile("AAAAAAAAA1", "A.md", "a")
		first := d.apply(tm.sid, "chg-1", one).want(t, 200, "")
		root.putSetting("quota.bytesPerPerson", 1).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+tm.sid+"/size", nil).want(t, 200, "")
		if r := d.apply(tm.sid, "chg-2", newFile("AAAAAAAAA2", "B.md", "b")).want(t, 507, "quota_exceeded"); r.body["quota"] != "bytes" {
			t.Errorf("%s", r.raw)
		}
		if again := d.apply(tm.sid, "chg-1", one).want(t, 200, ""); string(again.raw) != string(first.raw) {
			t.Errorf("%s", again.raw)
		}
		f := first.file(t, 0)
		d.apply(tm.sid, "chg-3", obj{"page": "AAAAAAAAA1", "path": "A.md", "deleted": true, "base": obj{"commit": first.body["commit"], "path": "A.md", "blob": f["blob"]}}).want(t, 200, "")
		tm.owner.do("GET", spacePath(tm.sid)+"/pages/AAAAAAAAA1", nil).want(t, 404, "")
		// With a little room, text goes in and an attachment that is larger does not.
		root.putSetting("quota.bytesPerPerson", 50_000_000).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+tm.sid+"/size", nil).want(t, 200, "")
		used := int64(usedOf(t, usageOf(t, tm.owner), "bytes"))
		root.putSetting("quota.bytesPerPerson", used+1000).want(t, 200, "")
		photo := obj{"path": "assets/x/y.jpg", "sha256": d.stage(strings.Repeat("y", 5000))}
		d.apply(tm.sid, "chg-4", photo).want(t, 507, "quota_exceeded")
		d.apply(tm.sid, "chg-5", newFile("AAAAAAAAA5", "E.md", "e")).want(t, 200, "")
	})
}

// Drafts are nobody's to give out, and of a page that a device deletes only its person's own goes.
func TestADeviceAndTheDrafts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		var ids, urls []string
		for _, title := range []string{"Alpha", "Beta"} {
			pg := newPage(t, tm.owner, tm.sid, title)
			ids, urls = append(ids, pg["id"].(string)), append(urls, spacePath(tm.sid)+"/pages/"+pg["id"].(string))
			tm.owner.draft(urls[len(urls)-1], pg["rev"].(string), title, "secret thoughts\n").want(t, 200, "")
			tm.editor.draft(urls[len(urls)-1], pg["rev"].(string), title, "secret, mine\n").want(t, 200, "")
		}
		a.flush(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		l := d.changes(tm.sid, "")
		if s := fmt.Sprint(l.texts); strings.Contains(s, "secret") || !strings.Contains(s, "title: Alpha") {
			t.Fatal(s)
		}
		at := func(p string) obj { return obj{"commit": l.start["tip"], "path": p, "blob": l.files[p]["blob"]} }
		d.apply(tm.sid, "chg-1", obj{"page": ids[0], "path": "Alpha.md", "deleted": true, "base": at("Alpha.md")},
			obj{"page": ids[1], "path": "Beta.md", "content": l.texts["Beta.md"] + "phone\n", "base": at("Beta.md")}).want(t, 200, "")
		if _, err := store.GetDraft(context.Background(), a.st.Q(), tm.sid, ids[0], tm.editorID); err == nil {
			t.Error("the draft that who deleted the page had of it is there")
		}
		if dr, err := store.GetDraft(context.Background(), a.st.Q(), tm.sid, ids[0], tm.ownerID); err != nil || !strings.Contains(dr.Body, "secret") {
			t.Errorf("another person's draft of the deleted page: %v %v", dr, err)
		}
		if dr, err := store.GetDraft(context.Background(), a.st.Q(), tm.sid, ids[1], tm.ownerID); err != nil || !strings.Contains(dr.Body, "secret") {
			t.Errorf("the other draft: %v %v", dr, err)
		}
	})
}

// An archived space is brought back for a device as for anybody.
func TestADeviceOfAnArchivedSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", obj{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		d := newDevice(t, a, admin, "write", sid)
		tip := d.changes(sid, "").start["tip"]
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		a.clock.Advance(48 * time.Hour)
		admin.do("POST", "/api/admin/spaces/"+sid+"/archive", nil).want(t, 202, "")
		var r devAnswer
		eventually(t, "the space to be back", func() bool {
			r = d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a"))
			if r.code == 503 && (r.body["error"] != "restoring" || r.head.Get("Retry-After") == "") {
				t.Fatalf("%d %s", r.code, r.raw)
			}
			return r.code == 200
		})
		// What is answered is at the remote, and what waits for it is never given out.
		if got := strings.TrimSpace(rg(t, remote, "rev-parse", "main")); got != r.body["commit"] {
			t.Errorf("the remote has %s, the answer %v", got, r.body["commit"])
		}
		if l := d.changes(sid, "since="+tip.(string)); l.start["follows"] != true || l.files["A.md"] == nil {
			t.Errorf("%v", l)
		}
	})
}

// Attachments that are kept in a repository of their own.
func TestADeviceSendsAttachmentsKeptApart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote, arem := filterRemote(t), filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", obj{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		pid := admin.do("GET", spacePath(sid)+"/pages", nil).body["items"].([]any)[0].(obj)["id"].(string)
		own := admin.upload(spacePath(sid), pid, "own.txt", []byte("OWN")).want(t, 201, "").body["path"].(string)
		own = strings.TrimPrefix(own, "/")
		admin.do("PUT", spacePath(sid)+"/remote/assets", connectBody("file://"+arem)).want(t, 200, "")
		d := newDevice(t, a, admin, "write", sid)
		stored := func() string {
			if strings.TrimSpace(rg(t, arem, "for-each-ref")) == "" {
				return ""
			}
			return rg(t, arem, "ls-tree", "-r", "--name-only", "main")
		}
		photo := d.stage("photo")
		at := "assets/AAAAAAAAA1/photo.jpg"
		for _, bad := range []string{"assets/../A.jpg", "assets/.x.jpg", "assets/x\\y.jpg", "assets//x.jpg"} {
			if r := d.apply(sid, "chg-0", obj{"path": at, "sha256": photo}, obj{"path": bad, "sha256": photo}).want(t, 400, "invalid"); r.body["path"] != bad || strings.Contains(stored(), "photo") {
				t.Errorf("%s, stored %s", r.raw, stored())
			}
		}
		d.apply(sid, "chg-0", obj{"path": at, "sha256": photo}, obj{"path": at, "sha256": d.stage("other")}).want(t, 400, "invalid")
		// Another file is in the space's own folder, from before.
		if r := d.apply(sid, "chg-0", obj{"path": at, "sha256": photo}, obj{"path": own, "sha256": photo}).want(t, 409, "conflict"); r.body["path"] != own || strings.Contains(stored(), "photo") {
			t.Errorf("%s, stored %s", r.raw, stored())
		}
		files := []obj{newFile("AAAAAAAAA1", "A.md", "![](/"+at+")"), {"path": at, "sha256": photo}, newFile("AAAAAAAAA2", "B.md", "b")}
		r := d.apply(sid, "chg-1", files...).want(t, 200, "")
		if f := r.file(t, 1); f["path"] != at || f["blob"] != gitstore.BlobID([]byte("photo")) || f["deleted"] != false || r.file(t, 2)["path"] != "B.md" {
			t.Errorf("%s", r.raw)
		}
		if !strings.Contains(stored(), "AAAAAAAAA1/photo.jpg") {
			t.Errorf("stored %s", stored())
		}
		if again := d.apply(sid, "chg-1", files...).want(t, 200, ""); string(again.raw) != string(r.raw) {
			t.Errorf("%s", again.raw)
		}
		if r := d.apply(sid, "chg-2", obj{"path": at, "sha256": d.stage("other")}, newFile("AAAAAAAAA3", "C.md", "c")).want(t, 409, "conflict"); r.body["path"] != at {
			t.Errorf("%s", r.raw)
		}
		admin.do("GET", spacePath(sid)+"/pages/AAAAAAAAA3", nil).want(t, 404, "")
		blob := gitstore.BlobID([]byte("photo"))
		moved := "assets/AAAAAAAAA1/Tree.jpg"
		base := func(b string) obj { return obj{"commit": r.body["commit"], "path": at, "blob": b} }
		d.apply(sid, "chg-3", obj{"path": moved, "base": base(gitstore.BlobID([]byte("else")))}).want(t, 409, "base_unknown")
		r3 := d.apply(sid, "chg-3", obj{"path": moved, "base": base(blob)}, obj{"path": at, "deleted": true, "base": base(blob)}).want(t, 200, "")
		if f, g := r3.file(t, 0), r3.file(t, 1); f["blob"] != blob || g["deleted"] != false || g["blob"] != blob || !strings.Contains(stored(), "Tree.jpg") {
			t.Errorf("%s, stored %s", r3.raw, stored())
		}
	})
}

// Staged bytes are their person's, checked, and gone after a day.
func TestStagedBytes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		o := newDevice(t, a, tm.owner, "write", tm.sid)
		sum := d.stage("photo")
		at := "/api/app/blobs/" + sum
		d.stage("photo") // again
		d.send("HEAD", at, "", nil).want(t, 200, "")
		o.send("HEAD", at, "", nil).want(t, 404, "")
		o.apply(tm.sid, "chg-1", obj{"path": "assets/x/y.jpg", "sha256": sum}).want(t, 400, "blob_unknown")
		d.send("PUT", at, "application/octet-stream", strings.NewReader("other")).want(t, 400, "invalid")
		for _, bad := range []string{"x", strings.ToUpper(sum), sum + "0", "..%2f" + sum[3:]} {
			if r := d.send("PUT", "/api/app/blobs/"+bad, "application/octet-stream", strings.NewReader("photo")); r.code != 400 {
				t.Errorf("%s: %d %s", bad, r.code, r.raw)
			}
		}
		staged := func() (n int) {
			filepath.WalkDir(filepath.Join(a.dir, "device-blobs"), func(_ string, e os.DirEntry, err error) error {
				if err == nil && !e.IsDir() {
					n++
				}
				return nil
			})
			return n
		}
		if staged() != 1 {
			t.Errorf("%d files", staged())
		}
		a.clock.Advance(20 * time.Hour)
		d.send("HEAD", at, "", nil).want(t, 200, "")
		a.clock.Advance(20 * time.Hour)
		if err := a.mgr.SweepStagedBlobs(context.Background()); err != nil || staged() != 1 {
			t.Errorf("%v, %d files", err, staged())
		}
		a.clock.Advance(5 * time.Hour)
		d.send("HEAD", at, "", nil).want(t, 404, "")
		if err := a.mgr.SweepStagedBlobs(context.Background()); err != nil || staged() != 0 {
			t.Errorf("%v, %d files", err, staged())
		}
	})
}

// The limits of how often, and what they are counted for.
func TestADeviceAsksTooOften(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		a.flush(tm.sid)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		o := newDevice(t, a, tm.owner, "write", tm.sid)
		ask := func(d *device) devAnswer { return d.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil) }
		put := func(d *device) devAnswer {
			return d.send("POST", "/api/app/spaces/"+tm.sid+"/apply", "application/json", strings.NewReader(`{"form": 1, "change": "c", "files": []}`))
		}
		for _, x := range []struct {
			n int
			f func(*device) devAnswer
		}{{30, ask}, {10, put}} {
			for range x.n {
				x.f(d).want(t, 200, "")
			}
			if r := x.f(d).want(t, 429, "rate_limited"); r.head.Get("Retry-After") == "" {
				t.Error("no Retry-After")
			}
			x.f(o).want(t, 200, "")
			a.clock.Advance(time.Minute)
			x.f(d).want(t, 200, "")
		}
	})
}

// On a server for one person too a device needs a token: a page of the web that
// the browser has open must not reach these routes.
func TestADeviceOfASingleUserServer(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, rt := range [][2]string{{"GET", "/api/app/spaces/x/changes"}, {"POST", "/api/app/spaces/x/apply"}, {"PUT", "/api/app/blobs/" + strings.Repeat("0", 64)}} {
		if code, _, raw := f.do(rt[0], rt[1], nil, "Content-Type", map[bool]string{true: "application/octet-stream", false: "application/json"}[rt[0] == "PUT"]); code != 401 {
			t.Errorf("%s %s: %d %s", rt[0], rt[1], code, raw)
		}
	}
}
