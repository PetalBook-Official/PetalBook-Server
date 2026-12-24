//go:build corephone

package api_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/copies"
	"petalbook.app/core/client/phone"
)

// Core's own engine of a phone against this server. It is built with the tag corephone
// until the version of Core in go.mod has client/phone:
//
//	go test ./internal/api -tags corephone -run TestAPhone

type phoneHost struct{ tok string }

func (h phoneHost) Token(context.Context, bool) (string, error) { return h.tok, nil }

func openPhone(t *testing.T, dir, person string, d *device) *phone.Engine {
	t.Helper()
	e, err := phone.Open(context.Background(), phone.Options{Dir: dir, Origin: d.url, Person: person, Name: "Edith", Host: phoneHost{d.tok}, Device: "A phone",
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
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		file := "assets/2026/12/abcdefghjk-pic.png"
		d.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "One.md", "The heliotrope grows."), obj{"path": file, "sha256": d.stage("a picture")}).want(t, 200, "")

		dir := filepath.Join(t.TempDir(), "phone")
		e := openPhone(t, dir, tm.editorID, d)
		offers, err := e.Spaces(context.Background())
		if err != nil || len(offers) != 1 || offers[0].Space != tm.sid || offers[0].Name != "Team" {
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
		a.clock.Advance(time.Minute)
		if err := e.SyncNow(context.Background()); err != nil {
			t.Fatal(err)
		}
		if code, b := phoneReads(t, e, "/device/api/spaces/"+id+"/pages/AAAAAAAAA2"); code != http.StatusOK || !strings.Contains(b, "marigold") {
			t.Fatalf("%d %s", code, b)
		}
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
