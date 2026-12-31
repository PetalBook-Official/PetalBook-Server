package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/page"
)

// Two devices of one person and a browser change the same pages before the
// others have heard of it. TestTwoDevicesAndTheWeb plays at random and asks that
// no line is lost; here each crossing is made on purpose, and what becomes of it
// is said.

const crossedBody = "l1\nl2\nl3\nl4\nl5\nl6\nl7\n"

type crossing struct {
	t             *testing.T
	a             *acc
	web           *client
	sid           string
	phone, tablet *device
	changes       int
}

func crossed(t *testing.T, fn func(t *testing.T, x *crossing)) {
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		fn(t, &crossing{t: t, a: a, web: tm.owner, sid: tm.sid,
			phone:  newDevice(t, a, tm.editor, "write", tm.sid),
			tablet: newDevice(t, a, tm.editor, "write", tm.sid)})
	})
}

func (x *crossing) url(id string) string { return spacePath(x.sid) + "/pages/" + id }

// create makes a page in the browser.
func (x *crossing) create(title string) string {
	x.t.Helper()
	r := x.web.do("POST", spacePath(x.sid)+"/pages", obj{"meta": obj{"title": title}, "body": crossedBody}).want(x.t, 201, "")
	return r.body["id"].(string)
}

func (x *crossing) read(id string) obj {
	x.t.Helper()
	return x.web.do("GET", x.url(id), nil).want(x.t, 200, "").body
}

func (x *crossing) gone(id string) {
	x.t.Helper()
	x.web.do("GET", x.url(id), nil).want(x.t, 404, "")
}

// write saves a page in the browser, with old replaced by now in its body.
func (x *crossing) write(id, old, now string) {
	x.t.Helper()
	pg := x.read(id)
	x.web.do("PUT", x.url(id), obj{"baseRev": pg["rev"], "meta": pg["meta"], "body": replaced(x.t, pg["body"].(string), old, now)}).want(x.t, 200, "")
}

func replaced(t *testing.T, text, old, now string) string {
	t.Helper()
	if !strings.Contains(text, old) {
		t.Fatalf("no %q in %q", old, text)
	}
	return strings.Replace(text, old, now, 1)
}

// held is a page as a device took it in.
type held struct {
	id, path, text string
	base           obj
}

// take is what a device has of a page, taken in now.
func (x *crossing) take(d *device, id string) held {
	x.t.Helper()
	x.a.flush(x.sid)
	l := d.changes(x.sid, "")
	for p, f := range l.files {
		if f["page"] == id {
			return held{id: id, path: p, text: l.texts[p], base: obj{"commit": l.start["tip"], "path": p, "blob": f["blob"]}}
		}
	}
	x.t.Fatalf("the space does not list %s", id)
	return held{}
}

func (h held) edit(t *testing.T, old, now string) obj {
	t.Helper()
	return obj{"page": h.id, "path": h.path, "content": replaced(t, h.text, old, now), "base": h.base}
}

func (h held) move(to string) obj { return obj{"page": h.id, "path": to, "base": h.base} }

func (h held) delete() obj {
	return obj{"page": h.id, "path": h.path, "deleted": true, "base": h.base}
}

type crossedAnswer struct {
	Commit    string
	Written   int
	Conflicts []struct{ Kind, Page, Path, CopyPage, CopyPath string }
	Files     []struct {
		Page, Path, Blob string
		Deleted          bool
		Content          string
	}
}

func decodeApplied(t *testing.T, raw []byte) crossedAnswer {
	t.Helper()
	var out crossedAnswer
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}

func (x *crossing) body(change string, files []obj) []byte {
	x.t.Helper()
	b, err := json.Marshal(obj{"form": 1, "change": change, "files": files})
	if err != nil {
		x.t.Fatal(err)
	}
	return b
}

func (x *crossing) send(d *device, files ...obj) crossedAnswer {
	x.t.Helper()
	x.changes++
	return decodeApplied(x.t, d.apply(x.sid, fmt.Sprintf("crossed-%d", x.changes), files...).want(x.t, 200, "").raw)
}

// server is the pages of the space, by path.
func (x *crossing) server() map[string]*page.Doc {
	x.t.Helper()
	x.a.flush(x.sid)
	l := x.phone.changes(x.sid, "")
	out := map[string]*page.Doc{}
	for p, text := range l.texts {
		if strings.HasSuffix(p, ".md") && !strings.HasPrefix(p, ".petalbook/") {
			out[p] = page.Parse([]byte(text))
		}
	}
	// The browser lists the same ones, from its index.
	items := x.web.do("GET", spacePath(x.sid)+"/pages?limit=200", nil).want(x.t, 200, "").body["items"].([]any)
	if len(items) != len(out) {
		x.t.Errorf("the browser lists %d pages of %d", len(items), len(out))
	}
	return out
}

