package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const oldApp, goodApp = "ios/1.9.0 (os ios; bridge 1; web b7)", "ios/2.0.0 (os ios; bridge 1; web b7)"

func jsonBody(t *testing.T, v any) io.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

// An app below the site's lowest version is refused before anything of the request
// counts, keeps its sign-in, and goes on where it was after the update.
func TestAnAppThatIsTooOld(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		id := newPage(t, tm.owner, tm.sid, "One")["id"].(string)
		a.flush(tm.sid)
		p := a.signInApp(t, "edith")
		p.keep(tm.sid).want(t, 200, "")
		page := p.pageOf(t)
		if m := page.do("GET", "/api/meta", nil).want(t, 200, ""); m.body["api"] != 1.0 || m.body["clients"] != nil {
			t.Fatalf("%s", m.raw)
		}
		for _, bad := range []any{"new", "v2", "2.0.0 beta", "1.2.3.4.5", 2} {
			root.putSetting("apps.minVersion.ios", bad).want(t, 400, "")
		}
		root.putSetting("apps.minVersion.ios", " 2.0.0 ").want(t, 200, "")
		m := page.do("GET", "/api/meta", nil, clientHeader, oldApp).want(t, 200, "")
		if !strings.Contains(m.raw, `"clients":{"ios":{"min":"2.0.0"}}`) {
			t.Fatalf("%s", m.raw)
		}

		// The page of the app.
		path := spacePath(tm.sid) + "/pages/" + id
		old := page.do("GET", path, nil).want(t, 200, "")
		for _, c := range [][2]string{{"GET", path}, {"PUT", path}, {"PUT", path + "/draft"}, {"GET", "/api/spaces"}, {"POST", "/api/login"}} {
			r := page.do(c[0], c[1], obj{"baseRev": old.body["rev"], "meta": obj{"title": "X"}, "body": "x"}, clientHeader, oldApp).want(t, 426, "client_too_old")
			if r.body["min"] != "2.0.0" {
				t.Errorf("%s", r.raw)
			}
		}
		if r := page.do("GET", path, nil).want(t, 200, ""); r.body["rev"] != old.body["rev"] || r.body["draft"] != nil {
			t.Errorf("something was written: %s", r.raw)
		}
		for _, says := range []string{goodApp, "ios/10.0 (os ios)", "desktop/0.1.0 (os windows)", "desktop/unknown (os windows)", "web/0.1.0 (os windows)", "web/unknown (((", "other/1.0", "iosthing/1.0", "", "((("} {
			page.do("GET", path, nil, clientHeader, says).want(t, 200, "")
		}
		// An app that does not say its version, or says none that can be compared, cannot pass by that.
		noVersion := []string{"ios/unknown (os ios)", "ios/build-7 (os ios)", "ios/2.0.0.0.0 (os ios)", "ios/9.0.0 (((", "ios/", "ios"}
		for _, says := range append(noVersion, "ios/2.0.0-beta.1 (os ios)") {
			if r := page.do("GET", path, nil, clientHeader, says); r.code != 426 || r.body["min"] != "2.0.0" {
				t.Errorf("%q: %d %s", says, r.code, r.raw)
			}
		}

		// What the app sends by itself: refused before the credential and the body.
		late := newFile("BBBBBBBBB1", "Late.md", "written offline\n")
		send := func(says string) devAnswer {
			return p.send("POST", "/api/app/spaces/"+tm.sid+"/apply", "application/json",
				jsonBody(t, obj{"form": 1, "change": "chg-1", "files": []obj{late}}), clientHeader, says)
		}
		send(oldApp).want(t, 426, "client_too_old")
		p.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil, clientHeader, oldApp).want(t, 426, "client_too_old")
		page.do("GET", spacePath(tm.sid)+"/pages/BBBBBBBBB1", nil).want(t, 404, "")
		tok := p.tok
		p.tok = "nobody"
		p.send("GET", "/api/app/spaces/"+tm.sid+"/changes", "", nil, clientHeader, oldApp).want(t, 426, "client_too_old")
		p.tok = tok

		// It stays signed in, and what has to go from the device is still heard of.
		p.renew(t)
		p.send("POST", "/api/app/session", "application/json", strings.NewReader("{}"), clientHeader, oldApp).want(t, 204, "")
		page.do("GET", "/api/session", nil, clientHeader, oldApp).want(t, 200, "")
		page.do("GET", "/api/ping?n=a1", nil, clientHeader, oldApp).want(t, 204, "")
		p.send("GET", "/api/app/copies", "", nil, clientHeader, oldApp).want(t, 200, "")
		p.send("POST", "/api/app/copies/heads", "application/json", jsonBody(t, obj{"spaces": []obj{{"id": tm.sid, "unsent": 1}}}), clientHeader, oldApp).want(t, 200, "")

		// After the update the same change is taken.
		send(goodApp).want(t, 200, "")
		page.do("GET", spacePath(tm.sid)+"/pages/BBBBBBBBB1", nil).want(t, 200, "")

		if r := p.send("DELETE", "/api/app/copies/"+tm.sid, "application/json", jsonBody(t, obj{"install": phoneID}), clientHeader, oldApp); r.code >= 400 {
			t.Errorf("%d %s", r.code, r.raw)
		}
		page.do("POST", "/api/logout", obj{}, clientHeader, oldApp).want(t, http.StatusNoContent, "")
		root.putSetting("apps.minVersion.ios", "").want(t, 200, "")
		send(oldApp).want(t, 200, "")
		for _, says := range noVersion {
			root.do("GET", "/api/spaces", nil, clientHeader, says).want(t, 200, "")
		}
	})
}

