package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/pubsite"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Public pages, part A (Core's docs/api.md, "Public pages"): which pages are
// served, to whom, from where, and what a reader can never reach.

const pubHost = "pub.example.test"

func pubOpts(mod ...func(*api.Options)) accOpts {
	return accOpts{api: func(o *api.Options) {
		o.PublishDelay = -1
		for _, m := range mod {
			m(o)
		}
	}}
}

// read is a reader's request: no session, from the address ip.
func (a *acc) read(host, path, ip string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.Host = host
	req.RemoteAddr = ip + ":5555"
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return rec
}

func (a *acc) page(path string) *httptest.ResponseRecorder {
	return a.read("notes.example.test", path, "203.0.113.9")
}

func (a *acc) wantPage(t *testing.T, path string, status int) string {
	t.Helper()
	rec := a.page(path)
	if rec.Code != status {
		t.Fatalf("GET %s: want %d, got %d\n%s", path, status, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// notFoundBody is what every refusal answers.
func (a *acc) notFoundBody(t *testing.T) string {
	t.Helper()
	return a.wantPage(t, "/p/never-was/nothing", 404)
}

func mkPage(t *testing.T, c *client, sid, title, body string, extra map[string]any) string {
	t.Helper()
	meta := map[string]any{"title": title}
	for k, v := range extra {
		meta[k] = v
	}
	return c.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": meta, "body": body}).want(t, 201, "").body["id"].(string)
}

func goPublic(t *testing.T, owner *client, sid, slug string, extra map[string]any) {
	t.Helper()
	body := map[string]any{"site": true, "slug": slug, "title": "Team handbook", "fields": []string{}, "githubPages": nil}
	for k, v := range extra {
		body[k] = v
	}
	owner.do("PUT", "/api/spaces/"+sid+"/publishing", body).want(t, 200, "")
}

func publishPage(t *testing.T, a *acc, owner *client, sid, id string, slug string) map[string]any {
	t.Helper()
	body := map[string]any{"publish": true}
	if slug != "" {
		body["slug"] = slug
	}
	r := owner.do("PUT", "/api/spaces/"+sid+"/pages/"+id+"/publish", body).want(t, 200, "")
	a.h.WaitPublic()
	return r.body
}

func TestOnlyMarkedPagesAreServedAndDraftsNever(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		hidden := mkPage(t, tm.owner, tm.sid, "Hidden", "secret words", nil)
		shown := mkPage(t, tm.owner, tm.sid, "Welcome", "public words", nil)
		r := publishPage(t, a, tm.owner, tm.sid, shown, "")
		if r["url"] != "https://notes.example.test/p/handbook/welcome" || r["slug"] != "welcome" || r["publish"] != true {
			t.Fatalf("%v", r)
		}
		body := a.wantPage(t, "/p/handbook/welcome", 200)
		if !strings.Contains(body, "public words") || !strings.Contains(body, "Team handbook") {
			t.Fatalf("%s", body)
		}
		nf := a.notFoundBody(t)
		if got := a.wantPage(t, "/p/handbook/hidden", 404); got != nf {
			t.Errorf("a page never made public answers differently from one that never existed:\n%s", got)
		}
		_ = hidden
		// What a draft says is not public: the page is what was committed.
		dr := tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+shown+"/draft", map[string]any{"meta": map[string]any{"title": "Welcome"}, "body": "DRAFT TEXT", "baseRev": "x"})
		if dr.code != 200 && dr.code != 201 {
			t.Fatalf("the draft was not accepted: %d %s", dr.code, dr.raw)
		}
		a.h.WaitPublic()
		if got := a.wantPage(t, "/p/handbook/welcome", 200); strings.Contains(got, "DRAFT TEXT") {
			t.Fatalf("a draft is public: %s", got)
		}
		// The list of the space has the public page only.
		idx := a.wantPage(t, "/p/handbook/", 200)
		if !strings.Contains(idx, "Welcome") || strings.Contains(idx, "Hidden") {
			t.Fatalf("%s", idx)
		}
		// The page and the page list mark it.
		pg := tm.viewer.do("GET", "/api/spaces/"+tm.sid+"/pages/"+shown, nil).want(t, 200, "")
		if pub, _ := pg.body["public"].(map[string]any); pub["url"] != "https://notes.example.test/p/handbook/welcome" {
			t.Fatalf("%s", pg.raw)
		}
		list := tm.viewer.do("GET", "/api/spaces/"+tm.sid+"/pages", nil).want(t, 200, "")
		marked := 0
		for _, it := range list.body["items"].([]any) {
			m := it.(map[string]any)
			if pub, ok := m["public"].(map[string]any); ok && m["id"] == shown && pub["url"] != "" {
				marked++
			} else if m["id"] != shown && m["public"] != nil {
				t.Fatalf("another page is marked: %v", m)
			}
		}
		if marked != 1 {
			t.Fatalf("%s", list.raw)
		}
	})
}

