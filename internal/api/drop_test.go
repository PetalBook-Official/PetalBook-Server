package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// The drop area (Core's docs/api.md, "Drop area" and its "As built"): a person's own place for a text, a link or a
// file to take on another device. Nobody else reaches it, an administrator included.

func dropFile(c *client, name string, data []byte, extra ...string) result {
	h := append([]string{"Content-Type", "application/octet-stream"}, extra...)
	return c.do("POST", "/api/drop/files?name="+url.QueryEscape(name), string(data), h...)
}

func dropText(t *testing.T, c *client, text string) map[string]any {
	t.Helper()
	return c.do("POST", "/api/drop", map[string]any{"kind": "text", "text": text}).want(t, 201, "").body
}

func dropList(t *testing.T, c *client, query string) result {
	t.Helper()
	return c.do("GET", "/api/drop"+query, nil).want(t, 200, "")
}

func dropIDs(r result) []string {
	var out []string
	for _, it := range r.body["items"].([]any) {
		out = append(out, it.(map[string]any)["id"].(string))
	}
	return out
}

func dropFiles(t *testing.T, a *acc) []string {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(a.dir, "drop"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestDropMakesListsPinsAndDeletesItems(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		first := dropText(t, c, "  keep my spaces  ")
		if first["kind"] != "text" || first["text"] != "  keep my spaces  " || first["pinned"] != false || first["bytes"] != float64(18) || first["created"] == "" || first["expires"] == nil {
			t.Fatalf("%v", first)
		}
		a.clock.Advance(time.Second)
		link := c.do("POST", "/api/drop", map[string]any{"kind": "link", "url": "https://example.org/a?b=c", "title": "An <b>example</b>"}).want(t, 201, "").body
		if link["kind"] != "link" || link["url"] != "https://example.org/a?b=c" || link["title"] != "An <b>example</b>" || link["bytes"] == float64(0) {
			t.Fatalf("%v", link)
		}
		a.clock.Advance(time.Second)
		file := dropFile(c, "../../etc/pass\x00wd.txt", []byte("hello")).want(t, 201, "").body
		if file["kind"] != "file" || file["name"] != "pass-wd.txt" && file["name"] != "passwd.txt" || file["bytes"] != float64(5) || file["type"] != "text/plain" {
			t.Fatalf("%v", file)
		}
		if _, has := file["text"]; has {
			t.Fatalf("%v", file)
		}
		l := dropList(t, c, "")
		if got := dropIDs(l); strings.Join(got, ",") != strings.Join([]string{file["id"].(string), link["id"].(string), first["id"].(string)}, ",") {
			t.Fatalf("newest first: %v", got)
		}
		u := l.body["usage"].(map[string]any)
		if u["items"] != float64(3) || u["bytes"] != float64(18+5+len("https://example.org/a?b=c")+len("An <b>example</b>")) || u["maxBytes"] != float64(1<<30) || u["maxFileBytes"] != float64(100<<20) || u["maxItems"] != float64(1000) || l.body["expiryDays"] != float64(7) || l.body["next"] != nil {
			t.Fatalf("%v", l.raw)
		}
		// Pinned items come first and have no expiry; unpinning gives one again.
		p := c.do("PATCH", "/api/drop/"+first["id"].(string), map[string]any{"pinned": true}).want(t, 200, "").body
		if p["pinned"] != true || p["expires"] != nil {
			t.Fatalf("%v", p)
		}
		if got := dropIDs(dropList(t, c, "")); got[0] != first["id"] {
			t.Fatalf("pinned first: %v", got)
		}
		p = c.do("PATCH", "/api/drop/"+first["id"].(string), map[string]any{"pinned": false}).want(t, 200, "").body
		if p["pinned"] != false || p["expires"] == nil {
			t.Fatalf("%v", p)
		}
		// Deleting removes the row and the file for good.
		if len(dropFiles(t, a)) != 1 {
			t.Fatalf("%v", dropFiles(t, a))
		}
		c.do("DELETE", "/api/drop/"+file["id"].(string), nil).want(t, 204, "")
		c.do("DELETE", "/api/drop/"+file["id"].(string), nil).want(t, 404, "not_found")
		if len(dropFiles(t, a)) != 0 {
			t.Fatalf("the file stayed: %v", dropFiles(t, a))
		}
		if n := len(dropIDs(dropList(t, c, ""))); n != 2 {
			t.Fatalf("%d", n)
		}
	})
}

