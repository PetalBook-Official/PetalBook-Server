package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
		COALESCE(CAST(SUM(downloads) AS BIGINT), 0), COALESCE(CAST(SUM(views) AS BIGINT), 0) FROM publish_traffic WHERE space_id = ?`, sid).Scan(&v.Sent, &v.Pictures, &v.Downloads, &v.Views)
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
		a.setSetting(t, "attachments.types", []string{"*"})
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
		want.Sent, want.Views = want.Sent+int64(page.Body.Len()), 1
		check("a page")
		want.Sent, want.Views = want.Sent+int64(a.page("/p/handbook/").Body.Len()), 2
		check("the site's first page")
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
		want.Views++ // the page's 304 is a view with no bytes; the attachment's is none
		check("304")
		first := a.page("/p/handbook")
		want.Sent, want.Views = want.Sent+int64(first.Body.Len()), want.Views+1
		check("without the slash")
		if r := a.read(appHost, "/p/handbook/", "203.0.113.9", "If-None-Match", first.Header().Get("ETag")); r.Code != 304 {
			t.Fatal(r.Code)
		}
		want.Views++
		check("304 of the first page")
		// The sitemap and what is not there are no views.
		want.Sent += int64(a.page("/p/handbook/sitemap.xml").Body.Len())
		want.Sent += int64(a.page("/p/handbook/no-such-page").Body.Len())
		check("sitemap and 404")
		for _, p := range []string{"", "welcome", pic, doc} {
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
		want.Views++
		a.restart(t)
		var got, views int64
		if err := a.st.Q().QueryRow(context.Background(), `SELECT sent, views FROM publish_traffic WHERE space_id = ?`, tm.sid).Scan(&got, &views); err != nil || got != want.Sent || views != want.Views {
			t.Fatalf("after a stop: %d %d %v, want %+v", got, views, err, want)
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
		a.setSetting(t, "attachments.types", []string{"*"})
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

// trafficFx is two organisations' spaces and a way to give them days of traffic.
type trafficFx struct {
	*tenFx
	t *testing.T
}

func (f trafficFx) day(ago int) string { return store.UsageDay(f.a.clock.Now().AddDate(0, 0, -ago)) }

func (f trafficFx) add(sid string, ago int, v store.Traffic) {
	f.t.Helper()
	if err := store.AddPublishTraffic(context.Background(), f.a.st.Q(), f.day(ago), sid, v); err != nil {
		f.t.Fatal(err)
	}
}

func (f trafficFx) space(c *client, name string) string {
	f.t.Helper()
	return c.do("POST", "/api/spaces", map[string]any{"name": name}).want(f.t, 201, "").body["id"].(string)
}

type trafficNums struct{ Sent, Pictures, Downloads, Views int64 }

type trafficItem struct {
	Space, Name, Tenant, Slug, URL string
	Icon                           map[string]any
	Down                           bool
	DownBy                         *string
	Now                            trafficNums
	Before                         *trafficNums
	Days                           []int64
}

type trafficDayN struct {
	Day string
	trafficNums
}

type trafficList struct {
	Day, Period string
	Total       struct {
		Now    trafficNums
		Before *trafficNums
		Sites  int64
	}
	Series []trafficDayN
	Sites  []trafficItem
	Count  int64
	Next   *string
}

func (f trafficFx) list(c *client, query string) trafficList {
	f.t.Helper()
	r := c.do("GET", "/api/admin/publishing/traffic"+query, nil).want(f.t, 200, "")
	var l trafficList
	if err := json.Unmarshal([]byte(r.raw), &l); err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (l trafficList) ids() string {
	var out []string
	for _, s := range l.Sites {
		out = append(out, s.Space)
	}
	return strings.Join(out, ",")
}

func (f trafficFx) order(c *client, query string, want ...string) trafficList {
	f.t.Helper()
	l := f.list(c, query)
	if l.ids() != strings.Join(want, ",") {
		f.t.Fatalf("%s: got %s, want %s", query, l.ids(), strings.Join(want, ","))
	}
	return l
}

func eachTraffic(t *testing.T, fn func(t *testing.T, f trafficFx)) {
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		fn(t, trafficFx{newTenFx(t, a), t})
	})
}

// The numbers of each period, the days, the series and totals, and the orders.
func TestTheAdministratorsListOfSitesByTraffic(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		b := f.space(f.admA, "beta")
		c := f.space(f.admA, "Alpha")
		a := f.spaceA // "Space A"
		f.add(a, 0, store.Traffic{Sent: 100, Pictures: 50, Downloads: 25, Views: 1})
		f.add(a, 1, store.Traffic{Sent: 40, Views: 2})
		f.add(a, 7, store.Traffic{Sent: 1000})
		f.add(b, 0, store.Traffic{Sent: 100, Pictures: 1, Downloads: 90, Views: 5})
		f.add(b, 29, store.Traffic{Sent: 5000, Views: 1})
		f.add(c, 0, store.Traffic{Views: 9}) // opened, nothing sent
		f.add(c, 30, store.Traffic{Sent: 1}) // outside the 30 days
		old := f.space(f.admA, "old")
		f.add(old, 30, store.Traffic{Sent: 7})                       // not in the last 30 days at all
		f.add("0000000ZZZ", 0, store.Traffic{Sent: 99999, Views: 9}) // a space there is no more

		l := f.order(f.admA, "", b, a, c) // by sent, ties by the 30 days
		if l.Day != f.day(0) || l.Period != "today" || l.Count != 3 || l.Next != nil || l.Total.Sites != 3 {
			t.Fatalf("%+v", l)
		}
		if l.Total.Now != (trafficNums{200, 51, 115, 15}) || *l.Total.Before != (trafficNums{40, 0, 0, 2}) {
			t.Fatalf("totals %+v %+v", l.Total.Now, l.Total.Before)
		}
		x := l.Sites[1]
		if x.Name != "Space A" || x.Tenant != f.tenA || x.Now != (trafficNums{100, 50, 25, 1}) || *x.Before != (trafficNums{40, 0, 0, 2}) ||
			x.Slug != "" || x.URL != "" || x.Down || x.DownBy != nil || x.Icon != nil {
			t.Fatalf("%+v", x)
		}
		if len(x.Days) != 30 || x.Days[29] != 100 || x.Days[28] != 40 || x.Days[22] != 1000 || x.Days[0] != 0 {
			t.Fatalf("days %v", x.Days)
		}
		if len(l.Series) != 30 || l.Series[0].Day != f.day(29) || l.Series[29].Day != f.day(0) {
			t.Fatalf("series %v", l.Series)
		}
		if l.Series[0].trafficNums != (trafficNums{5000, 0, 0, 1}) || l.Series[1].trafficNums != (trafficNums{}) || l.Series[29].trafficNums != l.Total.Now {
			t.Fatalf("series %v", l.Series)
		}

		l = f.order(f.admA, "?period=days7", a, b, c)
		if l.Period != "days7" || l.Total.Now != (trafficNums{240, 51, 115, 17}) || *l.Total.Before != (trafficNums{1000, 0, 0, 0}) || l.Sites[0].Now.Sent != 140 || l.Sites[0].Before.Sent != 1000 {
			t.Fatalf("%+v %+v", l.Total, l.Sites[0])
		}
		r := f.admA.do("GET", "/api/admin/publishing/traffic?period=days30", nil).want(t, 200, "")
		if !strings.Contains(r.raw, `"before":null`) {
			t.Fatal(r.raw)
		}
		l = f.order(f.admA, "?period=days30", b, a, c)
		if l.Total.Before != nil || l.Sites[0].Before != nil || l.Total.Now != (trafficNums{6240, 51, 115, 18}) || l.Sites[0].Now.Sent != 5100 {
			t.Fatalf("%+v %+v", l.Total, l.Sites[0])
		}

		f.order(f.admA, "?sort=sent&order=asc", c, b, a)
		f.order(f.admA, "?sort=views", c, b, a)
		f.order(f.admA, "?sort=views&order=asc", a, b, c)
		f.order(f.admA, "?sort=pictures", a, b, c)
		f.order(f.admA, "?sort=downloads", b, a, c)
		f.order(f.admA, "?sort=name", c, b, a)
		f.order(f.admA, "?sort=name&order=desc", a, b, c)

		for _, q := range []string{"sort=today", "sort=days30", "order=up", "period=days14", "state=on", "limit=0", "limit=201", "limit=x", "cursor=x"} {
			f.root.do("GET", "/api/admin/publishing/traffic?"+q, nil).want(t, 400, "invalid")
		}
		f.list(f.root, "?limit=200")
	})
}

// Each organisation's administrator sees their own sites, in the totals and the
// series too; a space in the recycle bin or gone is left out of them all.
func TestTheScopeOfTheTrafficOfSites(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		a2 := f.space(f.admA, "A2")
		f.add(f.spaceA, 0, store.Traffic{Sent: 100, Views: 1})
		f.add(a2, 1, store.Traffic{Sent: 10})
		f.add(f.spaceB, 0, store.Traffic{Sent: 7, Views: 3})
		personal := f.memA.personalSpace()
		f.add(personal, 0, store.Traffic{Sent: 3})

		l := f.order(f.admA, "", f.spaceA, a2)
		if l.Total.Now.Sent != 100 || l.Total.Before.Sent != 10 || l.Total.Sites != 1 || l.Series[29].Sent != 100 {
			t.Fatalf("A: %+v", l.Total)
		}
		l = f.order(f.admB, "", f.spaceB)
		if l.Total.Now != (trafficNums{Sent: 7, Views: 3}) || l.Total.Sites != 1 || l.Series[28].Sent != 0 {
			t.Fatalf("B: %+v", l.Total)
		}
		if l = f.list(f.root, ""); l.Total.Now.Sent != 110 || l.Total.Sites != 3 || l.Count != 4 {
			t.Fatalf("site: %+v", l.Total)
		}
		if l = f.order(f.root, "?tenant="+f.tenB, f.spaceB); l.Total.Now.Sent != 7 {
			t.Fatalf("%+v", l.Total)
		}
		f.memA.do("GET", "/api/admin/publishing/traffic", nil).want(t, 403, "forbidden")
		f.memA.do("GET", "/api/admin/publishing/traffic/"+f.spaceA, nil).want(t, 403, "forbidden")
		f.admA.do("GET", "/api/admin/publishing/traffic?tenant="+f.tenB, nil).want(t, 404, "not_found")
		for _, id := range []string{f.spaceB, personal, "0000000ZZZ"} {
			f.admA.do("GET", "/api/admin/publishing/traffic/"+id, nil).want(t, 404, "not_found")
		}
		f.root.do("GET", "/api/admin/publishing/traffic/"+personal, nil).want(t, 200, "")

		// In the recycle bin it is left out; restored, it has its days again.
		whole := func() string { return f.admA.do("GET", "/api/admin/publishing/traffic", nil).want(t, 200, "").raw }
		before := whole()
		item := f.root.do("DELETE", "/api/admin/spaces/"+f.spaceA, nil).want(t, 200, "").body["id"].(string)
		l = f.order(f.admA, "", a2)
		if l.Total.Now != (trafficNums{}) || l.Total.Sites != 0 || l.Series[29].Sent != 0 || l.Count != 1 {
			t.Fatalf("binned: %+v", l)
		}
		f.admA.do("GET", "/api/admin/publishing/traffic/"+f.spaceA, nil).want(t, 404, "not_found")
		f.root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		if after := whole(); after != before {
			t.Fatalf("restored with %s, was %s", after, before)
		}
		// In another organisation, its days go with it.
		if _, err := f.a.st.Q().Exec(context.Background(), `UPDATE spaces SET tenant_id = ? WHERE id = ?`, f.tenB, f.spaceA); err != nil {
			t.Fatal(err)
		}
		f.order(f.admA, "", a2)
		f.order(f.admB, "", f.spaceA, f.spaceB)
		if _, err := f.a.st.Q().Exec(context.Background(), `UPDATE spaces SET tenant_id = ? WHERE id = ?`, f.tenA, f.spaceA); err != nil {
			t.Fatal(err)
		}
		// Deleted for good, it is left out.
		item = f.root.do("DELETE", "/api/admin/spaces/"+a2, nil).want(t, 200, "").body["id"].(string)
		tok := confirmFor(t, f.root, "purge", "items", item)
		f.root.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, f.a)
		if l = f.order(f.admA, "", f.spaceA); l.Total.Before.Sent != 0 {
			t.Fatalf("purged: %+v", l.Total)
		}
	})
}

// q and state, the icon and the public name; totals are not filtered.
func TestSearchingAndFilteringTheTrafficOfSites(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		up, down, plain := f.spaceA, f.space(f.admA, "100% Straße"), f.space(f.admA, "1000 a_b")
		ours := f.space(f.admA, "axb")
		goPublic(t, f.admA, up, "alpha-site", nil)
		for i, id := range []string{up, down, plain, ours} {
			f.add(id, 0, store.Traffic{Sent: int64(100 - i)})
		}
		f.root.do("POST", "/api/admin/spaces/"+down+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		f.admA.do("POST", "/api/admin/spaces/"+ours+"/publishing/takedown", map[string]any{"reason": "ours"}).want(t, 204, "")
		f.admA.do("PUT", "/api/spaces/"+up+"/icon", map[string]any{"icon": "book-open", "color": "red"}).want(t, 200, "")

		all := f.order(f.admA, "", up, down, plain, ours)
		x := all.Sites[0]
		if x.Slug != "alpha-site" || x.URL != "https://"+appHost+"/p/alpha-site/" || x.Down || fmt.Sprint(x.Icon) != "map[color:red icon:book-open]" {
			t.Fatalf("%+v", x)
		}
		if d := all.Sites[1]; !d.Down || d.DownBy == nil || *d.DownBy != "site" {
			t.Fatalf("%+v", d)
		}
		if d := all.Sites[3]; !d.Down || d.DownBy == nil || *d.DownBy != "organisation" {
			t.Fatalf("%+v", d)
		}
		for q, want := range map[string][]string{
			"q=" + url.QueryEscape("STRASSE"): {down},
			"q=" + url.QueryEscape("0%"):      {down},
			"q=" + url.QueryEscape("a_b"):     {plain},
			"q=LPHA-S":                        {up},
			"q=%5C":                           {},
			"state=up":                        {up},
			"state=down":                      {down, ours},
			"state=none":                      {plain},
			"state=down&q=axb":                {ours},
		} {
			l := f.order(f.admA, "?"+q, want...)
			if l.Count != int64(len(want)) || l.Total.Now != all.Total.Now || l.Total.Sites != 4 || fmt.Sprint(l.Series) != fmt.Sprint(all.Series) {
				t.Fatalf("%s: %+v", q, l)
			}
		}
	})
}

// Pages by cursor, through every order, with ties; numbers that change between
// pages do not break the walk.
func TestTheCursorOfTheTrafficOfSites(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		ids := []string{f.spaceA, f.space(f.admA, "b:1"), f.space(f.admA, "b:1"), f.space(f.admA, "c"), f.space(f.admA, "d")}
		for i, id := range ids {
			// The first three tie in today's numbers; the last of them has more in the 30 days.
			f.add(id, 0, store.Traffic{Sent: int64(10 + max(0, i-2)), Views: 1})
			if i == 2 {
				f.add(id, 3, store.Traffic{Sent: 5})
			}
		}
		tied := []string{ids[0], ids[1]}
		slices.Sort(tied)
		f.order(f.admA, "", ids[4], ids[3], ids[2], tied[0], tied[1])

		walk := func(query string, change func()) []string {
			t.Helper()
			var got []string
			cursor := ""
			for range 20 {
				l := f.list(f.admA, query+"&cursor="+url.QueryEscape(cursor))
				if l.Count != 5 {
					t.Fatalf("count %d", l.Count)
				}
				for _, s := range l.Sites {
					got = append(got, s.Space)
				}
				if l.Next == nil {
					return got
				}
				cursor = *l.Next
				if change != nil {
					change()
				}
			}
			t.Fatalf("%s: no end: %v", query, got)
			return nil
		}
		for _, s := range []string{"sent", "views", "pictures", "downloads", "name"} {
			for _, o := range []string{"asc", "desc"} {
				q := "?sort=" + s + "&order=" + o
				whole := f.list(f.admA, q).ids()
				for _, limit := range []string{"1", "2", "5"} {
					if got := strings.Join(walk(q+"&limit="+limit, nil), ","); got != whole {
						t.Fatalf("%s limit %s: %s, want %s", q, limit, got, whole)
					}
				}
			}
		}
		n := 0
		walk("?limit=1", func() {
			if n++; n < 4 {
				f.add(ids[0], 0, store.Traffic{Sent: 100})
			}
		})
		next := *f.list(f.admA, "?limit=1").Next
		for _, q := range []string{"sort=views", "order=asc", "period=days7", "sort=name"} {
			f.admA.do("GET", "/api/admin/publishing/traffic?"+q+"&cursor="+url.QueryEscape(next), nil).want(t, 400, "invalid")
		}
	})
}

// One site's own numbers; and what is today becomes yesterday at midnight UTC.
func TestTheTrafficOfOneSiteAndMidnight(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		goPublic(t, f.admA, f.spaceA, "alpha", nil)
		type one struct {
			Space, Name, Tenant, Slug, URL, Day string
			Down                                bool
			DownBy                              *string
			Today, Yesterday, Days7, Days30     trafficNums
			Series                              []trafficDayN
		}
		get := func() (one, string) {
			t.Helper()
			r := f.admA.do("GET", "/api/admin/publishing/traffic/"+f.spaceA, nil).want(t, 200, "")
			var v one
			if err := json.Unmarshal([]byte(r.raw), &v); err != nil {
				t.Fatal(err)
			}
			return v, r.raw
		}
		v, raw := get()
		if v.Space != f.spaceA || v.Name != "Space A" || v.Tenant != f.tenA || v.Slug != "alpha" || v.URL != "https://"+appHost+"/p/alpha/" ||
			v.Day != f.day(0) || v.Days30 != (trafficNums{}) || len(v.Series) != 30 || v.Series[29].Day != f.day(0) {
			t.Fatal(raw)
		}
		for _, k := range []string{`"now"`, `"before"`, `"days":`} {
			if strings.Contains(raw, k) {
				t.Fatal(k, raw)
			}
		}
		if !strings.Contains(raw, `"icon":null`) || !strings.Contains(raw, `"downBy":null`) {
			t.Fatal(raw)
		}
		for i, ago := range []int{0, 1, 6, 7, 29, 30} {
			f.add(f.spaceA, ago, store.Traffic{Sent: 1 << i, Views: 1})
		}
		f.add(f.spaceB, 0, store.Traffic{Sent: 1000})
		v, _ = get()
		if v.Today.Sent != 1 || v.Yesterday.Sent != 2 || v.Days7.Sent != 7 || v.Days30.Sent != 31 || v.Days30.Views != 5 || v.Series[29].Sent != 1 || v.Series[0].Sent != 16 {
			t.Fatalf("%+v", v)
		}

		// To a second before midnight UTC, and then to midnight.
		now := f.a.clock.Now().UTC()
		midnight := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		f.a.clock.Advance(midnight.Sub(now) - time.Second)
		today := f.day(0)
		if v, _ = get(); v.Day != today || v.Today.Sent != 1 {
			t.Fatalf("before midnight: %+v", v)
		}
		f.a.clock.Advance(time.Second)
		v, _ = get()
		if v.Day == today || v.Today != (trafficNums{}) || v.Yesterday.Sent != 1 || v.Days7.Sent != 3 || v.Days30.Sent != 15 || v.Series[28].Day != today {
			t.Fatalf("after midnight: %+v", v)
		}
		l := f.order(f.admA, "", f.spaceA)
		if l.Total.Sites != 0 || l.Total.Before.Sent != 1 || l.Sites[0].Before.Sent != 1 || l.Sites[0].Now.Sent != 0 || l.Sites[0].Days[28] != 1 {
			t.Fatalf("list after midnight: %+v", l)
		}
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
		a.setSetting(t, "attachments.types", []string{"*"})
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		keptInItsFiles(t, a, tm.sid) // by their names, to find them below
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

// A name that is kept while nothing is public under it is not given, and does
// not count as up; a site taken down keeps its name.
func TestOnlyAPublicNameIsUp(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		up, off := f.spaceA, f.space(f.admA, "switched off")
		disabled, down := f.space(f.admA, "disabled"), f.space(f.admA, "taken down")
		for i, id := range []string{up, off, disabled, down} {
			goPublic(t, f.admA, id, []string{"kept-up", "kept-off", "kept-disabled", "kept-down"}[i], nil)
			f.add(id, 0, store.Traffic{Sent: int64(100 - i)})
		}
		f.admA.do("PUT", "/api/spaces/"+off+"/publishing", map[string]any{"site": false, "slug": "kept-off", "fields": []string{}}).want(t, 200, "")
		f.root.do("POST", "/api/admin/spaces/"+down+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		set := func(col string, v int, id string) {
			t.Helper()
			if _, err := f.a.st.Q().Exec(context.Background(), `UPDATE spaces SET `+col+` = ? WHERE id = ?`, v, id); err != nil {
				t.Fatal(err)
			}
		}
		check := func(what string) {
			t.Helper()
			l := f.order(f.admA, "", up, off, disabled, down)
			if l.Sites[0].Slug != "kept-up" || l.Sites[3].Slug != "kept-down" || l.Sites[3].URL != "https://"+appHost+"/p/kept-down/" || !l.Sites[3].Down {
				t.Fatalf("%s: %+v", what, l.Sites)
			}
			for _, s := range l.Sites[1:3] {
				if s.Slug != "" || s.URL != "" || s.Down {
					t.Fatalf("%s: %+v", what, s)
				}
				var one trafficItem
				r := f.admA.do("GET", "/api/admin/publishing/traffic/"+s.Space, nil).want(t, 200, "")
				if err := json.Unmarshal([]byte(r.raw), &one); err != nil || one.Slug != "" || one.URL != "" {
					t.Fatalf("%s: %v %s", what, err, r.raw)
				}
			}
			f.order(f.admA, "?state=up", up)
			f.order(f.admA, "?state=none", off, disabled)
			f.order(f.admA, "?state=down", down)
			f.order(f.admA, "?q=kept", up, down)
			f.order(f.admA, "?q=disabled", disabled) // by the space's name
		}
		set("disabled", 1, disabled)
		check("disabled by the organisation")
		set("disabled", 2, disabled)
		check("disabled by the site")
		// A space whose content is archived serves no page either.
		set("disabled", 0, disabled)
		set("archived_at", 1, disabled)
		check("archived")
		// Taken down comes first, whatever else holds.
		set("disabled", 1, down)
		check("taken down and disabled")
	})
}

// q and the cursor are text of a bounded length.
func TestTheTextOfATrafficQuery(t *testing.T) {
	t.Parallel()
	eachTraffic(t, func(t *testing.T, f trafficFx) {
		f.add(f.spaceA, 0, store.Traffic{Sent: 1})
		for _, q := range []string{"q=%00", "q=a%00b", "q=%ff", "q=%c3", "q=" + strings.Repeat("a", 201),
			"cursor=%00", "cursor=%ff", "sort=name&cursor=traffic.today.name.asc%3A%ff%3A1%3Ax",
			"sort=name&cursor=traffic.today.name.asc%3Aa%3A1%3A%00", "sort=name&cursor=traffic.today.name.asc%3Aa%00%3A1%3Ax"} {
			f.admA.do("GET", "/api/admin/publishing/traffic?"+q, nil).want(t, 400, "invalid")
		}
		f.list(f.admA, "?q="+url.QueryEscape(strings.Repeat("ß", 200)))
	})
}