func TestUnpublishTakedownAndSpaceOffAreAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		nf := a.notFoundBody(t)

		// Turning the page off.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		if a.wantPage(t, "/p/handbook/welcome", 404) != nf {
			t.Error("an unpublished page answers differently")
		}
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)

		// An administrator's takedown: at once, owners told, until it is lifted.
		admin.do("POST", "/api/admin/spaces/"+tm.sid+"/publishing/takedown", map[string]any{"reason": ""}).want(t, 400, "invalid")
		admin.do("POST", "/api/admin/spaces/"+tm.sid+"/publishing/takedown", map[string]any{"reason": "a complaint"}).want(t, 204, "")
		if a.wantPage(t, "/p/handbook/welcome", 404) != nf {
			t.Error("a taken-down page answers differently")
		}
		if a.wantPage(t, "/p/handbook/", 404) != nf {
			t.Error("a taken-down space answers differently")
		}
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 409, "publishing_off")
		g := tm.owner.do("GET", "/api/spaces/"+tm.sid+"/publishing", nil).want(t, 200, "")
		if td, _ := g.body["takenDown"].(map[string]any); td["reason"] != "a complaint" || g.body["serving"] != false {
			t.Fatalf("%s", g.raw)
		}
		notes := tm.owner.do("GET", "/api/notifications?kind=publishing_taken_down", nil).want(t, 200, "")
		if items, _ := notes.body["items"].([]any); len(items) != 1 {
			t.Fatalf("the owner was not told once: %s", notes.raw)
		}
		tm.editor.do("POST", "/api/admin/spaces/"+tm.sid+"/publishing/takedown", map[string]any{"reason": "x"}).want(t, 403, "")
		admin.do("DELETE", "/api/admin/spaces/"+tm.sid+"/publishing/takedown", nil).want(t, 204, "")
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/welcome", 200)
		a.auth.FlushAudit(context.Background())
		for _, k := range []string{"page_published", "page_unpublished", "publishing_changed", "publishing_taken_down", "publishing_takedown_lifted"} {
			if len(auditOf(t, admin, k)) == 0 {
				t.Errorf("no audit row %s", k)
			}
		}

		// The space turning its own publishing off.
		put := map[string]any{"site": false, "slug": "handbook", "title": "x", "fields": []string{}, "githubPages": nil}
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/publishing", put).want(t, 200, "")
		if a.wantPage(t, "/p/handbook/welcome", 404) != nf {
			t.Error("a page of a space with publishing off answers differently")
		}
		// And a layer above locking it off.
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/welcome", 200)
		if _, err := settings.Of(a.st).SetSite(context.Background(), settings.PublishingSite, settings.Change{HasValue: true, Value: false, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil {
			t.Fatal(err)
		}
		a.wantPage(t, "/p/handbook/welcome", 404)
		g = tm.owner.do("GET", "/api/spaces/"+tm.sid+"/publishing", nil).want(t, 200, "")
		if tg, _ := g.body["targets"].(map[string]any); tg["site"] != false {
			t.Fatalf("%s", g.raw)
		}
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/publishing", map[string]any{"site": false, "slug": "handbook", "fields": []string{}}).want(t, 200, "")
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/publishing", map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 409, "setting_locked")
	})
}

func TestFieldsAreHiddenUnlessTheSpaceListsThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", map[string]any{"tags": []string{"alpha"}, "author": "Mei", "internal": "do-not-show"})
		publishPage(t, a, tm.owner, tm.sid, id, "")
		body := a.wantPage(t, "/p/handbook/welcome", 200)
		for _, no := range []string{"alpha", "Mei", "do-not-show", "olive", "edith"} {
			if strings.Contains(body, no) {
				t.Errorf("%q shown by default", no)
			}
		}
		goPublic(t, tm.owner, tm.sid, "handbook", map[string]any{"fields": []string{"tags", "author"}})
		a.h.WaitPublic()
		body = a.wantPage(t, "/p/handbook/welcome", 200)
		if !strings.Contains(body, "alpha") || !strings.Contains(body, "Mei") || strings.Contains(body, "do-not-show") {
			t.Fatalf("%s", body)
		}
	})
}

func TestAPublicPageKeepsItsWidth(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		wide := mkPage(t, tm.owner, tm.sid, "Wide", "words", map[string]any{"page_width": "wide"})
		plain := mkPage(t, tm.owner, tm.sid, "Plain", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, wide, "")
		publishPage(t, a, tm.owner, tm.sid, plain, "")
		if body := a.wantPage(t, "/p/handbook/wide", 200); !strings.Contains(body, `<body class="wide">`) {
			t.Fatalf("a wide page is served in the standard column:\n%s", body)
		}
		if body := a.wantPage(t, "/p/handbook/plain", 200); strings.Contains(body, `<body class=`) {
			t.Fatalf("a page with no width has a width class:\n%s", body)
		}
	})
}