func TestDropPagesWithACursor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		uid := mustUserID(t, a, "kazuha")
		for i := 0; i < 53; i++ {
			it := store.DropItem{ID: store.NewDropID(a.clock.Now().Add(time.Duration(i) * time.Millisecond)), UserID: uid, Kind: "text", Text: "x", Bytes: 1, Created: a.clock.Now(), Expires: a.clock.Now().Add(24 * time.Hour)}
			if err := store.AddDropItem(context.Background(), a.st.Q(), it, 1<<20); err != nil {
				t.Fatal(err)
			}
		}
		l := dropList(t, c, "")
		next, _ := l.body["next"].(string)
		if len(dropIDs(l)) != 50 || next == "" {
			t.Fatalf("%d %q", len(dropIDs(l)), next)
		}
		l2 := dropList(t, c, "?cursor="+url.QueryEscape(next))
		if len(dropIDs(l2)) != 3 || l2.body["next"] != nil {
			t.Fatalf("%d", len(dropIDs(l2)))
		}
		c.do("GET", "/api/drop?cursor=garbage", nil).want(t, 400, "invalid")
	})
}

func TestDropRefusesWhatIsNotAnItem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		post := func(body any) result { return c.do("POST", "/api/drop", body) }
		for _, bad := range []map[string]any{
			{"kind": "text", "text": ""},
			{"kind": "text", "text": "a\x00b"},
			{"kind": "text", "text": strings.Repeat("é", 20001)},
			{"kind": "link", "url": "javascript:alert(1)"},
			{"kind": "link", "url": "data:text/html,hi"},
			{"kind": "link", "url": "ftp://example.org/x"},
			{"kind": "link", "url": "https:///nohost"},
			{"kind": "link", "url": "https://example.org/" + strings.Repeat("a", 2100)},
			{"kind": "link", "url": "https://example.org/", "title": strings.Repeat("t", 201)},
			{"kind": "file", "text": "x"},
			{"kind": "other"},
			{"text": "no kind"},
		} {
			post(bad).want(t, 400, "invalid")
		}
		// 20,000 characters is the most, counted in characters.
		post(map[string]any{"kind": "text", "text": strings.Repeat("é", 20000)}).want(t, 201, "")
		dropFile(c, "", []byte("x")).want(t, 400, "invalid")
		dropFile(c, "empty", nil).want(t, 400, "invalid")
		c.do("POST", "/api/drop/files?name=a", "x", "Content-Type", "application/json").want(t, 415, "")
		c.do("PATCH", "/api/drop/anything", map[string]any{"pinned": "yes"}).want(t, 404, "not_found")
		first := dropText(t, c, "x")
		c.do("PATCH", "/api/drop/"+first["id"].(string), map[string]any{"pinned": "yes"}).want(t, 400, "invalid")
		c.do("GET", "/api/drop/"+first["id"].(string)+"/file", nil).want(t, 404, "not_found")
	})
}