// copiesOf are the bodies of the conflict copies of a page, sorted.
func (x *crossing) copiesOf(id string) []string {
	x.t.Helper()
	var out []string
	for _, p := range x.server() {
		if p.Meta().String(page.ConflictOfKey) == id {
			out = append(out, p.Body)
		}
	}
	slices.Sort(out)
	return out
}

// oneCopy asks that the answer names one conflict of that kind with a copy of the page,
// and that the copy says whose it is.
func (x *crossing) oneCopy(r crossedAnswer, kind, id string) obj {
	x.t.Helper()
	if len(r.Conflicts) != 1 {
		x.t.Fatalf("%+v", r.Conflicts)
	}
	c := r.Conflicts[0]
	if c.Kind != kind || c.Page != id || c.CopyPage == "" || c.CopyPage == id || c.CopyPath == c.Path {
		x.t.Errorf("want a %s conflict of %s with a copy: %+v", kind, id, c)
	}
	p := x.server()[c.CopyPath]
	if p == nil || p.Meta().ID() != c.CopyPage || p.Meta().String(page.ConflictOfKey) != id {
		x.t.Fatalf("the copy at %q: %v", c.CopyPath, p)
	}
	return x.read(c.CopyPage)
}

func TestCrossedOnTheSameLine(t *testing.T) {
	t.Parallel()
	crossed(t, func(t *testing.T, x *crossing) {
		id := x.create("Line")
		onPhone, onTablet := x.take(x.phone, id), x.take(x.tablet, id)
		x.write(id, "l2", "browser")

		r := x.send(x.phone, onPhone.edit(t, "l2", "phone"))
		if got, want := x.oneCopy(r, "body", id)["body"], strings.Replace(crossedBody, "l2", "phone", 1); got != want {
			t.Errorf("the phone's copy: %q", got)
		}
		server := strings.Replace(crossedBody, "l2", "browser", 1)
		if !strings.HasSuffix(r.Files[0].Content, server) || x.read(id)["body"] != server {
			t.Errorf("the page keeps what the server had: %+v", r.Files)
		}
		r = x.send(x.tablet, onTablet.edit(t, "l2", "tablet"))
		x.oneCopy(r, "body", id)
		want := []string{strings.Replace(crossedBody, "l2", "phone", 1), strings.Replace(crossedBody, "l2", "tablet", 1)}
		if got := x.copiesOf(id); !slices.Equal(got, want) || x.read(id)["body"] != server {
			t.Errorf("copies %q, the page %q", got, x.read(id)["body"])
		}

		// The same words from both are no conflict.
		onPhone, onTablet = x.take(x.phone, id), x.take(x.tablet, id)
		x.send(x.phone, onPhone.edit(t, "l5", "both"))
		if r := x.send(x.tablet, onTablet.edit(t, "l5", "both")); len(r.Conflicts) != 0 || len(x.copiesOf(id)) != 2 {
			t.Errorf("%+v", r.Conflicts)
		}

		// A line of the header, the title, goes the same way.
		onPhone = x.take(x.phone, id)
		pg := x.read(id)
		x.web.do("PUT", x.url(id), obj{"baseRev": pg["rev"], "meta": obj{"title": "Of the browser"}, "body": pg["body"]}).want(t, 200, "")
		now := x.take(x.tablet, id).path
		r = x.send(x.phone, onPhone.edit(t, "title: Line", "title: Of the phone"))
		if c := x.oneCopy(r, "header", id); c["meta"].(obj)["title"] != "Of the phone (conflict copy)" {
			t.Errorf("the copy: %v", c["meta"])
		}
		if x.read(id)["meta"].(obj)["title"] != "Of the browser" || r.Files[0].Path != now {
			t.Errorf("the page: %v at %s", x.read(id)["meta"], r.Files[0].Path)
		}
	})
}

func TestCrossedOnOtherLines(t *testing.T) {
	t.Parallel()
	crossed(t, func(t *testing.T, x *crossing) {
		id := x.create("Lines")
		onPhone, onTablet := x.take(x.phone, id), x.take(x.tablet, id)
		x.write(id, "l1", "browser")
		first := x.send(x.phone, onPhone.edit(t, "l4", "phone"))
		second := x.send(x.tablet, onTablet.edit(t, "l7", "tablet"))
		if len(first.Conflicts)+len(second.Conflicts) != 0 || len(x.server()) != 1 {
			t.Fatalf("%+v %+v", first.Conflicts, second.Conflicts)
		}
		two := strings.NewReplacer("l1", "browser", "l4", "phone").Replace(crossedBody)
		all := strings.NewReplacer("l7", "tablet").Replace(two)
		if !strings.HasSuffix(first.Files[0].Content, two) || !strings.HasSuffix(second.Files[0].Content, all) {
			t.Errorf("answered: %q %q", first.Files[0].Content, second.Files[0].Content)
		}
		if got := x.read(id)["body"]; got != all {
			t.Errorf("the page: %q", got)
		}
		// What a device had merged is what it takes in.
		if got := x.take(x.phone, id).text; got != second.Files[0].Content {
			t.Errorf("taken in: %q", got)
		}
	})
}