func TestLinksToPagesThatAreNotPublicAreTextAndLeakNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		other := mkPage(t, tm.owner, tm.sid, "Salary plans of 2027", "money", nil)
		pub2 := mkPage(t, tm.owner, tm.sid, "Second", "two", nil)
		body := "See [the plan](Salary-plans.md \"" + other + "\") and [second](Second.md \"" + pub2 + "\") and [outside](https://example.org/x)."
		id := mkPage(t, tm.owner, tm.sid, "Welcome", body, nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		publishPage(t, a, tm.owner, tm.sid, pub2, "")
		got := a.wantPage(t, "/p/handbook/welcome", 200)
		if strings.Contains(got, "Salary-plans") || strings.Contains(got, other) || strings.Contains(got, "Salary plans of 2027") || strings.Contains(got, "money") {
			t.Fatalf("a page that is not public leaks: %s", got)
		}
		if !strings.Contains(got, "the plan") || !strings.Contains(got, `href="/p/handbook/second"`) || !strings.Contains(got, `rel="noopener nofollow ugc"`) {
			t.Fatalf("%s", got)
		}
		// Made public later, the link becomes an address without anyone editing the page.
		publishPage(t, a, tm.owner, tm.sid, other, "")
		if got = a.wantPage(t, "/p/handbook/welcome", 200); !strings.Contains(got, `href="/p/handbook/salary-plans-of-2027"`) {
			t.Fatalf("%s", got)
		}
	})
}

func TestAttachmentsAreServedOnlyWhenAPublicPageRefersToThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "text", nil)
		up := func(name, content string) string {
			r := tm.owner.do("POST", "/api/spaces/"+tm.sid+"/pages/"+id+"/assets?name="+name, content, "Content-Type", "application/octet-stream").want(t, 201, "")
			return r.body["path"].(string)
		}
		used, unused := up("pic.png", "PNGDATA"), up("other.png", "OTHERDATA")
		doc := up("report.docx", "DOCDATA")
		// The page that refers to one.
		body := "![a picture](" + used + ")\n\n[a report](" + doc + ")\n\n[hidden](/.petalbook/space.yml)\n\n![](../../etc/passwd)"
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id, map[string]any{"meta": map[string]any{"title": "Welcome"}, "body": body, "baseRev": tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages/"+id, nil).body["rev"]}).want(t, 200, "")
		publishPage(t, a, tm.owner, tm.sid, id, "")
		html := a.wantPage(t, "/p/handbook/welcome", 200)
		rel := strings.TrimPrefix(used, "/assets/")
		if !strings.Contains(html, `src="/p/handbook/assets/`+rel+`"`) {
			t.Fatalf("%s", html)
		}
		if got := a.wantPage(t, "/p/handbook/assets/"+rel, 200); got != "PNGDATA" {
			t.Fatalf("got %q", got)
		}
		rec := a.page("/p/handbook/assets/" + rel)
		if rec.Header().Get("Content-Type") != "image/png" || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Set-Cookie") != "" {
			t.Fatalf("%v", rec.Header())
		}
		// A download has the name the file was uploaded with, without the digits the store added.
		rec = a.page("/p/handbook/assets/" + strings.TrimPrefix(doc, "/assets/"))
		if cd := rec.Header().Get("Content-Disposition"); rec.Code != 200 || cd != "attachment; filename*=UTF-8''report.docx" {
			t.Errorf("%d %q", rec.Code, cd)
		}
		nf := a.notFoundBody(t)
		if a.wantPage(t, "/p/handbook/assets/"+strings.TrimPrefix(unused, "/assets/"), 404) != nf {
			t.Error("a file no public page refers to answers differently")
		}
		for _, bad := range []string{"/p/handbook/assets/../welcome", "/p/handbook/assets/..%2F..%2Fspace.yml", "/p/handbook/assets/%2e%2e/%2e%2e/.petalbook/space.yml",
			"/p/handbook/assets/~/.petalbook/space.yml", "/p/handbook/assets/~/Welcome.md", "/p/handbook/assets/" + rel + "/..", "/p/handbook/assets/", "/p/handbook/assets/~/../x"} {
			if rec := a.page(bad); rec.Code != 404 && rec.Code != 301 && rec.Code != 307 {
				t.Errorf("%s: %d", bad, rec.Code)
			} else if rec.Code == 404 && rec.Body.String() != nf {
				t.Errorf("%s: another 404", bad)
			}
		}
		// The file is read for the reader without the space being opened for them.
	})
}

func TestScriptAndRawHTMLAreDropped(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "ok <script>alert(1)</script>\n\n<form action=x><input></form>\n\n<img src=x onerror=alert(2)>\n\n[js](javascript:alert(3))", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		got := a.wantPage(t, "/p/handbook/welcome", 200)
		for _, bad := range []string{"<script", "<form", "<input", "onerror", "javascript:", "<img"} {
			if strings.Contains(got, bad) {
				t.Errorf("%q survives", bad)
			}
		}
	})
}