func TestDropFilesAreDownloadsAndOnlySafeImagesAreShownInline(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		check := func(r result, disp, ctype string) {
			t.Helper()
			h := r.resp.Header
			if h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") ||
				h.Get("Cache-Control") != "private, no-store" || h.Get("Cross-Origin-Resource-Policy") != "same-origin" {
				t.Fatalf("headers: %v", h)
			}
			if !strings.HasPrefix(h.Get("Content-Disposition"), disp) || h.Get("Content-Type") != ctype {
				t.Fatalf("%q %q (want %s %s)", h.Get("Content-Disposition"), h.Get("Content-Type"), disp, ctype)
			}
		}
		// A picture is a download unless the request asks to show it, and then it is shown as the type of its bytes.
		img := dropFile(c, "photo.txt", pngBytes).want(t, 201, "").body
		if img["type"] != "image/png" {
			t.Fatalf("the type is the bytes': %v", img)
		}
		id := img["id"].(string)
		r := c.do("GET", "/api/drop/"+id+"/file", nil)
		if r.code != 200 || r.raw != string(pngBytes) {
			t.Fatalf("%d", r.code)
		}
		check(r, `attachment; filename="photo.txt"`, "application/octet-stream")
		check(c.do("GET", "/api/drop/"+id+"/file?inline=1", nil), "inline", "image/png")
		// HTML, SVG and a script are downloads, however they are named and however inline is asked.
		for name, data := range map[string]string{
			"page.png":  "<!DOCTYPE html><html><script>alert(1)</script></html>",
			"pic.svg":   `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`,
			"x.html":    "<html><body>hi</body></html>",
			"note.jpeg": "plain text that claims to be a jpeg",
		} {
			it := dropFile(c, name, []byte(data)).want(t, 201, "").body
			if strings.HasPrefix(it["type"].(string), "image/") && it["type"] != "image/svg+xml" {
				t.Fatalf("%s sniffed as %v", name, it["type"])
			}
			rr := c.do("GET", "/api/drop/"+it["id"].(string)+"/file?inline=1", nil)
			check(rr, "attachment; filename=\""+name+"\"", "application/octet-stream")
		}
		// A name with other letters is carried in both forms of the header.
		u := dropFile(c, "中转站 \"a\".txt", []byte("x")).want(t, 201, "").body
		cd := c.do("GET", "/api/drop/"+u["id"].(string)+"/file", nil).resp.Header.Get("Content-Disposition")
		if !strings.Contains(cd, "filename*=UTF-8''%E4%B8%AD%E8%BD%AC%E7%AB%99%20%22a%22.txt") || strings.ContainsAny(strings.SplitN(cd, "; filename*", 2)[0], "\r\n") {
			t.Fatalf("%q", cd)
		}
		// The file is stored under the item's id, never under what the person called it.
		for _, f := range dropFiles(t, a) {
			if strings.ContainsAny(f, "./ ") {
				t.Fatalf("a stored name: %q", f)
			}
		}
		// Ranges are served.
		rg := c.do("GET", "/api/drop/"+id+"/file", nil, "Range", "bytes=0-3")
		if rg.code != 206 || rg.raw != "\x89PNG" {
			t.Fatalf("%d %q", rg.code, rg.raw)
		}
	})
}

func TestAnotherPersonCannotReachADropItemAndNeitherCanAnAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		secret := dropText(t, f.memB, "my secret text")
		file := dropFile(f.memB, "secret.txt", []byte("my secret file")).want(t, 201, "").body
		ids := []string{secret["id"].(string), file["id"].(string)}
		tenB := "tenant:" + f.tenB
		// Everyone else: another member of the organisation, its administrator, the other organisation's, the person's own
		// organisation console (the administrator names the scope), and a site administrator, in the site's scope and in
		// the organisation's console.
		who := map[string]*client{"member A": f.memA, "admin B": f.admB, "admin A": f.admA, "site admin": f.root, "dual in A": f.dualA}
		for name, c := range who {
			if n := len(dropIDs(c.do("GET", "/api/drop", nil).want(t, 200, ""))); n != 0 {
				t.Errorf("%s lists %d items of another person", name, n)
			}
			for _, id := range ids {
				c.do("GET", "/api/drop/"+id+"/file", nil).want(t, 404, "not_found")
				c.do("PATCH", "/api/drop/"+id, map[string]any{"pinned": true}).want(t, 404, "not_found")
				c.do("POST", "/api/drop/"+id+"/inbox", nil).want(t, 404, "not_found")
				c.do("DELETE", "/api/drop/"+id, nil).want(t, 404, "not_found")
			}
		}
		// An organisation's console is for the administration's routes: the scope header on a drop route is refused, so
		// entering the console of the person's organisation reaches nothing of it, for the site's administrator or its own.
		for name, c := range map[string]*client{"site in B": f.root, "admin B in B": f.admB, "member B in B": f.memB} {
			for _, id := range ids {
				c.do("GET", "/api/drop/"+id+"/file", nil, "PetalBook-Scope", tenB).want(t, 400, "invalid")
				c.do("DELETE", "/api/drop/"+id, nil, "PetalBook-Scope", tenB).want(t, 400, "invalid")
			}
			c.do("GET", "/api/drop", nil, "PetalBook-Scope", tenB).want(t, 400, "invalid")
			_ = name
		}
		// Nothing of it changed, and the owner still has both.
		if got := dropIDs(dropList(t, f.memB, "")); len(got) != 2 {
			t.Fatalf("%v", got)
		}
		if r := f.memB.do("GET", "/api/drop/"+ids[1]+"/file", nil); r.raw != "my secret file" {
			t.Fatalf("%q", r.raw)
		}
		// No administrator route lists them, and a view as the person is read only.
		f.root.do("GET", "/api/drop", nil, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
	})
}

