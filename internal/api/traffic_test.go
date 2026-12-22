package api_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Traffic of public sites (Core's docs/api.md): what is counted, who sees it,
// and the time a large file is given.

const appHost = "notes.example.test"

// readM is read with another method.
func (a *acc) readM(method, host, path, ip string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	req.RemoteAddr = ip + ":5555"
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

// sentBy is today's counters of a space, after writing them.
func (a *acc) sentBy(t *testing.T, sid string) store.Traffic {
	t.Helper()
	if err := a.h.FlushTraffic(context.Background()); err != nil {
		t.Fatal(err)
	}
	var v store.Traffic
	err := a.st.Q().QueryRow(context.Background(), `SELECT COALESCE(CAST(SUM(sent) AS BIGINT), 0), COALESCE(CAST(SUM(pictures) AS BIGINT), 0),
		COALESCE(CAST(SUM(downloads) AS BIGINT), 0) FROM publish_traffic WHERE space_id = ?`, sid).Scan(&v.Sent, &v.Pictures, &v.Downloads)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// trafficSite makes a public site of a team with a page that has a picture and a
// report, and returns their public paths under /p/{slug}/.
func trafficSite(t *testing.T, a *acc, owner *client, sid, slug, picData, docData string) (pic, doc string) {
	t.Helper()
	goPublic(t, owner, sid, slug, nil)
	id := mkPage(t, owner, sid, "Welcome", "text", nil)
	up := func(name, content string) string {
		r := owner.do("POST", "/api/spaces/"+sid+"/pages/"+id+"/assets?name="+name, content, "Content-Type", "application/octet-stream").want(t, 201, "")
		return r.body["path"].(string)
	}
	p, d := up("pic.png", picData), up("report.docx", docData)
	rev := owner.do("GET", "/api/spaces/"+sid+"/pages/"+id, nil).body["rev"]
	owner.do("PUT", "/api/spaces/"+sid+"/pages/"+id, map[string]any{"meta": map[string]any{"title": "Welcome"}, "body": "![p](" + p + ")\n\n[r](" + d + ")", "baseRev": rev}).want(t, 200, "")
	publishPage(t, a, owner, sid, id, "")
	return "assets/" + strings.TrimPrefix(p, "/assets/"), "assets/" + strings.TrimPrefix(d, "/assets/")
}

func TestWhatAPublicSiteSendsIsCounted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		picData, docData := strings.Repeat("P", 1000), strings.Repeat("D", 3000)
		pic, doc := trafficSite(t, a, tm.owner, tm.sid, "handbook", picData, docData)
		var want store.Traffic
		check := func(what string) {
			t.Helper()
			if got := a.sentBy(t, tm.sid); got != want {
				t.Fatalf("%s: %+v, want %+v", what, got, want)
			}
		}
		check("before a reader")

		page := a.page("/p/handbook/welcome")
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM publish_traffic`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a request wrote a row: %d %v", n, err)
		}
		want.Sent += int64(page.Body.Len())
		check("a page")
		want.Sent += int64(a.page("/p/handbook/").Body.Len())
		check("the list")
		a.page("/p/handbook/" + pic)
		want.Sent, want.Pictures = want.Sent+1000, 1000
		check("a picture")
		res := a.page("/p/handbook/" + doc)
		want.Sent, want.Downloads = want.Sent+3000, 3000
		check("a download")

		if r := a.read(appHost, "/p/handbook/"+doc, "203.0.113.9", "Range", "bytes=100-199"); r.Code != 206 {
			t.Fatal(r.Code)
		}
		want.Sent, want.Downloads = want.Sent+100, want.Downloads+100
		check("a range")
		if r := a.read(appHost, "/p/handbook/"+doc, "203.0.113.9", "If-None-Match", res.Header().Get("ETag")); r.Code != 304 {
			t.Fatal(r.Code)
		}
		if r := a.read(appHost, "/p/handbook/welcome", "203.0.113.9", "If-None-Match", page.Header().Get("ETag")); r.Code != 304 {
			t.Fatal(r.Code)
		}
		check("304")
		for _, p := range []string{"welcome", pic, doc} {
			if r := a.readM("HEAD", appHost, "/p/handbook/"+p, "203.0.113.9"); r.Code != 200 {
				t.Fatal(r.Code)
			}
		}
		check("HEAD")
		// A range that is not there answers words, which are no attachment.
		bad := a.read(appHost, "/p/handbook/"+doc, "203.0.113.9", "Range", "bytes=99999-")
		if bad.Code != 416 {
			t.Fatal(bad.Code)
		}
		want.Sent += int64(bad.Body.Len())
		check("416")
		// What a site that does not serve answers counts for none.
		a.page("/p/never-was/x")
		check("another name")

		// The theme's files count for the site that the Referer names, in sent only.
		static := func(referer ...string) int64 {
			var h []string
			if len(referer) > 0 {
				h = []string{"Referer", referer[0]}
			}
			r := a.read(appHost, "/p/_static/katex.js", "203.0.113.9", h...)
			if r.Code != 200 || r.Body.Len() == 0 {
				t.Fatal(r.Code)
			}
			return int64(r.Body.Len())
		}
		size := static()
		static("https://elsewhere.example/p/handbook/welcome")
		static("https://" + appHost + "/p/never-was/welcome")
		static("https://" + appHost + "/handbook/welcome") // not a public page of this host
		static("https://" + appHost + "/p/_static/katex.css")
		static("https://" + appHost + "/")
		static("::not an address")
		check("themes of nobody")
		static("https://" + appHost + "/p/handbook/welcome")
		static("https://" + appHost + "/p/hand%62ook/")
		static("https://" + strings.ToUpper(appHost) + "/p/handbook")
		want.Sent += 3 * size
		check("themes of the site")

		// What was not yet written when the server stops is written then.
		want.Sent += int64(a.page("/p/handbook/welcome").Body.Len())
		a.restart(t)
		var got int64
		if err := a.st.Q().QueryRow(context.Background(), `SELECT sent FROM publish_traffic WHERE space_id = ?`, tm.sid).Scan(&got); err != nil || got != want.Sent {
			t.Fatalf("after a stop: %d %v, want %d", got, err, want.Sent)
		}
	})
}

func TestTheThemeOnThePublishHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishURL = "https://" + pubHost }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		publishPage(t, a, tm.owner, tm.sid, mkPage(t, tm.owner, tm.sid, "Welcome", "x", nil), "")
		r := a.read(pubHost, "/_static/katex.js", "203.0.113.9", "Referer", "https://"+pubHost+"/handbook/welcome")
		a.read(pubHost, "/_static/katex.js", "203.0.113.9", "Referer", "https://"+appHost+"/p/handbook/welcome")
		if got := a.sentBy(t, tm.sid); got != (store.Traffic{Sent: int64(r.Body.Len())}) || got.Sent == 0 {
			t.Fatalf("%+v", got)
		}
	})
}

// nowhere is a reader that keeps nothing.
type nowhere struct{ h http.Header }

func (w nowhere) Header() http.Header         { return w.h }
func (w nowhere) WriteHeader(int)             {}
func (w nowhere) Write(p []byte) (int, error) { return len(p), nil }

// The allowance is an address's: the addresses of one IPv6 network share it, another has its own.
func TestTheAllowanceIsOfTheReadersAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		const size, allowance = 8 << 20, 200 << 20
		_, doc := trafficSite(t, a, tm.owner, tm.sid, "handbook", "P", strings.Repeat("D", size))
		read := func(ip string) {
			r := httptest.NewRequest("GET", "/p/handbook/"+doc, nil)
			r.Host, r.RemoteAddr = appHost, "["+ip+"]:5555"
			a.h.ServeHTTP(nowhere{http.Header{}}, r)
		}
		for range allowance / size {
			read("2001:db8:1:1::1")
		}
		read("2001:db8:1:1::2")
		want := store.Traffic{Sent: allowance + size, Downloads: allowance}
		if got := a.sentBy(t, tm.sid); got != want {
			t.Fatalf("one network: %+v, want %+v", got, want)
		}
		read("2001:db8:1:2::1")
		want.Sent, want.Downloads = want.Sent+size, want.Downloads+size
		if got := a.sentBy(t, tm.sid); got != want {
			t.Fatalf("another: %+v, want %+v", got, want)
		}
	})
}

// The list, its order, who sees which sites, and spaces that are deleted.
func TestTheAdministratorsListOfSitesByTraffic(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		mk := func(c *client, name string) string {
			return c.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
		}
		a2, a3 := mk(f.admA, "A2"), mk(f.admA, "A3")
		goPublic(t, f.admA, f.spaceA, "alpha", nil)
		day := func(ago int) string { return store.UsageDay(a.clock.Now().AddDate(0, 0, -ago)) }
		add := func(sid string, ago int, sent int64) {
			t.Helper()
			if err := store.AddPublishTraffic(ctx, a.st.Q(), day(ago), sid, store.Traffic{Sent: sent, Pictures: sent / 2, Downloads: sent / 4}); err != nil {
				t.Fatal(err)
			}
		}
		add(f.spaceA, 0, 100)
		add(f.spaceA, 1, 100) // today 100, 30 days 200
		add(a2, 0, 100)
		add(a2, 29, 500) // today 100, 30 days 600
		add(a3, 2, 9000) // today 0, 30 days 9000
		add(a3, 30, 1)   // outside the 30 days
		add(f.spaceB, 0, 50)
		add("0000000ZZZ", 0, 99999) // a space there is no more

		list := func(c *client, query string) (ids []string, items []map[string]any, more bool) {
			t.Helper()
			r := c.do("GET", "/api/admin/publishing/traffic"+query, nil).want(t, 200, "")
			if r.body["day"] != day(0) {
				t.Fatal(r.raw)
			}
			for _, it := range r.body["sites"].([]any) {
				m := it.(map[string]any)
				items = append(items, m)
				ids = append(ids, m["space"].(string))
			}
			return ids, items, r.body["more"].(bool)
		}
		same := func(got []string, want ...string) {
			t.Helper()
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
		ids, items, more := list(f.root, "")
		same(ids, a2, f.spaceA, f.spaceB, a3)
		if more {
			t.Error("more")
		}
		first := items[1]
		if first["name"] != "Space A" || first["tenant"] != f.tenA || first["slug"] != "alpha" || first["url"] != "https://"+appHost+"/p/alpha/" || first["down"] != false {
			t.Fatalf("%v", first)
		}
		if d := first["days30"].(map[string]any); d["sent"] != 200.0 || d["pictures"] != 100.0 || d["downloads"] != 50.0 {
			t.Fatalf("%v", d)
		}
		if d := first["today"].(map[string]any); d["sent"] != 100.0 {
			t.Fatalf("%v", d)
		}
		if items[0]["slug"] != "" || items[0]["url"] != "" {
			t.Fatalf("%v", items[0])
		}
		ids, _, _ = list(f.root, "?sort=today")
		same(ids, a2, f.spaceA, f.spaceB, a3)
		ids, _, _ = list(f.root, "?sort=days30")
		same(ids, a3, a2, f.spaceA, f.spaceB)
		ids, _, more = list(f.root, "?sort=days30&limit=2")
		same(ids, a3, a2)
		if !more {
			t.Error("no more")
		}
		if _, _, more = list(f.root, "?limit=4"); more {
			t.Error("more at exactly the limit")
		}
		// Ties in both fall to the id.
		tie := []string{f.spaceB, mk(f.admB, "B2")}
		add(tie[1], 0, 50)
		if tie[1] < tie[0] {
			tie[0], tie[1] = tie[1], tie[0]
		}
		ids, _, _ = list(f.admB, "")
		same(ids, tie...)

		// An organisation's administrator sees their own sites; one who may not, none.
		ids, _, _ = list(f.admA, "?sort=days30")
		same(ids, a3, a2, f.spaceA)
		f.memA.do("GET", "/api/admin/publishing/traffic", nil).want(t, 403, "forbidden")
		f.admA.do("GET", "/api/admin/publishing/traffic?tenant="+f.tenB, nil).want(t, 404, "not_found")
		ids, _, _ = list(f.root, "?tenant="+f.tenB)
		same(ids, tie...)
		for _, q := range []string{"sort=sent", "limit=0", "limit=201", "limit=x", "limit=-1"} {
			f.root.do("GET", "/api/admin/publishing/traffic?"+q, nil).want(t, 400, "invalid")
		}
		list(f.root, "?limit=200")

		// Taken down: marked, with whose takedown it is.
		f.root.do("POST", "/api/admin/spaces/"+f.spaceA+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		f.admA.do("POST", "/api/admin/spaces/"+a3+"/publishing/takedown", map[string]any{"reason": "ours"}).want(t, 204, "")
		_, items, _ = list(f.admA, "")
		if items[1]["down"] != true || items[1]["slug"] != "alpha" || items[1]["downBy"] != "site" {
			t.Fatalf("the site's takedown: %v", items[1])
		}
		if items[2]["down"] != true || items[2]["downBy"] != "organisation" {
			t.Fatalf("the organisation's takedown: %v", items[2])
		}
		if by, has := items[0]["downBy"]; items[0]["down"] != false || !has || by != nil {
			t.Fatalf("not down: %v", items[0])
		}

		// In the recycle bin it is left out; restored, it has its days again.
		_, items, _ = list(f.admA, "")
		before := fmt.Sprint(items[1]["today"], items[1]["days30"])
		item := f.root.do("DELETE", "/api/admin/spaces/"+f.spaceA, nil).want(t, 200, "").body["id"].(string)
		ids, _, _ = list(f.admA, "")
		same(ids, a2, a3)
		f.root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		ids, items, _ = list(f.admA, "")
		same(ids, a2, f.spaceA, a3)
		if after := fmt.Sprint(items[1]["today"], items[1]["days30"]); after != before {
			t.Fatalf("restored with %s, was %s", after, before)
		}
		// In another organisation, its days go with it.
		move := func(to string) {
			if _, err := a.st.Q().Exec(ctx, `UPDATE spaces SET tenant_id = ? WHERE id = ?`, to, f.spaceA); err != nil {
				t.Fatal(err)
			}
		}
		move(f.tenB)
		ids, _, _ = list(f.admA, "")
		same(ids, a2, a3)
		ids, _, _ = list(f.admB, "")
		same(ids, append([]string{f.spaceA}, tie...)...)
		move(f.tenA)
		// Deleted for good, it is left out.
		item = f.root.do("DELETE", "/api/admin/spaces/"+a2, nil).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, f.root, "purge", "items", item)
		f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		ids, _, _ = list(f.admA, "")
		same(ids, f.spaceA, a3)
	})
}

// sendWriter is a connection as net/http's: it takes deadlines and copies by itself.
type sendWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	src       io.Reader
}

func (w *sendWriter) SetWriteDeadline(t time.Time) error {
	w.deadlines = append(w.deadlines, t)
	return nil
}

func (w *sendWriter) ReadFrom(r io.Reader) (int64, error) {
	w.src = r
	// The bytes are not kept: the files of this test are large.
	return io.Copy(io.Discard, r)
}

// renewed checks that a file of 64 MB was sent in chunks, each with about three minutes.
func (w *sendWriter) renewed(t *testing.T, before time.Time) {
	t.Helper()
	if len(w.deadlines) < 16 {
		t.Fatalf("%d deadlines", len(w.deadlines))
	}
	for _, d := range w.deadlines {
		if d.Before(before.Add(3*time.Minute)) || d.After(time.Now().Add(4*time.Minute)) {
			t.Fatalf("a deadline %v ahead", d.Sub(before))
		}
	}
}

func TestALargePublicFileIsSentAtTheReadersPace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		pic, _ := trafficSite(t, a, tm.owner, tm.sid, "handbook", "PNG", "DOC")
		const big = 64 << 20
		// The stored files are made large where they are, without their bytes.
		enlarged := 0
		err := filepath.WalkDir(a.dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if n := filepath.Base(p); n == filepath.Base(pic) || (n == "index.html" && strings.Contains(p, "published")) {
				enlarged++
				return os.Truncate(p, big)
			}
			return nil
		})
		if err != nil || enlarged < 2 {
			t.Fatal(enlarged, err)
		}
		for _, p := range []string{"/p/handbook/", "/p/handbook/" + pic} {
			w := &sendWriter{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequest("GET", p, nil)
			req.Host = appHost
			before := time.Now()
			a.h.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Fatalf("%s: %d", p, w.Code)
			}
			w.renewed(t, before)
			// Nothing between the file and the connection that would hide it from
			// sendfile: the file itself, or the file behind a limit.
			src := w.src
			if lr, ok := src.(*io.LimitedReader); ok {
				src = lr.R
			}
			if _, ok := src.(syscall.Conn); !ok {
				t.Fatalf("%s: the connection was handed %T", p, w.src)
			}
		}
		if got := a.sentBy(t, tm.sid); got.Sent < 2*big || got.Pictures != 64<<20 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestAnAdministratorsDownloadOfAnExportHasTheTimeItNeeds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.ExportCaps = spaces.ExportCaps{ActivePerPerson: 2} }}, func(t *testing.T, a *acc) {
		f := newMyExFx(t, a)
		id := jobOfExport(f.root.do("POST", "/api/admin/exports", map[string]any{"spaces": []string{f.spaceA}}).want(t, 202, ""))
		if done := waitExport(t, f.root, id); done["state"] != "ready" {
			t.Fatalf("%v", done)
		}
		const big = 64 << 20
		enlarged := 0
		if err := filepath.WalkDir(a.dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".zip") && strings.Contains(p, id) {
				enlarged++
				return os.Truncate(p, big)
			}
			return err
		}); err != nil || enlarged != 1 {
			t.Fatal(enlarged, err)
		}
		w := &sendWriter{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest("GET", "/api/admin/exports/"+id+"/download", nil)
		req.Host = appHost
		req.RemoteAddr = f.root.ip + ":1"
		for _, ck := range f.root.cookies {
			req.AddCookie(&http.Cookie{Name: ck.Name, Value: ck.Value})
		}
		before := time.Now()
		a.h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		w.renewed(t, before)
	})
}