func TestSlugsCollideInTheOrderPagesWereMadePublicAndOldOnesRedirect(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		first := mkPage(t, tm.owner, tm.sid, "Notes", "one", nil)
		second := mkPage(t, tm.owner, tm.sid, "Notes", "two", nil)
		third := mkPage(t, tm.owner, tm.sid, "Notes", "three", nil)
		// The second is made public first.
		if r := publishPage(t, a, tm.owner, tm.sid, second, ""); r["slug"] != "notes" {
			t.Fatalf("%v", r)
		}
		if r := publishPage(t, a, tm.owner, tm.sid, first, ""); r["slug"] != "notes-2" {
			t.Fatalf("%v", r)
		}
		if r := publishPage(t, a, tm.owner, tm.sid, third, ""); r["slug"] != "notes-3" {
			t.Fatalf("%v", r)
		}
		if !strings.Contains(a.wantPage(t, "/p/handbook/notes", 200), "two") || !strings.Contains(a.wantPage(t, "/p/handbook/notes-2", 200), "one") {
			t.Fatal("slugs went to the wrong pages")
		}
		// A slug asked for that another public page has is refused.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+third+"/publish", map[string]any{"publish": true, "slug": "notes"}).want(t, 409, "slug_taken")
		// A new slug: the old address redirects while nobody else takes it.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+third+"/publish", map[string]any{"publish": true, "slug": "third-page"}).want(t, 200, "")
		a.h.WaitPublic()
		rec := a.page("/p/handbook/notes-3")
		if rec.Code != 301 || rec.Header().Get("Location") != "/p/handbook/third-page" {
			t.Fatalf("%d %v", rec.Code, rec.Header())
		}
		a.wantPage(t, "/p/handbook/third-page", 200)
		// Taken by another page, it is that page's.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+first+"/publish", map[string]any{"publish": true, "slug": "notes-3"}).want(t, 200, "")
		a.h.WaitPublic()
		if !strings.Contains(a.wantPage(t, "/p/handbook/notes-3", 200), "one") {
			t.Fatal("the slug did not go to the page that took it")
		}
		// A slug an editor chose cannot be one of the space's routes.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+third+"/publish", map[string]any{"publish": true, "slug": "assets"}).want(t, 409, "slug_taken")
		// The space's name is unique on the site.
		other := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Other"}).want(t, 201, "").body["id"].(string)
		tm.owner.do("PUT", "/api/spaces/"+other+"/publishing", map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 409, "slug_taken")
		// Changing the space's slug: the old one stops working.
		goPublic(t, tm.owner, tm.sid, "manual", nil)
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/notes", 404)
		a.wantPage(t, "/p/manual/notes", 200)
	})
}

// closeSpace closes a space that nobody uses. What held it last (the request whose answer is already here, a page
// being rendered) may let go of it a moment later: until then it is in use, which is no fault.
func closeSpace(t *testing.T, a *acc, id string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		err := a.mgr.CloseSpace(context.Background(), id)
		if err == nil {
			return
		}
		if !errors.Is(err, spaces.ErrBusy) || time.Now().After(end) {
			t.Fatal(err)
		}
	}
}

func TestReadersOpenNoSpace(t *testing.T) {
	t.Parallel()
	opens := map[string]int{}
	var mu = make(chan struct{}, 1)
	mu <- struct{}{}
	eachAccounts(t, accOpts{api: func(o *api.Options) { o.PublishDelay = -1 }, spaces: func(o *spaces.Options) {
		o.OpenHook = func(id string) { <-mu; opens[id]++; mu <- struct{}{} }
	}}, func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "text", nil)
		up := tm.owner.do("POST", "/api/spaces/"+tm.sid+"/pages/"+id+"/assets?name=pic.png", "PNG", "Content-Type", "application/octet-stream").want(t, 201, "").body["path"].(string)
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id, map[string]any{"meta": map[string]any{"title": "Welcome"}, "body": "![x](" + up + ")", "baseRev": tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages/"+id, nil).body["rev"]}).want(t, 200, "")
		publishPage(t, a, tm.owner, tm.sid, id, "")
		// Close the space: nobody is using it.
		closeSpace(t, a, tm.sid)
		// Closing commits what was waiting, and that commit has its pages rendered, which opens the space
		// again: let that end, and close it once more, so that what follows is the readers' alone.
		a.h.WaitPublic()
		closeSpace(t, a, tm.sid)
		open0 := a.mgr.OpenCount()
		<-mu
		before := opens[tm.sid]
		mu <- struct{}{}
		for i := 0; i < 5; i++ {
			a.wantPage(t, "/p/handbook/welcome", 200)
			a.wantPage(t, "/p/handbook/", 200)
			a.wantPage(t, "/p/handbook/assets/"+strings.TrimPrefix(up, "/assets/"), 200)
			a.wantPage(t, "/p/handbook/nothing", 404)
		}
		<-mu
		after := opens[tm.sid]
		mu <- struct{}{}
		if a.mgr.OpenCount() != open0 || after != before {
			t.Fatalf("a reader opened the space: %d open, %d opens (was %d)", a.mgr.OpenCount(), after, before)
		}
	})
}