func TestADropAreaIsNotForTokensOrSingleUserMode(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		secret := c.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "spaces": []string{c.personalSpace()}}).want(t, 201, "").body["secret"].(string)
		bearer := a.newClient("")
		for _, rt := range [][2]string{{"GET", "/api/drop"}, {"POST", "/api/drop"}, {"GET", "/api/drop/events"}, {"PUT", "/api/drop/expiry"}} {
			bearer.do(rt[0], rt[1], map[string]any{}, "Authorization", "Bearer "+secret).want(t, 403, "token_scope")
		}
		a.newClient("").do("GET", "/api/drop", nil).want(t, 401, "")
	})
}

func TestDropTotalHoldsUnderTwentyParallelUploadsNearTheCap(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		root.putSetting("drop.maxBytes", 5000).want(t, 200, "")
		root.putSetting("drop.maxFileBytes", 1000).want(t, 200, "")
		// A cap of 5,000: 4,000 are there, so exactly one of 1,000 more fits.
		for i := 0; i < 4; i++ {
			dropFile(c, fmt.Sprintf("f%d", i), bytes.Repeat([]byte{'a'}, 1000)).want(t, 201, "")
		}
		const n = 20
		codes := make([]int, n)
		errs := make([]string, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := dropFile(c, fmt.Sprintf("p%d", i), bytes.Repeat([]byte{'b'}, 1000))
				codes[i] = r.code
				if s, ok := r.body["error"].(string); ok {
					errs[i] = s
				}
			}()
		}
		wg.Wait()
		ok := 0
		for i, code := range codes {
			switch code {
			case 201:
				ok++
			case 413, 429:
				if errs[i] != "drop_quota_exceeded" && errs[i] != "rate_limited" {
					t.Fatalf("%d %s", code, errs[i])
				}
			default:
				t.Fatalf("%d %s", code, errs[i])
			}
		}
		l := dropList(t, c, "")
		u := l.body["usage"].(map[string]any)
		if u["bytes"].(float64) > 5000 || len(dropFiles(t, a)) != int(u["items"].(float64)) {
			t.Fatalf("the total went over the cap or files are left: %v, %d files", u, len(dropFiles(t, a)))
		}
		if ok != 1 || u["bytes"] != float64(5000) {
			t.Fatalf("%d took the last room: %v", ok, u)
		}
		// With nothing racing, the refusal says what the room is.
		r := dropFile(c, "more", []byte("x")).want(t, 413, "drop_quota_exceeded")
		if r.body["limit"] != float64(5000) || r.body["used"] != float64(5000) {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestDropRefusesAFileOverItsCapBeforeReadingItAndAFullDropArea(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		c := a.addUser("tang", pw, "member")
		root.putSetting("drop.maxFileBytes", 100).want(t, 200, "")
		r := dropFile(c, "big", bytes.Repeat([]byte{'a'}, 101)).want(t, 413, "drop_file_too_large")
		if r.body["limit"] != float64(100) {
			t.Fatalf("%s", r.raw)
		}
		dropFile(c, "just", bytes.Repeat([]byte{'a'}, 100)).want(t, 201, "")
		// A body whose length is not declared is cut at the cap too.
		req := httptest.NewRequest("POST", "/api/drop/files?name=chunked", io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{'a'}, 5000))))
		req.ContentLength = -1
		rr := dropDo(a, c, req)
		if rr.Code != 413 || !strings.Contains(rr.Body.String(), "drop_file_too_large") {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		if got := dropFiles(t, a); len(got) != 1 {
			t.Fatalf("a refused upload left files: %v", got)
		}
		// The number of items is capped, whatever their size.
		uid := mustUserID(t, a, "tang")
		for i := 0; i < store.DropMaxItems-1; i++ {
			it := store.DropItem{ID: store.NewDropID(a.clock.Now().Add(time.Duration(i) * time.Millisecond)), UserID: uid, Kind: "text", Text: "x", Bytes: 1, Created: a.clock.Now()}
			if err := store.AddDropItem(context.Background(), a.st.Q(), it, 1<<30); err != nil {
				t.Fatal(err)
			}
		}
		c.do("POST", "/api/drop", map[string]any{"kind": "text", "text": "last"}).want(t, 409, "drop_full")
		dropFile(c, "more", []byte("x")).want(t, 409, "drop_full")
		if got := dropFiles(t, a); len(got) != 1 {
			t.Fatalf("a refused upload left files: %v", got)
		}
	})
}