func TestCrossedDeletionAndEdit(t *testing.T) {
	t.Parallel()
	crossed(t, func(t *testing.T, x *crossing) {
		// stays asks that a deletion was not carried out, because somebody wrote.
		stays := func(r crossedAnswer, id, line string) {
			t.Helper()
			if len(r.Conflicts) != 0 || r.Files[0].Deleted || !strings.Contains(r.Files[0].Content, line) {
				t.Errorf("%+v", r)
			}
			if body, _ := x.read(id)["body"].(string); !strings.Contains(body, line) {
				t.Errorf("the page: %q", body)
			}
		}
		// back asks that an edit of a deleted page brings it back.
		back := func(r crossedAnswer, id, line string) {
			t.Helper()
			if len(r.Conflicts) != 0 || r.Files[0].Deleted {
				t.Errorf("%+v", r)
			}
			if body, _ := x.read(id)["body"].(string); !strings.Contains(body, line) {
				t.Errorf("the page: %q", body)
			}
		}

		id := x.create("The browser writes")
		on := x.take(x.phone, id)
		x.write(id, "l2", "browser")
		stays(x.send(x.phone, on.delete()), id, "browser\n")

		id = x.create("The browser deletes")
		on = x.take(x.phone, id)
		x.web.do("DELETE", x.url(id), nil).want(t, 204, "")
		back(x.send(x.phone, on.edit(t, "l2", "phone")), id, "phone\n")

		id = x.create("The phone deletes first")
		onPhone, onTablet := x.take(x.phone, id), x.take(x.tablet, id)
		if r := x.send(x.phone, onPhone.delete()); !r.Files[0].Deleted {
			t.Errorf("%+v", r.Files)
		}
		x.gone(id)
		back(x.send(x.tablet, onTablet.edit(t, "l2", "tablet")), id, "tablet\n")

		id = x.create("The tablet writes first")
		onPhone, onTablet = x.take(x.phone, id), x.take(x.tablet, id)
		x.send(x.tablet, onTablet.edit(t, "l2", "tablet"))
		stays(x.send(x.phone, onPhone.delete()), id, "tablet\n")

		id = x.create("Both delete")
		onPhone, onTablet = x.take(x.phone, id), x.take(x.tablet, id)
		x.web.do("DELETE", x.url(id), nil).want(t, 204, "")
		for _, r := range []crossedAnswer{x.send(x.phone, onPhone.delete()), x.send(x.tablet, onTablet.delete())} {
			if len(r.Conflicts) != 0 || !r.Files[0].Deleted {
				t.Errorf("%+v", r)
			}
		}
		x.gone(id)
		x.server()
	})
}

func TestCrossedForAName(t *testing.T) {
	t.Parallel()
	crossed(t, func(t *testing.T, x *crossing) {
		web := x.create("Note")
		// Two devices make a page of that name, one in other capitals.
		first := x.send(x.phone, newFile("AAAAAAAAA1", "Note.md", "phone"))
		second := x.send(x.tablet, newFile("AAAAAAAAA2", "note.md", "tablet"))
		if first.Files[0].Path != "Note 2.md" || second.Files[0].Path != "note 3.md" {
			t.Errorf("%q %q", first.Files[0].Path, second.Files[0].Path)
		}
		for _, r := range []crossedAnswer{first, second} {
			if len(r.Conflicts) != 1 || r.Conflicts[0].Kind != "name" || r.Conflicts[0].Path != r.Files[0].Path || r.Conflicts[0].CopyPage != "" {
				t.Errorf("%+v", r.Conflicts)
			}
		}
		pages := x.server()
		for path, id := range map[string]string{"Note.md": web, "Note 2.md": "AAAAAAAAA1", "note 3.md": "AAAAAAAAA2"} {
			if p := pages[path]; p == nil || p.Meta().ID() != id {
				t.Errorf("%s: %v", path, p)
			}
		}

		// Both move one page: the server's place is kept, and the words written with
		// the other move arrive.
		id := x.create("Walker")
		on := x.take(x.phone, id)
		x.web.do("POST", x.url(id)+"/move", obj{"folder": "Web"}).want(t, 200, "")
		f := on.edit(t, "l2", "phone")
		f["path"] = "Phone/Walker.md"
		r := x.send(x.phone, f)
		if len(r.Conflicts) != 1 || r.Conflicts[0].Kind != "path" || r.Files[0].Path != "Web/Walker.md" {
			t.Errorf("%+v", r)
		}
		if body, _ := x.read(id)["body"].(string); !strings.Contains(body, "phone\n") {
			t.Errorf("the page: %q", body)
		}

		// A page is moved onto a name that is taken.
		r = x.send(x.phone, x.take(x.phone, id).move("Note.md"))
		if r.Files[0].Path == "Note.md" || r.Files[0].Deleted || x.server()["Note.md"].Meta().ID() != web {
			t.Errorf("%+v", r)
		}
	})
}