func TestTheLimitsOfAPublishStore(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishMaxPages = 2 }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		p1, p2, p3 := mkPage(t, tm.owner, tm.sid, "One", "1", nil), mkPage(t, tm.owner, tm.sid, "Two", "2", nil), mkPage(t, tm.owner, tm.sid, "Three", "3", nil)
		publishPage(t, a, tm.owner, tm.sid, p1, "")
		publishPage(t, a, tm.owner, tm.sid, p2, "")
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+p3+"/publish", map[string]any{"publish": true}).want(t, 409, "publish_too_large")
		// Turning one off makes room.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+p1+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		publishPage(t, a, tm.owner, tm.sid, p3, "")
	})
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishMaxBytes = 10000 }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		big := mkPage(t, tm.owner, tm.sid, "Big", strings.Repeat("words words words\n\n", 1000), nil)
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+big+"/publish", map[string]any{"publish": true}).want(t, 409, "publish_too_large")
	})
}

func TestAnswersHeadersAndNoCookie(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "Inline $a_1$ math", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		_ = 0
		// A reader who also happens to hold a session of the app: nothing is read from it.
		rec := a.read("notes.example.test", "/p/handbook/welcome", "203.0.113.9", "Cookie", "__Host-petalbook_session=abc; petalbook_session=abc")
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
		h := rec.Header()
		if h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Cache-Control") != "public, max-age=60" || h.Get("ETag") == "" ||
			h.Get("Referrer-Policy") != "strict-origin-when-cross-origin" || h.Get("Set-Cookie") != "" {
			t.Fatalf("%v", h)
		}
		csp := h.Get("Content-Security-Policy")
		for _, want := range []string{"script-src 'self'", "frame-ancestors 'none'", "default-src 'none'", "form-action 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("CSP lacks %q: %s", want, csp)
			}
		}
		if strings.Contains(csp, "unsafe-inline") && strings.Contains(csp, "script-src 'self' 'unsafe") || strings.Contains(rec.Body.String(), "<script>") {
			t.Errorf("inline script: %s", csp)
		}
		if !strings.Contains(rec.Body.String(), `<script src="/p/_static/katex.js" defer>`) {
			t.Errorf("the page of a formula loads no KaTeX: %s", rec.Body.String())
		}
		// A page with no math loads no script at all.
		plain := mkPage(t, tm.owner, tm.sid, "Plain", "no math", nil)
		publishPage(t, a, tm.owner, tm.sid, plain, "")
		if strings.Contains(a.wantPage(t, "/p/handbook/plain", 200), "<script") {
			t.Error("a page with no math has a script")
		}
		// Conditional requests.
		h = a.page("/p/handbook/welcome").Header()
		if rec2 := a.read("notes.example.test", "/p/handbook/welcome", "203.0.113.9", "If-None-Match", h.Get("ETag")); rec2.Code != 304 {
			t.Errorf("If-None-Match: %d", rec2.Code)
		}
		// The KaTeX file is the one script, from the same host.
		js := a.page("/p/_static/katex.js")
		if js.Code != 200 || !strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(js.Body.String(), "katex") {
			t.Fatalf("%d %v", js.Code, js.Header())
		}
		a.wantPage(t, "/p/_static/nope.js", 404)
		// sitemap.xml only while the space asks to be indexed; noindex otherwise.
		a.wantPage(t, "/p/handbook/sitemap.xml", 404)
		if !strings.Contains(a.wantPage(t, "/p/handbook/welcome", 200), `content="noindex"`) {
			t.Error("no noindex")
		}
		goPublic(t, tm.owner, tm.sid, "handbook", map[string]any{"index": true})
		a.h.WaitPublic()
		sm := a.wantPage(t, "/p/handbook/sitemap.xml", 200)
		if !strings.Contains(sm, "https://notes.example.test/p/handbook/welcome") {
			t.Fatalf("%s", sm)
		}
		if strings.Contains(a.wantPage(t, "/p/handbook/welcome", 200), "noindex") {
			t.Error("noindex although the space asks to be indexed")
		}
		// Not a method of a reader.
		req := httptest.NewRequest("POST", "/p/handbook/welcome", strings.NewReader("x"))
		req.Host = "notes.example.test"
		w := httptest.NewRecorder()
		a.h.ServeHTTP(w, req)
		if w.Code != 405 {
			t.Errorf("POST: %d", w.Code)
		}
	})
}

func TestReadersAreLimitedPerAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "x", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		limited := 0
		for i := 0; i < pubsite.ReadersPerMinute+20; i++ {
			rec := a.read("notes.example.test", "/p/handbook/welcome", "192.0.2.50")
			switch rec.Code {
			case 200:
			case 429:
				limited++
				if rec.Header().Get("Retry-After") == "" {
					t.Fatal("no Retry-After")
				}
			default:
				t.Fatal(rec.Code)
			}
		}
		if limited < 15 || limited > 25 {
			t.Fatalf("%d were limited", limited)
		}
		if rec := a.read("notes.example.test", "/p/handbook/welcome", "192.0.2.51"); rec.Code != 200 {
			t.Fatalf("another address is limited: %d", rec.Code)
		}
	})
}