// dropDo sends a request that the client's helper would not (a body of unknown length).
func dropDo(a *acc, c *client, req *http.Request) *httptest.ResponseRecorder {
	req.Host = strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://")
	req.RemoteAddr = c.ip + ":4321"
	req.Header.Set("Content-Type", "application/octet-stream")
	for _, ck := range c.cookies {
		req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

func TestDropExpiryIsTheOwnersChoiceAndAPinnedItemOutlivesIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		day := 24 * time.Hour
		keep := dropText(t, c, "pinned")
		c.do("PATCH", "/api/drop/"+keep["id"].(string), map[string]any{"pinned": true}).want(t, 200, "")
		gone := dropFile(c, "gone.txt", []byte("gone")).want(t, 201, "").body
		textGone := dropText(t, c, "gone too")
		// The default is seven days; the sweep leaves a younger item alone.
		a.clock.Advance(6 * day)
		login := func(c *client) {
			c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		}
		login(c)
		if err := a.mgr.SweepDrop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := len(dropIDs(dropList(t, c, ""))); n != 3 {
			t.Fatalf("%d", n)
		}
		a.clock.Advance(2 * day)
		login(c)
		// An expired item is gone from the API at once, before the sweep, and its file is still on the disk.
		l := dropList(t, c, "")
		if got := dropIDs(l); len(got) != 1 || got[0] != keep["id"] {
			t.Fatalf("%v", got)
		}
		c.do("GET", "/api/drop/"+gone["id"].(string)+"/file", nil).want(t, 404, "not_found")
		c.do("PATCH", "/api/drop/"+textGone["id"].(string), map[string]any{"pinned": true}).want(t, 404, "not_found")
		if len(dropFiles(t, a)) != 1 {
			t.Fatalf("%v", dropFiles(t, a))
		}
		if err := a.mgr.SweepDrop(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(dropFiles(t, a)) != 0 {
			t.Fatalf("the sweep left %v", dropFiles(t, a))
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM drop_items`); n != 1 {
			t.Fatalf("%d rows", n)
		}
		// The pinned item stays for as long as it is pinned, whatever the expiry; unpinned, it has a time from then on.
		a.clock.Advance(100 * day)
		login(c)
		a.mgr.SweepDrop(context.Background())
		if n := len(dropIDs(dropList(t, c, ""))); n != 1 {
			t.Fatalf("%d", n)
		}
		un := c.do("PATCH", "/api/drop/"+keep["id"].(string), map[string]any{"pinned": false}).want(t, 200, "").body
		want := a.clock.Now().Add(7 * day).UTC().Format(time.RFC3339)
		if got, _ := un["expires"].(string); !strings.HasPrefix(got, want[:16]) {
			t.Fatalf("%v want %s", un["expires"], want)
		}
	})
}

func TestDropExpiryChoiceAppliesToWhatIsThereAndOnlyTakesTheChoices(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		it := dropText(t, c, "x")
		r := c.do("PUT", "/api/drop/expiry", map[string]any{"days": 1}).want(t, 200, "")
		if r.body["expiryDays"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		l := dropList(t, c, "")
		if l.body["expiryDays"] != float64(1) {
			t.Fatalf("%s", l.raw)
		}
		got := l.body["items"].([]any)[0].(map[string]any)["expires"].(string)
		created := l.body["items"].([]any)[0].(map[string]any)["created"].(string)
		ct, _ := time.Parse(time.RFC3339, created)
		et, _ := time.Parse(time.RFC3339, got)
		if et.Sub(ct) != 24*time.Hour {
			t.Fatalf("%s %s", created, got)
		}
		c.do("PUT", "/api/drop/expiry", map[string]any{"days": 0}).want(t, 200, "")
		if dropList(t, c, "").body["items"].([]any)[0].(map[string]any)["expires"] != nil {
			t.Fatal("never")
		}
		for _, bad := range []any{3, -1, "7", nil, 365} {
			c.do("PUT", "/api/drop/expiry", map[string]any{"days": bad}).want(t, 400, "invalid")
		}
		// A new item takes the choice.
		a.clock.Advance(time.Second)
		c.do("PUT", "/api/drop/expiry", map[string]any{"days": 30}).want(t, 200, "")
		n := dropText(t, c, "y")
		nt, _ := time.Parse(time.RFC3339, n["created"].(string))
		ne, _ := time.Parse(time.RFC3339, n["expires"].(string))
		if ne.Sub(nt) != 30*24*time.Hour {
			t.Fatalf("%v", n)
		}
		_ = it
	})
}

func TestMovingADropItemToTheInboxMakesAPageAndRemovesTheItem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		space := c.personalSpace()
		sp := c.do("GET", "/api/spaces", nil, "X-PetalBook-Tenant", store.DefaultTenantID).want(t, 200, "").body["spaces"].([]any)[0].(map[string]any)
		inbox := sp["inbox"].(string)
		page := func(r result) map[string]any {
			t.Helper()
			if r.body["space"] != space || r.body["removed"] != true {
				t.Fatalf("%s", r.raw)
			}
			return c.do("GET", "/api/spaces/"+space+"/pages/"+r.body["page"].(string), nil).want(t, 200, "").body
		}
		// A text: the body is the text, the first line the title.
		tx := dropText(t, c, "\nBuy tea\nand oat milk")
		p := page(c.do("POST", "/api/drop/"+tx["id"].(string)+"/inbox", nil).want(t, 200, ""))
		if p["folder"] != inbox || !strings.Contains(p["body"].(string), "Buy tea\nand oat milk") || !strings.Contains(fmt.Sprint(p["meta"]), "Buy tea") {
			t.Fatalf("%v", p)
		}
		c.do("GET", "/api/drop/"+tx["id"].(string)+"/file", nil).want(t, 404, "not_found")
		// A link.
		ln := c.do("POST", "/api/drop", map[string]any{"kind": "link", "url": "https://example.org/x", "title": "An example"}).want(t, 201, "").body
		p = page(c.do("POST", "/api/drop/"+ln["id"].(string)+"/inbox", nil).want(t, 200, ""))
		if p["folder"] != inbox || !strings.Contains(p["body"].(string), "[An example](https://example.org/x)") {
			t.Fatalf("%v", p)
		}
		// A file: a page that links it as an attachment of the page.
		fl := dropFile(c, "photo.png", pngBytes).want(t, 201, "").body
		p = page(c.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil).want(t, 200, ""))
		body := p["body"].(string)
		if p["folder"] != inbox || !strings.Contains(body, "![photo.png](/assets/"+p["id"].(string)+"/photo-") {
			t.Fatalf("%s", body)
		}
		path := body[strings.Index(body, "(")+1 : strings.Index(body, ")")]
		att := c.do("GET", "/api/spaces/"+space+"/files"+path, nil)
		if att.code != 200 || att.raw != string(pngBytes) {
			t.Fatalf("%d", att.code)
		}
		// The items are gone, with the file.
		if n := len(dropIDs(dropList(t, c, ""))); n != 0 {
			t.Fatalf("%d items left", n)
		}
		if len(dropFiles(t, a)) != 0 {
			t.Fatalf("%v", dropFiles(t, a))
		}
		// A file the space does not take stays where it is and makes no page.
		root := a.addUser("root2", pw, "member")
		_ = root
	})
}

func TestMovingAFileToTheInboxThatTheSpaceCannotTakeLeavesEverythingAsItWas(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.MaxUpload = 10 }}, func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		root := a.setup("kazuha", pw)
		fl := dropFile(root, "big.bin", bytes.Repeat([]byte{1}, 50)).want(t, 201, "").body
		space := root.personalSpace()
		before := len(root.do("GET", "/api/spaces/"+space+"/pages", nil).want(t, 200, "").body["items"].([]any))
		root.do("POST", "/api/drop/"+fl["id"].(string)+"/inbox", nil).want(t, 413, "file_too_large")
		if after := len(root.do("GET", "/api/spaces/"+space+"/pages", nil).want(t, 200, "").body["items"].([]any)); after != before {
			t.Fatalf("a page was made: %d -> %d", before, after)
		}
		if len(dropIDs(dropList(t, root, ""))) != 1 || len(dropFiles(t, a)) != 1 {
			t.Fatal("the item went")
		}
	})
}

func TestPurgingAnAccountDeletesItsDropItemsAndFiles(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tang := a.addUser("tang", pw, "member")
		keep := a.addUser("keep", pw, "member")
		tangID, keepID := mustUserID(t, a, "tang"), mustUserID(t, a, "keep")
		dropText(t, tang, "from tang")
		tf := dropFile(tang, "t.txt", []byte("tang's")).want(t, 201, "").body["id"].(string)
		tang.do("PUT", "/api/drop/expiry", map[string]any{"days": 30}).want(t, 200, "")
		dropText(t, keep, "from keep")
		kf := dropFile(keep, "k.txt", []byte("keep's")).want(t, 201, "").body["id"].(string)
		item := admin.do("DELETE", "/api/users/"+tangID, map[string]any{}).want(t, 200, "").body["id"].(string)
		// While the person waits in the recycle bin, what they kept is not purged yet (they may come back).
		if n := a.countRows(t, `SELECT COUNT(*) FROM drop_items WHERE user_id = '`+tangID+`'`); n != 2 {
			t.Fatalf("%d", n)
		}
		tok := confirmFor(t, admin, "purge", "items", item)
		admin.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		for _, q := range []string{
			`SELECT COUNT(*) FROM drop_items WHERE user_id = '` + tangID + `'`,
			`SELECT COUNT(*) FROM drop_prefs WHERE user_id = '` + tangID + `'`,
		} {
			if n := a.countRows(t, q); n != 0 {
				t.Errorf("%d: %s", n, q)
			}
		}
		if _, err := os.Stat(filepath.Join(a.dir, "drop", tf)); !os.IsNotExist(err) {
			t.Errorf("the file stayed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(a.dir, "drop", kf)); err != nil {
			t.Errorf("another person's file: %v", err)
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM drop_items WHERE user_id = '`+keepID+`'`); n != 2 {
			t.Fatalf("another person's items: %d", n)
		}
	})
}

