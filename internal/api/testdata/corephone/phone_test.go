package api_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/client/copies"
	"petalbook.app/core/client/phone"
)

// Core's own engine of a phone against this server. It lies here, where the go command
// does not look, until the version of Core in go.mod has client/phone; then it moves to
// internal/api. (A build tag would not do: go mod tidy reads the files of every tag.)
// Until then, from the top of the repository, with a go.work that uses such a Core:
//
//	go test -overlay internal/api/testdata/corephone/overlay.json ./internal/api -run TestAPhone

// phoneHost is the shell's half: it has the sign-in, and refreshes it when it is asked to.
type phoneHost struct {
	mu        sync.Mutex
	t         *testing.T
	app       *app
	refreshes int
}

func (h *phoneHost) Token(_ context.Context, fresh bool) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if fresh {
		h.app.renew(h.t)
		h.refreshes++
	}
	return h.app.tok, nil
}

func openPhone(t *testing.T, dir, person string, h *phoneHost) *phone.Engine {
	t.Helper()
	e, err := phone.Open(context.Background(), phone.Options{Dir: dir, Origin: h.app.url, Person: person, Name: "Edith", Host: h, Device: "A phone",
		FreeDisk: func() (int64, error) { return 10 << 30, nil },
		Client:   copies.Client{Platform: "ios", Version: "0.1.0", OS: "26.1", Bridge: 1, Engine: "0.3.0"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e
}

func phoneReads(t *testing.T, e *phone.Engine, path string) (int, string) {
	t.Helper()
	r, err := e.Handle(context.Background(), phone.Request{Method: "GET", Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r.Status, string(b)
}

func TestAPhoneKeepsAndReadsASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		file := "assets/2026/12/abcdefghjk-pic.png"
		d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "One.md", "The heliotrope grows."), obj{"path": file, "sha256": d.stage("a picture")}).want(t, 200, "")

		dir := filepath.Join(t.TempDir(), "phone")
		h := &phoneHost{t: t, app: a.signInApp(t, "edith")}
		e := openPhone(t, dir, tm.editorID, h)
		offers, err := e.Spaces(context.Background())
		if err != nil || !slices.ContainsFunc(offers, func(o phone.Offer) bool { return o.Space == tm.sid && o.Name == "Team" }) {
			t.Fatalf("%+v %v", offers, err)
		}
		id, err := e.Keep(context.Background(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		until := func(what string, ok func(phone.SpaceState) bool) {
			t.Helper()
			for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				st := e.State()
				if len(st.Spaces) == 1 && ok(st.Spaces[0]) {
					return
				}
				if time.Now().After(end) {
					t.Fatalf("not %s: %+v", what, st)
				}
				a.clock.Advance(time.Second)
			}
		}
		is := func(state string) func(phone.SpaceState) bool {
			return func(s phone.SpaceState) bool { return s.State == state }
		}
		until("kept", is(copies.StateOK))
		if code, b := phoneReads(t, e, "/device/api/spaces/"+id+"/pages/AAAAAAAAA1"); code != http.StatusOK || !strings.Contains(b, "heliotrope") {
			t.Fatalf("%d %s", code, b)
		}
		if code, b := phoneReads(t, e, "/device/api/spaces/"+id+"/files/"+(&url.URL{Path: file}).EscapedPath()); code != http.StatusOK || b != "a picture" {
			t.Fatalf("%d %s", code, b)
		}
		// What somebody else writes arrives.
		d.apply(tm.sid, "chg-2", newFile("AAAAAAAAA2", "Two.md", "marigold")).want(t, 200, "")
		a.clock.Advance(11 * time.Minute) // and the access token expires
		if err := e.SyncNow(context.Background()); err != nil {
			t.Fatal(err)
		}
		if code, b := phoneReads(t, e, "/device/api/spaces/"+id+"/pages/AAAAAAAAA2"); code != http.StatusOK || !strings.Contains(b, "marigold") {
			t.Fatalf("%d %s", code, b)
		}
		h.mu.Lock()
		if h.refreshes == 0 {
			t.Error("the sign-in was never refreshed")
		}
		h.mu.Unlock()
		// An administrator has it removed: it goes from the phone, which says so.
		l := root.do("GET", "/api/admin/offline-copies", nil).want(t, 200, "").body["items"].([]any)
		if len(l) != 1 {
			t.Fatalf("%v", l)
		}
		root.reverify(t)
		root.do("POST", "/api/admin/offline-copies/remove", obj{"user": tm.editorID, "install": l[0].(obj)["install"], "spaces": []string{tm.sid}}).want(t, 200, "")
		a.clock.Advance(time.Minute)
		_ = e.SyncNow(context.Background())
		eventually(t, "the removal to be confirmed", func() bool {
			a.clock.Advance(time.Second)
			return root.do("GET", "/api/admin/offline-copies", nil).body["items"].([]any)[0].(obj)["state"] == "removed"
		})
		if code, b := phoneReads(t, e, "/device/api/spaces/"+id+"/pages/AAAAAAAAA1"); code == http.StatusOK {
			t.Fatalf("it is still read: %s", b)
		}
	})
}