func TestAnotherHostServesPublicPagesAndTheAppRedirectsThere(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishURL = "https://" + pubHost }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words $x$", nil)
		r := publishPage(t, a, tm.owner, tm.sid, id, "")
		if r["url"] != "https://"+pubHost+"/handbook/welcome" {
			t.Fatalf("%v", r)
		}
		rec := a.read(pubHost, "/handbook/welcome", "203.0.113.9", "Cookie", "petalbook_session=abc")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "words") || rec.Header().Get("Set-Cookie") != "" {
			t.Fatalf("%d %v", rec.Code, rec.Header())
		}
		if !strings.Contains(rec.Body.String(), `src="/_static/katex.js"`) {
			t.Errorf("static files are not on the host: %s", rec.Body.String())
		}
		if js := a.read(pubHost, "/_static/katex.js", "203.0.113.9"); js.Code != 200 {
			t.Errorf("katex: %d", js.Code)
		}
		// The app's host sends readers there, whatever the path.
		moved := a.read("notes.example.test", "/p/handbook/welcome?x=1", "203.0.113.9", "Cookie", "petalbook_session=abc")
		if moved.Code != 302 || moved.Header().Get("Location") != "https://"+pubHost+"/handbook/welcome?x=1" || moved.Header().Get("Set-Cookie") != "" {
			t.Fatalf("%d %v", moved.Code, moved.Header())
		}
		// The app is not reachable on the host of public pages.
		for _, p := range []string{"/api/meta", "/api/session", "/", "/p/handbook/welcome"} {
			if rec := a.read(pubHost, p, "203.0.113.9"); rec.Code != 404 {
				t.Errorf("%s on the public host: %d", p, rec.Code)
			}
		}
		// On the app's host nothing else changed.
		if rec := a.read("notes.example.test", "/api/meta", "203.0.113.9"); rec.Code != 200 {
			t.Errorf("/api/meta: %d", rec.Code)
		}
	})
}

func TestWhoMayMakePagesPublic(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		base := "/api/spaces/" + tm.sid
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "x", nil)
		// Not before the space has a target on.
		tm.owner.do("PUT", base+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 409, "publishing_off")
		for _, c := range []*client{tm.editor, tm.viewer} {
			c.do("PUT", base+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 403, "no_permission")
			c.do("PUT", base+"/publishing", map[string]any{"site": true, "slug": "x", "fields": []string{}}).want(t, 403, "no_permission")
		}
		tm.outsider.do("GET", base+"/publishing", nil).want(t, 404, "not_found")
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		// Editors see which pages are public, and the settings.
		publishPage(t, a, tm.owner, tm.sid, id, "")
		g := tm.editor.do("GET", base+"/publishing", nil).want(t, 200, "")
		pages := g.body["pages"].([]any)
		if len(pages) != 1 || pages[0].(map[string]any)["title"] != "Welcome" || g.body["publish"].(map[string]any)["slug"] != "handbook" || g.body["githubPages"] != nil {
			t.Fatalf("%s", g.raw)
		}
		// An ordinary save never changes it, even when it asks to.
		pg := tm.editor.do("GET", base+"/pages/"+id, nil).want(t, 200, "")
		meta := pg.body["meta"].(map[string]any)
		meta["publish"] = false
		meta["slug"] = "hijack"
		tm.editor.do("PUT", base+"/pages/"+id, map[string]any{"meta": meta, "body": "edited", "baseRev": pg.body["rev"]}).want(t, 200, "")
		a.h.WaitPublic()
		if !strings.Contains(a.wantPage(t, "/p/handbook/welcome", 200), "edited") {
			t.Fatal("the save was not followed by the page")
		}
		a.wantPage(t, "/p/handbook/hijack", 404)
		// A page created with the fields is not public.
		born := tm.editor.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Born", "publish": true}, "body": "b"}).want(t, 201, "").body["id"].(string)
		_ = born
		a.wantPage(t, "/p/handbook/born", 404)
		// A token cannot do it.
		_, secret := mkToken(t, tm.owner, "write", nil, tm.sid)
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + secret
		tok.do("PUT", base+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 403, "token_scope")
		for _, bad := range []any{map[string]any{}, map[string]any{"publish": "yes"}, map[string]any{"publish": true, "slug": "a/b"}} {
			tm.owner.do("PUT", base+"/pages/"+id+"/publish", bad).want(t, 400, "invalid")
		}
		tm.owner.do("PUT", base+"/pages/NOTAPAGEID1/publish", map[string]any{"publish": true}).want(t, 404, "not_found")
		tm.owner.do("PUT", base+"/pages/0123456789/publish", map[string]any{"publish": true}).want(t, 404, "not_found")
		// The section is checked.
		for _, bad := range []map[string]any{{"site": true, "fields": []string{}}, {"site": true, "slug": "Big Letters"}, {"site": true, "slug": "ok", "theme": "fancy"},
			{"site": true, "slug": "ok", "githubPages": map[string]any{"repository": "a/b"}}, {"site": true, "slug": "ok", "home": "not an id"}} {
			tm.owner.do("PUT", base+"/publishing", bad).want(t, 400, "invalid")
		}
	})
}