func TestTheDailyCleanupDeletesFilesNoItemNames(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		kept := dropFile(c, "k.txt", []byte("kept")).want(t, 201, "").body["id"].(string)
		dir := filepath.Join(a.dir, "drop")
		stray, young, tmp := filepath.Join(dir, "0123456789abcdef01"), filepath.Join(dir, "0123456789abcdef02"), filepath.Join(dir, ".up-123")
		for _, f := range []string{stray, young, tmp} {
			if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		old := a.clock.Now().Add(-3 * time.Hour) // the fixture's clock is behind the real one: a file written now is young
		for _, f := range []string{stray, tmp, filepath.Join(dir, kept)} {
			os.Chtimes(f, old, old)
		}
		if err := a.mgr.SweepDrop(context.Background()); err != nil {
			t.Fatal(err)
		}
		exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
		if exists(stray) || exists(tmp) || !exists(young) || !exists(filepath.Join(dir, kept)) {
			t.Fatalf("%v", dropFiles(t, a))
		}
	})
}

func TestDropLiveStreamTellsTheOwnersOtherDevicesWhatChangedAndNothingMore(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		phone := a.setup("kazuha", pw)
		laptop := a.newClient("")
		laptop.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}).want(t, 200, "")
		other := a.addUser("tang", pw, "member")
		srv := httptest.NewServer(a.h)
		defer srv.Close()
		open := func(c *client) (*bufio.Reader, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/drop/events", nil)
			req.Host = strings.TrimPrefix(strings.TrimPrefix(a.public, "https://"), "http://")
			for _, ck := range c.cookies {
				req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("%d %s %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
			}
			return bufio.NewReader(resp.Body), func() { cancel(); resp.Body.Close() }
		}
		mine, closeMine := open(laptop)
		defer closeMine()
		theirs, closeTheirs := open(other)
		defer closeTheirs()
		// The stream says it is there (a retry hint and a first comment), so that a client knows it is connected.
		waitFor := func(r *bufio.Reader, want string) string {
			t.Helper()
			done := make(chan string, 1)
			go func() {
				var ev, data string
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						done <- "ERR " + err.Error()
						return
					}
					line = strings.TrimRight(line, "\r\n")
					switch {
					case strings.HasPrefix(line, "event: "):
						ev = strings.TrimPrefix(line, "event: ")
					case strings.HasPrefix(line, "data: "):
						data = strings.TrimPrefix(line, "data: ")
					case line == "" && ev != "":
						if ev == want {
							done <- data
							return
						}
						ev, data = "", ""
					}
				}
			}()
			select {
			case d := <-done:
				return d
			case <-time.After(5 * time.Second):
				t.Fatalf("no %s event", want)
			}
			return ""
		}
		it := dropText(t, phone, "from the phone")
		var ev map[string]any
		if err := json.Unmarshal([]byte(waitFor(mine, "added")), &ev); err != nil || ev["id"] != it["id"] || ev["kind"] != "text" || len(ev) != 2 {
			t.Fatalf("%v %v", ev, err)
		}
		phone.do("PATCH", "/api/drop/"+it["id"].(string), map[string]any{"pinned": true}).want(t, 200, "")
		if err := json.Unmarshal([]byte(waitFor(mine, "changed")), &ev); err != nil || ev["id"] != it["id"] {
			t.Fatalf("%v %v", ev, err)
		}
		phone.do("DELETE", "/api/drop/"+it["id"].(string), nil).want(t, 204, "")
		if err := json.Unmarshal([]byte(waitFor(mine, "removed")), &ev); err != nil || ev["id"] != it["id"] {
			t.Fatalf("%v %v", ev, err)
		}
		// The other person's stream heard none of it: their own change is the first thing it says.
		o := dropText(t, other, "theirs")
		if err := json.Unmarshal([]byte(waitFor(theirs, "added")), &ev); err != nil || ev["id"] != o["id"] {
			t.Fatalf("%v %v", ev, err)
		}
	})
}

func TestDropRoomIsNotTheUsageOfSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		before := c.do("GET", "/api/account/usage", nil).want(t, 200, "").raw
		dropFile(c, "x.bin", bytes.Repeat([]byte{1}, 5000)).want(t, 201, "")
		if after := c.do("GET", "/api/account/usage", nil).want(t, 200, "").raw; after != before {
			t.Fatalf("the usage of spaces changed:\n%s\n%s", before, after)
		}
	})
}