// losing is a way to the server on which no answer arrives: the request is taken and
// worked on, and then the line ends.
func (x *crossing) losing(d *device, change string, files []obj) []byte {
	x.t.Helper()
	answer := httptest.NewRecorder()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		defer close(done)
		x.a.h.ServeHTTP(answer, r)
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	x.a.clock.Advance(crossedPause)
	req, err := http.NewRequest("POST", srv.URL+"/api/app/spaces/"+x.sid+"/apply", bytes.NewReader(x.body(change, files)))
	if err != nil {
		x.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+d.tok)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		x.t.Fatalf("it was answered: %d", resp.StatusCode)
	}
	<-done
	if answer.Code != http.StatusOK {
		x.t.Fatalf("%d %s", answer.Code, answer.Body)
	}
	return answer.Body.Bytes()
}

// cut sends the first half of a change, and then the line ends.
func (x *crossing) cut(d *device, change string, files []obj) {
	x.t.Helper()
	b := x.body(change, files)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		x.a.h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	x.a.clock.Advance(crossedPause)
	half := io.MultiReader(bytes.NewReader(b[:len(b)/2]), failing{})
	req, err := http.NewRequest("POST", srv.URL+"/api/app/spaces/"+x.sid+"/apply", half)
	if err != nil {
		x.t.Fatal(err)
	}
	req.ContentLength = int64(len(b))
	req.Header.Set("Authorization", "Bearer "+d.tok)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			x.t.Fatal("half a change was taken")
		}
	}
	<-done
}

// crossedPause lets the limits of apply fill again.
const crossedPause = time.Minute

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, errors.New("the line is gone") }

func TestCrossedAnswerLost(t *testing.T) {
	t.Parallel()
	crossed(t, func(t *testing.T, x *crossing) {
		id := x.create("Lost")
		onPhone, onTablet := x.take(x.phone, id), x.take(x.tablet, id)
		x.write(id, "l2", "browser")
		files := []obj{onPhone.edit(t, "l2", "phone"), newFile("AAAAAAAAA1", "New.md", "new")}

		// The request does not arrive whole: nothing is written.
		x.a.flush(x.sid)
		tip := x.a.tip(x.sid)
		x.cut(x.phone, "lost", files)
		x.a.flush(x.sid)
		if x.a.tip(x.sid) != tip {
			t.Fatal("something was written")
		}

		// It arrives, and the answer does not.
		lost := decodeApplied(t, x.losing(x.phone, "lost", files))
		x.oneCopy(lost, "body", id)

		// Others go on, and the server starts anew.
		x.write(id, "l4", "later")
		x.send(x.tablet, onTablet.edit(t, "l6", "tablet"))
		x.a.flush(x.sid)
		x.a.restart(t)
		tip = x.a.tip(x.sid)

		// The phone asks whether the change is there, and sends it again.
		if got := x.phone.changes(x.sid, "change=lost").start["change"]; got != lost.Commit {
			t.Errorf("asked for: %v, not %s", got, lost.Commit)
		}
		for range 2 {
			again := decodeApplied(t, x.phone.apply(x.sid, "lost", files...).want(t, 200, "").raw)
			if fmt.Sprint(again) != fmt.Sprint(lost) {
				t.Errorf("sent again:\n%+v\n%+v", lost, again)
			}
		}
		if x.a.tip(x.sid) != tip {
			t.Error("it was made a second time")
		}
		if got := x.copiesOf(id); len(got) != 1 || len(x.server()) != 3 {
			t.Errorf("copies %q", got)
		}
		if body, _ := x.read(id)["body"].(string); body != strings.NewReplacer("l2", "browser", "l4", "later", "l6", "tablet").Replace(crossedBody) {
			t.Errorf("the page: %q", body)
		}
	})
}