func TestNoSpaceThatServesIsEvicted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "x", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		err := a.mgr.Evict(context.Background(), tm.sid, spaces.EvictOptions{AdminRequest: true})
		if err == nil || !strings.Contains(err.Error(), "public pages") {
			t.Fatalf("%v", err)
		}
		if has, _ := store.HasPublicPages(context.Background(), a.st.Q(), tm.sid); !has {
			t.Fatal("no rows")
		}
	})
}

func TestThePublishStoreIsMadeAgainFromTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		if err := removeAllPublished(a, tm.sid); err != nil {
			t.Fatal(err)
		}
		// A reader's request finds it empty and has it made again (its own answer may come before or after that).
		a.page("/p/handbook/welcome")
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/welcome", 200)
		if err := removeAllPublished(a, tm.sid); err != nil {
			t.Fatal(err)
		}
		// So does any change of the space.
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id, map[string]any{"meta": map[string]any{"title": "Welcome"}, "body": "words again", "baseRev": tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages/"+id, nil).body["rev"]}).want(t, 200, "")
		a.h.WaitPublic()
		if !strings.Contains(a.wantPage(t, "/p/handbook/welcome", 200), "words again") {
			t.Fatal("not made again")
		}
		_ = http.StatusOK
	})
}

func TestRevocationDeletesTheStoredPageEvenWhenTheSettingsDisagree(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		// A pull rewrote space.yml: its slug is not the row's.
		sp, release, err := a.mgr.Acquire(context.Background(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		cfg := *sp.Publish()
		cfg.Slug = "other"
		if _, err := sp.SetPublish(space.Author{}, &cfg); err != nil {
			t.Fatal(err)
		}
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id+"/publish", map[string]any{"publish": false}).want(t, 200, "")
		a.wantPage(t, "/p/handbook/welcome", 404)
		a.wantPage(t, "/p/handbook/", 404)
	})
}

func TestServingFollowsTheRowsNotTheStoredFiles(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		// The row goes (a failed render after a revocation leaves the file): the page is not served.
		if err := store.DropPublicPage(context.Background(), a.st.Q(), tm.sid, id); err != nil {
			t.Fatal(err)
		}
		a.wantPage(t, "/p/handbook/welcome", 404)
	})
}

func TestDeletingAPublicPageRevokesItAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishDelay = time.Hour }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id+"/publish", map[string]any{"publish": true}).want(t, 200, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		tm.owner.do("DELETE", "/api/spaces/"+tm.sid+"/pages/"+id, nil).want(t, 204, "")
		a.wantPage(t, "/p/handbook/welcome", 404)
	})
}

func TestAPullThatChangesThePublishSectionTakesTheStoreDown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		sp, release, err := a.mgr.Acquire(context.Background(), tm.sid)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		cfg := *sp.Publish()
		cfg.Slug = "moved"
		if _, err := sp.SetPublish(space.Author{}, &cfg); err != nil {
			t.Fatal(err)
		}
		if err := sp.Flush(); err != nil {
			t.Fatal(err)
		}
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/welcome", 404)
	})
}

func TestTheHostIsComparedAsAHostIs(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishURL = "https://" + pubHost }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		for _, h := range []string{pubHost + ".", "PUB.example.test:443", pubHost + ":80"} {
			if rec := a.read(h, "/handbook/welcome", "203.0.113.9"); rec.Code != 200 {
				t.Errorf("%s: %d", h, rec.Code)
			}
			if rec := a.read(h, "/api/meta", "203.0.113.9"); rec.Code != 404 {
				t.Errorf("%s /api/meta: %d", h, rec.Code)
			}
		}
		req := httptest.NewRequest("POST", "/handbook/welcome", strings.NewReader("x"))
		req.Host = pubHost
		w := httptest.NewRecorder()
		a.h.ServeHTTP(w, req)
		if w.Code != 404 {
			t.Errorf("POST on the public host: %d", w.Code)
		}
	})
}

func TestATakedownNeedsNoPublicNameAndHoldsUntilLifted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		down := "/api/admin/spaces/" + tm.sid + "/publishing/takedown"
		admin.do("POST", down, map[string]any{"reason": "preemptive"}).want(t, 204, "")
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/publishing", map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 409, "publishing_off")
		admin.do("DELETE", down, nil).want(t, 204, "")
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
	})
}

func TestARetiredSlugsLeaveFewRedirectsAndNeverThePlaceholder(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		for i := 0; i < 8; i++ {
			publishPage(t, a, tm.owner, tm.sid, id, "name-"+string(rune('a'+i)))
		}
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM public_redirects WHERE space_id = ?`, tm.sid).Scan(&n); err != nil || n != 5 {
			t.Fatalf("%d redirects, %v", n, err)
		}
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM public_redirects WHERE slug LIKE ?`, "\x01%").Scan(&n); err != nil || n != 0 {
			t.Fatalf("%d placeholder redirects", n)
		}
	})
}