// The lowest versions are the site's alone: no organization has them, neither of its own
// nor by a rule the site makes for it.
func TestTheLowestAppVersionIsTheSitesAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDomFx(t, a)
		org := "/api/admin/tenants/" + f.tenB + "/settings"
		for _, c := range []*client{f.root, f.admB} {
			if r := c.do("GET", org, nil).want(t, 200, ""); strings.Contains(r.raw, "apps.minVersion") {
				t.Errorf("%s", r.raw)
			}
			for _, platform := range []string{"desktop", "ios", "android"} {
				for _, b := range []obj{{"value": "9.0.0"}, {"lower": obj{"mode": "lock"}}} {
					c.do("PUT", org+"/apps.minVersion."+platform, b).want(t, 404, "not_found")
				}
			}
		}
		f.root.do("PUT", org+"/apps.minVersion.ios", obj{"siteRule": obj{"value": "9.0.0"}}).want(t, 404, "not_found")
		f.admB.putSetting("apps.minVersion.ios", "9.0.0").want(t, 403, "")
		if r := f.admB.do("GET", "/api/meta", nil, clientHeader, oldApp).want(t, 200, ""); r.body["clients"] != nil {
			t.Errorf("%s", r.raw)
		}
	})
}

// A shared page is read by an app of any version. One of a newer format is read only
// for whoever may edit it, and a save is refused.
func TestASharedPageOfANewerFormat(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.editors(t)
		r := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		h, err := a.mgr.Open(ctxBG, mustUser(t, a, "mem-acme"), f.sid)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		p, err := h.Space.Get(f.id)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(h.Space.Root(), filepath.FromSlash(p.Path))
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(strings.Replace(string(data), "---\n", "---\npetalbook_format: 2\n", 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.Reindex(); err != nil {
			t.Fatal(err)
		}
		f.root.putSetting("apps.minVersion.ios", "2.0.0").want(t, 200, "")
		n := f.otto.do("GET", f.shared(""), nil, clientHeader, oldApp).want(t, 200, "")
		if r.body["newerFormat"] != nil || n.body["newerFormat"] != true || n.body["access"] != "read" || n.body["body"] != r.body["body"] {
			t.Fatalf("%s\n%s", r.raw, n.raw)
		}
		f.otto.do("PUT", f.shared(""), edited(n, "x\n")).want(t, 409, "page_format_newer")
	})
}