func TestAPageTooLargeToStoreIsNotServedAndSaysSo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishMaxBytes = 9000 }), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "small", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		pg := tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages/"+id, nil).want(t, 200, "")
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+id, map[string]any{"meta": pg.body["meta"], "body": strings.Repeat("words words words\n\n", 2000), "baseRev": pg.body["rev"]}).want(t, 200, "")
		a.h.WaitPublic()
		// The older rendering is not kept: the page answers 404 and the list does not name it.
		a.wantPage(t, "/p/handbook/welcome", 404)
		if strings.Contains(a.wantPage(t, "/p/handbook/", 200), "Welcome") {
			t.Error("the list names a page that is not stored")
		}
		g := tm.owner.do("GET", "/api/spaces/"+tm.sid+"/publishing", nil).want(t, 200, "")
		if g.body["notPublished"] != float64(1) {
			t.Fatalf("%s", g.raw)
		}
		notes := tm.owner.do("GET", "/api/notifications?kind=publishing_failed", nil).want(t, 200, "")
		if items, _ := notes.body["items"].([]any); len(items) != 1 {
			t.Fatalf("%s", notes.raw)
		}
	})
}

func TestAFailedReconcileAfterADeleteFailsClosed(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	eachAccounts(t, pubOpts(func(o *api.Options) {
		o.PublishFault = func() error {
			if fail.Load() {
				return errors.New("injected: the space cannot be acquired")
			}
			return nil
		}
	}), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		id := mkPage(t, tm.owner, tm.sid, "Welcome", "words", nil)
		other := mkPage(t, tm.owner, tm.sid, "Other", "more", nil)
		publishPage(t, a, tm.owner, tm.sid, id, "")
		publishPage(t, a, tm.owner, tm.sid, other, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
		fail.Store(true)
		tm.owner.do("DELETE", "/api/spaces/"+tm.sid+"/pages/"+id, nil).want(t, 204, "")
		a.wantPage(t, "/p/handbook/welcome", 404)
		// The whole store went with it: the background render rebuilds it.
		a.wantPage(t, "/p/handbook/other", 404)
		fail.Store(false)
		a.h.WaitPublic()
		tm.owner.do("PUT", "/api/spaces/"+tm.sid+"/pages/"+other, map[string]any{"meta": map[string]any{"title": "Other"}, "body": "again", "baseRev": tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages/"+other, nil).body["rev"]}).want(t, 200, "")
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/other", 200)
		a.wantPage(t, "/p/handbook/welcome", 404)
	})
}

// The public name is checked while it is typed: the same rules as the save, answered before it.
func TestAPublicNameIsCheckedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		tm := newTeam(t, a)
		base := "/api/spaces/" + tm.sid + "/publishing/name?name="
		check := func(c *client, name string) result {
			return c.do("GET", base+url.QueryEscape(name), nil).want(t, 200, "")
		}
		if r := check(tm.owner, "handbook"); r.body["available"] != true || r.body["reason"] != nil {
			t.Fatalf("%s", r.raw)
		}
		goPublic(t, tm.owner, tm.sid, "handbook", nil)
		// The space's own name is free for it.
		if r := check(tm.owner, "handbook"); r.body["available"] != true {
			t.Fatalf("%s", r.raw)
		}
		// Another space's is taken, and saving says the same.
		other := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Other"}).want(t, 201, "").body["id"].(string)
		r := tm.owner.do("GET", "/api/spaces/"+other+"/publishing/name?name=handbook", nil).want(t, 200, "")
		if r.body["available"] != false || r.body["reason"] != "taken" {
			t.Fatalf("%s", r.raw)
		}
		tm.owner.do("PUT", "/api/spaces/"+other+"/publishing", map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 409, "slug_taken")
		// What the save refuses as malformed is invalid, whether or not it is free.
		for _, name := range []string{"", "Big Letters", "UPPER", "a/b", "a b", strings.Repeat("a", 64), "ünï"} {
			if r := check(tm.owner, name); r.body["available"] != false || r.body["reason"] != "invalid" {
				t.Fatalf("%q: %s", name, r.raw)
			}
		}
		if r := check(tm.owner, "  free-name "); r.body["available"] != true {
			t.Fatalf("surrounding blanks are trimmed as a save does: %s", r.raw)
		}
		// Whoever may not manage the publishing, and outsiders, cannot ask.
		tm.editor.do("GET", base+"free", nil).want(t, 403, "no_permission")
		tm.viewer.do("GET", base+"free", nil).want(t, 403, "no_permission")
		tm.outsider.do("GET", base+"free", nil).want(t, 404, "not_found")
		// Asking again and again is limited.
		var limited bool
		for i := 0; i < 200 && !limited; i++ {
			limited = tm.owner.do("GET", base+"x"+strconv.Itoa(i), nil).code == 429
		}
		if !limited {
			t.Fatal("the name check is not limited")
		}
	})
}
