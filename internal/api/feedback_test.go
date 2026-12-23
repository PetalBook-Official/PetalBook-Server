package api_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// In-app feedback (item 7; Core's docs/api.md, "Feedback" and its "As built"). A person writes to their
// organisation's administrators or to the site's; the administrators read, close and answer it.

const fbPath = "/api/admin/feedback"

func jpegPicture(t *testing.T) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range m.Pix {
		m.Pix[i] = 200
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gifPicture(t *testing.T) []byte {
	t.Helper()
	m := image.NewPaletted(image.Rect(0, 0, 4, 4), color.Palette{color.Black, color.White})
	var b bytes.Buffer
	if err := gif.Encode(&b, m, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// uploadShot sends an image to the uploads route as the app does: its bytes, as an octet stream.
func uploadShot(c *client, data []byte) result {
	return c.do("POST", "/api/feedback/uploads", string(data), "Content-Type", "application/octet-stream")
}

func fbBody(to, text string) map[string]any {
	return map[string]any{"to": to, "kind": "problem", "text": text, "page": "/s/abc/pages/x"}
}

// sendFB sends feedback and returns its id.
func sendFB(t *testing.T, c *client, body map[string]any, headers ...string) string {
	t.Helper()
	r := c.do("POST", "/api/feedback", body, headers...).want(t, 201, "")
	id, _ := r.body["id"].(string)
	if id == "" {
		t.Fatal(r.raw)
	}
	return id
}

func fbItems(t *testing.T, r result) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, it := range r.body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func fbNotes(t *testing.T, c *client, kind string) []map[string]any {
	t.Helper()
	items, _, _ := noteItems(t, c, "")
	var out []map[string]any
	for _, it := range items {
		if it["kind"] == kind {
			out = append(out, it)
		}
	}
	return out
}

func TestFeedbackToAnOrganisationReachesItsAdministratorsOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.memB, fbBody("organisation", "The <b>sidebar</b> jumps\nwhen I scroll."))
		// Its administrators read it: the list has an excerpt and the sender, the detail the whole text, as text.
		l := f.admB.do("GET", fbPath+"?to=organisation", nil).want(t, 200, "")
		items := fbItems(t, l)
		if len(items) != 1 || l.body["next"] != nil {
			t.Fatal(l.raw)
		}
		it := items[0]
		from, _ := it["from"].(map[string]any)
		if it["id"] != id || it["to"] != "organisation" || it["kind"] != "problem" || it["state"] != "open" || it["page"] != "/s/abc/pages/x" ||
			it["hasScreenshot"] != false || it["replied"] != false || from["username"] != "mem-b" || from["name"] != "Member B" || it["created"] == "" {
			t.Fatal(l.raw)
		}
		if _, has := it["text"]; has {
			t.Fatalf("the list carries the whole text: %s", l.raw)
		}
		d := f.admB.do("GET", fbPath+"/"+id, nil).want(t, 200, "")
		if d.body["text"] != "The <b>sidebar</b> jumps\nwhen I scroll." || d.body["diagnostics"] != nil || d.body["reply"] != "" || d.body["closed"] != nil || d.body["screenshot"] != nil {
			t.Fatal(d.raw)
		}
		// Not the other organisation's administrators, a plain member of this one, nor a person in no organisation.
		f.admA.do("GET", fbPath+"?to=organisation", nil).want(t, 200, "")
		if n := len(fbItems(t, f.admA.do("GET", fbPath+"?to=organisation", nil))); n != 0 {
			t.Fatalf("another organisation's administrator sees %d", n)
		}
		f.admA.do("GET", fbPath+"/"+id, nil).want(t, 404, "not_found")
		f.admA.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed"}).want(t, 404, "not_found")
		f.memB.do("GET", fbPath+"?to=organisation", nil).want(t, 403, "forbidden")
		f.memB.do("GET", fbPath+"/"+id, nil).want(t, 403, "forbidden")
		// The administrator of one who is a member of the other (dual) reads in the organisation they act in.
		if n := len(fbItems(t, f.dualA.do("GET", fbPath+"?to=organisation", nil))); n != 0 {
			t.Fatalf("dual in A sees %d", n)
		}
		// The console opens the organisation they administer, so their request header naming B is not B's console.
		if n := len(fbItems(t, f.dualB.do("GET", fbPath+"?to=organisation", nil))); n != 0 {
			t.Fatalf("dual naming B sees %d", n)
		}
	})
}

func TestFeedbackToTheSiteReachesTheSitesAdministratorsOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.memB, fbBody("site", "Please add dark mode to the login page."))
		items := fbItems(t, f.root.do("GET", fbPath+"?to=site", nil).want(t, 200, ""))
		if len(items) != 1 || items[0]["id"] != id || items[0]["to"] != "site" {
			t.Fatalf("%v", items)
		}
		f.root.do("GET", fbPath+"/"+id, nil).want(t, 200, "")
		// The organisation's administrators never see it: not in their list, not by its id, not as the site's.
		f.admB.do("GET", fbPath+"?to=site", nil).want(t, 403, "forbidden")
		f.admB.do("GET", fbPath+"/"+id, nil).want(t, 404, "not_found")
		f.admB.do("GET", fbPath+"/"+id+"/screenshot", nil).want(t, 404, "not_found")
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed", "reply": "x"}).want(t, 404, "not_found")
		if n := len(fbItems(t, f.admB.do("GET", fbPath+"?to=organisation", nil))); n != 0 {
			t.Fatalf("B's administrator sees %d as the organisation's", n)
		}
		// Nor does the row in their audit log: the site's feedback is the site's row.
		for _, row := range f.admB.audit(t, "feedback_sent") {
			t.Fatalf("an organisation's audit shows the site's feedback: %v", row)
		}
		if rows := f.root.audit(t, "feedback_sent"); len(rows) != 1 {
			t.Fatalf("the site's audit has %d rows", len(rows))
		}
	})
}

func TestASiteAdministratorReadsAnOrganisationsFeedbackOnlyByEnteringItsConsole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.memB, fbBody("organisation", "Our wiki is slow"))
		// In the site's scope it is not offered: the answer says where it is read.
		f.root.do("GET", fbPath+"?to=organisation", nil).want(t, 400, "invalid")
		f.root.do("GET", fbPath+"/"+id, nil).want(t, 404, "not_found")
		// Entering the organisation's console (audited) reads it as that organisation's administrator, who holds no site key.
		scope := "PetalBook-Scope"
		val := "tenant:" + f.tenB
		items := fbItems(t, f.root.do("GET", fbPath+"?to=organisation", nil, scope, val).want(t, 200, ""))
		if len(items) != 1 || items[0]["id"] != id {
			t.Fatalf("%v", items)
		}
		f.root.do("GET", fbPath+"?to=site", nil, scope, val).want(t, 403, "forbidden")
		opened := f.root.audit(t, "tenant_console_opened")
		if len(opened) == 0 {
			t.Fatal("entering the organisation's console was not audited")
		}
		// And not another organisation's.
		f.root.do("GET", fbPath+"/"+id, nil, scope, "tenant:"+f.tenA).want(t, 404, "not_found")
	})
}

func TestFeedbackIsRefusedWhenItsPartsAreWrong(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		with := func(k string, v any) map[string]any {
			b := fbBody("site", "hello")
			if v == nil {
				delete(b, k)
			} else {
				b[k] = v
			}
			return b
		}
		for name, body := range map[string]map[string]any{
			"no to":                  with("to", nil),
			"unknown to":             with("to", "everyone"),
			"no kind":                with("kind", nil),
			"unknown kind":           with("kind", "praise"),
			"no text":                with("text", nil),
			"blank text":             with("text", " \n\t "),
			"text over the limit":    with("text", strings.Repeat("x", 5001)),
			"a NUL in the text":      with("text", "a\x00b"),
			"a page with a query":    with("page", "/s/abc?tab=1"),
			"a page with a hash":     with("page", "/s/abc#top"),
			"a page that is a host":  with("page", "//evil.example/x"),
			"a page that is a URL":   with("page", "https://evil.example/x"),
			"a page with a space":    with("page", "/s/a b"),
			"a page with a slash \\": with("page", "/s/a\\b"),
			"a long page":            with("page", "/"+strings.Repeat("p", 300)),
			"screen alone":           with("screen", "800x600"),
			"language alone":         with("language", "en-US"),
			"screenshot unknown":     with("screenshot", "0000000ZZZ"),
		} {
			if r := f.memB.do("POST", "/api/feedback", body); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}
		for name, body := range map[string]map[string]any{
			"a bad screen":   {"diagnostics": true, "screen": "wide"},
			"a bad language": {"diagnostics": true, "language": "en US"},
			"a long tag":     {"diagnostics": true, "language": strings.Repeat("a", 36)},
		} {
			b := fbBody("site", "hello")
			for k, v := range body {
				b[k] = v
			}
			if r := f.memB.do("POST", "/api/feedback", b); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s: %d %s", name, r.code, r.raw)
			}
		}
		// The text counts characters, not bytes: 5,000 of three bytes each is as long as it may be.
		sendFB(t, f.memB, fbBody("site", strings.Repeat("字", 5000)))
		// The page may be left out.
		b := fbBody("site", "no page")
		delete(b, "page")
		sendFB(t, f.memB, b)
		// A person in no organisation (their own spaces) cannot write to "the organisation".
		tang := a.addUser("tang", pw, "member")
		tang.do("POST", "/api/feedback", fbBody("organisation", "hello")).want(t, 400, "invalid")
		sendFB(t, tang, fbBody("site", "hello from home"))
		// Signed in only, and a token never.
		a.newClient("").do("POST", "/api/feedback", fbBody("site", "hi")).want(t, 401, "")
		rt := f.memB.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "spaces": []string{f.spaceB}}).want(t, 201, "")
		bearer := a.bearer(rt.body["secret"].(string), "")
		bearer.do("POST", "/api/feedback", fbBody("site", "hi")).want(t, 403, "token_scope")
		bearer.do("POST", "/api/feedback/uploads", string(picture(t, 4, 4, pink)), "Content-Type", "application/octet-stream").want(t, 403, "token_scope")
		bearer.do("GET", fbPath+"?to=site", nil).want(t, 403, "token_scope")
	})
}

func TestFeedbackGoesToTheOrganisationTheRequestActsIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.dualB, fbBody("organisation", "from a person of two"))
		if n := len(fbItems(t, f.admB.do("GET", fbPath+"?to=organisation", nil))); n != 1 {
			t.Fatalf("B has %d", n)
		}
		if n := len(fbItems(t, f.admA.do("GET", fbPath+"?to=organisation", nil))); n != 0 {
			t.Fatalf("A has %d", n)
		}
		// In their own home it is not offered.
		f.dual.do("POST", "/api/feedback", fbBody("organisation", "x"), tenantHeader, store.DefaultTenantID).want(t, 400, "invalid")
		_ = id
	})
}

func TestDiagnosticsAreWhatTheServerAndTheClientSayAndOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		plain := sendFB(t, f.memB, fbBody("organisation", "no diagnostics"))
		b := fbBody("organisation", "with diagnostics")
		b["diagnostics"] = true
		b["screen"] = "390x844"
		b["language"] = "zh-CN"
		with := sendFB(t, f.memB, b, "User-Agent", "Mozilla/5.0 (Test) Safari/1")
		d := f.admB.do("GET", fbPath+"/"+with, nil).want(t, 200, "")
		diag, _ := d.body["diagnostics"].(map[string]any)
		if diag["userAgent"] != "Mozilla/5.0 (Test) Safari/1" || diag["screen"] != "390x844" || diag["language"] != "zh-CN" || diag["client"] != nil || len(diag) != 4 {
			t.Fatal(d.raw)
		}
		// The build's version is for site administrators: an organisation's administrators are not told it, so it is
		// stamped only on feedback to the site.
		if _, has := diag["version"]; has || strings.Contains(d.raw, "test-1") {
			t.Fatalf("an organisation's administrator is told the version: %s", d.raw)
		}
		bs := fbBody("site", "site diagnostics")
		bs["diagnostics"] = true
		site := sendFB(t, f.memB, bs, "User-Agent", "Mozilla/5.0 (Test) Safari/1")
		sd := f.root.do("GET", fbPath+"/"+site, nil).want(t, 200, "")
		if sdiag, _ := sd.body["diagnostics"].(map[string]any); sdiag["version"] != "test-1" || len(sdiag) != 5 {
			t.Fatal(sd.raw)
		}
		if d := f.admB.do("GET", fbPath+"/"+plain, nil).want(t, 200, ""); d.body["diagnostics"] != nil {
			t.Fatal(d.raw)
		}
		// A very long user agent is cut.
		b2 := fbBody("organisation", "long agent")
		b2["diagnostics"] = true
		id := sendFB(t, f.memB, b2, "User-Agent", strings.Repeat("u", 900))
		d = f.admB.do("GET", fbPath+"/"+id, nil).want(t, 200, "")
		if ua := d.body["diagnostics"].(map[string]any)["userAgent"].(string); len(ua) != 300 {
			t.Fatalf("the agent is %d long", len(ua))
		}
	})
}

func TestAPersonSendsTenAFeedbackADay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for i := 0; i < 10; i++ {
			sendFB(t, f.memB, fbBody("site", "number"))
			a.clock.Advance(time.Minute)
		}
		r := f.memB.do("POST", "/api/feedback", fbBody("site", "eleven")).want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// Another person is not held by it, and nothing was kept of the refused one.
		sendFB(t, f.memA, fbBody("site", "other person"))
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback`); n != 11 {
			t.Fatalf("%d rows", n)
		}
		// The day rolls: the first of the ten is a day old, so one more is allowed, not two.
		a.clock.Advance(24*time.Hour - 10*time.Minute + time.Second)
		sendFB(t, f.memB, fbBody("site", "next day"))
		f.memB.do("POST", "/api/feedback", fbBody("site", "again")).want(t, 429, "rate_limited")
	})
}

func TestAScreenshotIsUploadedAttachedServedSafelyAndKeptOnlyWithTheFeedback(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		png := picture(t, 6, 6, pink)
		up := uploadShot(f.memB, png).want(t, 201, "")
		if up.body["type"] != "image/png" || up.body["bytes"] != float64(len(png)) || up.body["id"] == "" {
			t.Fatal(up.raw)
		}
		shot := up.body["id"].(string)
		b := fbBody("organisation", "see the picture")
		b["screenshot"] = shot
		id := sendFB(t, f.memB, b)
		// Another person's and a used upload are no upload; a person's own gone is the same.
		b2 := fbBody("organisation", "again")
		b2["screenshot"] = shot
		f.memB.do("POST", "/api/feedback", b2).want(t, 400, "invalid")
		other := uploadShot(f.memA, png).want(t, 201, "").body["id"].(string)
		b3 := fbBody("organisation", "someone else's")
		b3["screenshot"] = other
		f.memB.do("POST", "/api/feedback", b3).want(t, 400, "invalid")

		d := f.admB.do("GET", fbPath+"/"+id, nil).want(t, 200, "")
		if d.body["screenshot"] != fbPath+"/"+id+"/screenshot" {
			t.Fatal(d.raw)
		}
		if l := fbItems(t, f.admB.do("GET", fbPath+"?to=organisation", nil)); l[0]["hasScreenshot"] != true {
			t.Fatalf("%v", l[0])
		}
		img := f.admB.do("GET", fbPath+"/"+id+"/screenshot", nil)
		h := img.resp.Header
		if img.code != 200 || img.raw != string(png) || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
			!strings.HasPrefix(h.Get("Content-Disposition"), "inline") || !strings.Contains(h.Get("Content-Disposition"), "feedback-"+id+".png") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || h.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%d %v", img.code, h)
		}
		// Another organisation's administrator and a member of this one are refused.
		f.admA.do("GET", fbPath+"/"+id+"/screenshot", nil).want(t, 404, "not_found")
		f.memB.do("GET", fbPath+"/"+id+"/screenshot", nil).want(t, 403, "forbidden")
		// Without a screenshot the route is not found.
		plain := sendFB(t, f.memB, fbBody("organisation", "none"))
		f.admB.do("GET", fbPath+"/"+plain+"/screenshot", nil).want(t, 404, "not_found")
		// A JPEG is served as one.
		jid := uploadShot(f.memB, jpegPicture(t)).want(t, 201, "")
		if jid.body["type"] != "image/jpeg" {
			t.Fatal(jid.raw)
		}
		b4 := fbBody("organisation", "jpeg")
		b4["screenshot"] = jid.body["id"]
		jf := sendFB(t, f.memB, b4)
		if r := f.admB.do("GET", fbPath+"/"+jf+"/screenshot", nil); r.resp.Header.Get("Content-Type") != "image/jpeg" || !strings.Contains(r.resp.Header.Get("Content-Disposition"), ".jpg") {
			t.Fatalf("%v", r.resp.Header)
		}
		// The file is on the disk under the server's own name, only while the feedback is kept.
		files, _ := filepath.Glob(filepath.Join(a.dir, "feedback", "*"))
		if len(files) != 3 { // the two kept, and the other person's upload
			t.Fatalf("%v", files)
		}
	})
}

func TestUploadsAreJudgedByTheirBytes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// The body is the image as an octet stream; another type of body is refused before it is read.
		f.memB.do("POST", "/api/feedback/uploads", string(picture(t, 4, 4, pink)), "Content-Type", "image/png").want(t, 415, "")
		f.memB.do("POST", "/api/feedback/uploads", map[string]any{"x": 1}).want(t, 415, "")
		uploadShot(f.memB, gifPicture(t)).want(t, 415, "image_type")
		uploadShot(f.memB, []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")).want(t, 415, "image_type")
		uploadShot(f.memB, []byte("%PDF-1.7 not an image")).want(t, 415, "image_type")
		uploadShot(f.memB, nil).want(t, 415, "image_type")
		// The signature of a PNG over bytes that are not one.
		uploadShot(f.memB, append([]byte("\x89PNG\r\n\x1a\n"), []byte("garbage that is no header")...)).want(t, 422, "image_invalid")
		// Over 2 MiB: refused for its length, before it is read.
		big := append(picture(t, 4, 4, pink), bytes.Repeat([]byte{0}, 2<<20)...)
		r := uploadShot(f.memB, big).want(t, 413, "image_too_large")
		if r.body["limit"] != float64(2<<20) {
			t.Fatal(r.raw)
		}
		// Exactly the limit is allowed.
		ok := picture(t, 4, 4, pink)
		ok = append(ok, bytes.Repeat([]byte{0}, 2<<20-len(ok))...)
		uploadShot(f.memB, ok).want(t, 201, "")
		// Nothing was kept of the refused ones.
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback_uploads`); n != 1 {
			t.Fatalf("%d uploads kept", n)
		}
	})
}

func TestUploadsNoFeedbackHasTakenAreFewAndFade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		png := picture(t, 4, 4, pink)
		var first string
		for i := 0; i < 5; i++ {
			id := uploadShot(f.memB, png).want(t, 201, "").body["id"].(string)
			if first == "" {
				first = id
			}
		}
		r := uploadShot(f.memB, png).want(t, 429, "rate_limited")
		if r.body["error"] != "rate_limited" {
			t.Fatal(r.raw)
		}
		// Another person's are not counted against them.
		uploadShot(f.memA, png).want(t, 201, "")
		// After an hour the person's own old ones go when they upload again, files with them.
		a.clock.Advance(61 * time.Minute)
		uploadShot(f.memB, png).want(t, 201, "")
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback_uploads WHERE user_id = '`+mustUserID(t, a, "mem-b")+`'`); n != 1 {
			t.Fatalf("%d of theirs kept", n)
		}
		if matches, _ := filepath.Glob(filepath.Join(a.dir, "feedback", first+".*")); len(matches) != 0 {
			t.Fatalf("the file of an old upload stayed: %v", matches)
		}
		// And one that is gone is no screenshot.
		b := fbBody("site", "gone")
		b["screenshot"] = first
		f.memB.do("POST", "/api/feedback", b).want(t, 400, "invalid")
	})
}

func TestAnAdministratorClosesFeedbackWithAReplyAndTheSenderIsTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.memB, map[string]any{"to": "organisation", "kind": "question", "text": "How do I export?"})
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "open"}).want(t, 400, "invalid")
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed", "reply": strings.Repeat("r", 2001)}).want(t, 400, "invalid")
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{}).want(t, 400, "invalid")
		f.memB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed"}).want(t, 403, "forbidden")
		if len(fbNotes(t, f.memB, "feedback_reply")) != 0 {
			t.Fatal("told before anything was answered")
		}
		d := f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed", "reply": "  Use Settings > Export.  "}).want(t, 200, "")
		closed, _ := d.body["closed"].(map[string]any)
		by, _ := closed["by"].(map[string]any)
		if d.body["state"] != "closed" || d.body["reply"] != "Use Settings > Export." || closed["at"] == "" || by["username"] != "adm-b" {
			t.Fatal(d.raw)
		}
		notes := fbNotes(t, f.memB, "feedback_reply")
		if len(notes) != 1 || notes[0]["ref"] != id {
			t.Fatalf("%v", notes)
		}
		p, _ := notes[0]["payload"].(map[string]any)
		if p["kind"] != "question" || p["reply"] != "Use Settings > Export." || len(p) != 2 {
			t.Fatalf("%v", p)
		}
		// Closed once; the filters follow it.
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed", "reply": "again"}).want(t, 409, "conflict")
		if n := len(fbItems(t, f.admB.do("GET", fbPath+"?to=organisation&state=open", nil))); n != 0 {
			t.Fatalf("%d open", n)
		}
		l := fbItems(t, f.admB.do("GET", fbPath+"?to=organisation&state=closed", nil))
		if len(l) != 1 || l[0]["replied"] != true || l[0]["state"] != "closed" {
			t.Fatalf("%v", l)
		}
		f.admB.do("GET", fbPath+"?to=organisation&state=pending", nil).want(t, 400, "invalid")
		f.admB.do("GET", fbPath, nil).want(t, 400, "invalid")
		f.admB.do("GET", fbPath+"?to=elsewhere", nil).want(t, 400, "invalid")
		// Closing without a reply tells no one; the audit has both kinds, without the text.
		id2 := sendFB(t, f.memB, fbBody("organisation", "never mind"))
		f.admB.do("PATCH", fbPath+"/"+id2, map[string]any{"state": "closed"}).want(t, 200, "")
		if n := len(fbNotes(t, f.memB, "feedback_reply")); n != 1 {
			t.Fatalf("%d replies", n)
		}
		rows := f.admB.audit(t, "feedback_closed")
		if len(rows) != 2 {
			t.Fatalf("%v", rows)
		}
		sent := f.admB.audit(t, "feedback_sent")
		if len(sent) != 2 {
			t.Fatalf("%v", sent)
		}
		for _, r := range append(rows, sent...) {
			if raw := strings.ToLower(jsonOf(r)); strings.Contains(raw, "export") || strings.Contains(raw, "never mind") {
				t.Fatalf("the audit carries the text: %s", raw)
			}
		}
		d0 := sent[len(sent)-1]["detail"].(map[string]any)
		if d0["to"] != "organisation" || d0["kind"] != "question" || d0["tenant"] != f.tenB || d0["screenshot"] != false || d0["diagnostics"] != false {
			t.Fatalf("%v", d0)
		}
	})
}

func TestTheReadersAreToldAtMostOnceAnHourWithACount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sendFB(t, f.memB, fbBody("organisation", "one"))
		notes := fbNotes(t, f.admB, "feedback_received")
		if len(notes) != 1 {
			t.Fatalf("%v", notes)
		}
		p, _ := notes[0]["payload"].(map[string]any)
		if p["to"] != "organisation" || p["count"] != float64(1) || notes[0]["ref"] != f.tenB {
			t.Fatalf("%v", notes[0])
		}
		// Two more within the hour join the one.
		a.clock.Advance(20 * time.Minute)
		sendFB(t, f.memB, fbBody("organisation", "two"))
		a.clock.Advance(20 * time.Minute)
		sendFB(t, f.memB, fbBody("organisation", "three"))
		notes = fbNotes(t, f.admB, "feedback_received")
		if len(notes) != 1 || notes[0]["payload"].(map[string]any)["count"] != float64(3) {
			t.Fatalf("%v", notes)
		}
		// (the fixture's export of B's space tells its administrator too: only the feedback is counted)
		if notes[0]["read"] != false {
			t.Fatalf("read: %v", notes[0])
		}
		// An hour after the first, a new one.
		a.clock.Advance(21 * time.Minute)
		sendFB(t, f.memB, fbBody("organisation", "four"))
		notes = fbNotes(t, f.admB, "feedback_received")
		if len(notes) != 2 || notes[0]["payload"].(map[string]any)["count"] != float64(1) {
			t.Fatalf("%v", notes)
		}
		// Nobody else is told: not the other organisation's administrator, nor the site's, nor the sender.
		for name, c := range map[string]*client{"A": f.admA, "root": f.root, "sender": f.memB} {
			if n := fbNotes(t, c, "feedback_received"); len(n) != 0 {
				t.Fatalf("%s was told: %v", name, n)
			}
		}
		// The site's own: the site's administrators, with the target in the ref.
		sendFB(t, f.memB, fbBody("site", "to the site"))
		sn := fbNotes(t, f.root, "feedback_received")
		if len(sn) != 1 || sn[0]["ref"] != "site" || sn[0]["payload"].(map[string]any)["to"] != "site" {
			t.Fatalf("%v", sn)
		}
		// An administrator who writes to their own organisation is not told of their own.
		sendFB(t, f.admB, fbBody("organisation", "from the admin"))
		if n := len(fbNotes(t, f.admB, "feedback_received")); n != 2 {
			t.Fatalf("%d", n)
		}
	})
}

func TestTheListIsNewestFirstAndPagedByFifty(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		sender := mustUserID(t, a, "mem-b")
		base := a.clock.Now()
		var ids []string
		for i := 0; i < 120; i++ {
			at := base.Add(time.Duration(i) * time.Second)
			fb := store.Feedback{ID: store.NewFeedbackID(at), UserID: sender, To: store.FeedbackToOrganisation, Tenant: f.tenB, Kind: "idea", Text: "idea", Created: at}
			if i%3 == 0 {
				fb.State = store.FeedbackClosed
			}
			if err := store.InsertFeedback(ctx, a.st.Q(), fb); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, fb.ID)
		}
		var got []string
		cursor := ""
		pages := 0
		for {
			q := fbPath + "?to=organisation"
			if cursor != "" {
				q += "&cursor=" + cursor
			}
			r := f.admB.do("GET", q, nil).want(t, 200, "")
			items := fbItems(t, r)
			if len(items) > 50 {
				t.Fatalf("a page of %d", len(items))
			}
			for _, it := range items {
				got = append(got, it["id"].(string))
			}
			pages++
			next, _ := r.body["next"].(string)
			if next == "" {
				break
			}
			cursor = next
		}
		if pages != 3 || len(got) != 120 {
			t.Fatalf("%d pages, %d items", pages, len(got))
		}
		for i, id := range got {
			if id != ids[119-i] {
				t.Fatalf("item %d is %s, want %s", i, id, ids[119-i])
			}
		}
		// The state filter pages as well.
		open := fbItems(t, f.admB.do("GET", fbPath+"?to=organisation&state=open", nil))
		if len(open) != 50 {
			t.Fatalf("%d open on the first page", len(open))
		}
		for _, it := range open {
			if it["state"] != "open" {
				t.Fatalf("%v", it)
			}
		}
		f.admB.do("GET", fbPath+"?to=organisation&cursor=%25%25", nil).want(t, 400, "invalid")
	})
}

func TestFeedbackFollowsItsFeatureSwitch(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := sendFB(t, f.memB, fbBody("organisation", "before the switch"))
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.feedback", map[string]any{"value": false}).want(t, 200, "")
		r := f.memB.do("POST", "/api/feedback", fbBody("organisation", "after")).want(t, 403, "feature_off")
		if r.body["feature"] != "features.feedback" {
			t.Fatal(r.raw)
		}
		f.memB.do("POST", "/api/feedback", fbBody("site", "after")).want(t, 403, "feature_off")
		uploadShot(f.memB, picture(t, 4, 4, pink)).want(t, 403, "feature_off")
		// What was sent stays readable and answerable.
		f.admB.do("GET", fbPath+"/"+id, nil).want(t, 200, "")
		f.admB.do("PATCH", fbPath+"/"+id, map[string]any{"state": "closed"}).want(t, 200, "")
		// Another organisation is not affected, and the site's switch closes it for all.
		sendFB(t, f.memA, fbBody("organisation", "fine here"))
		f.root.putSetting("features.feedback", false).want(t, 200, "")
		f.memA.do("POST", "/api/feedback", fbBody("organisation", "now off")).want(t, 403, "feature_off")
		f.root.do("GET", fbPath+"?to=site", nil).want(t, 200, "")
		// The feature is listed for the web app, and the address of the public discussion with the settings.
		f.root.putSetting("features.feedback", true).want(t, 200, "")
		s := f.memA.do("GET", "/api/settings", nil).want(t, 200, "")
		if s.body["features"].(map[string]any)["features.feedback"] != true {
			t.Fatal(s.raw)
		}
	})
}

func TestThePublicDiscussionAddressIsTheSitesAndHttpsOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		find := func() any {
			for _, it := range tang.do("GET", "/api/settings", nil).want(t, 200, "").body["settings"].([]any) {
				if m := it.(map[string]any); m["key"] == "feedback.publicUrl" {
					return m["effective"]
				}
			}
			return "missing"
		}
		if find() != "" {
			t.Fatalf("%v", find())
		}
		root.putSetting("feedback.publicUrl", "http://ideas.example/").want(t, 400, "invalid")
		root.putSetting("feedback.publicUrl", "https://ideas.example/petalbook").want(t, 200, "")
		if find() != "https://ideas.example/petalbook" {
			t.Fatalf("%v", find())
		}
	})
}

func TestTheDailyCleanupDeletesOldFeedbackStaleUploadsAndStrayFiles(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		png := picture(t, 4, 4, pink)
		dir := filepath.Join(a.dir, "feedback")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// An item a year and a day old, written as the server writes one (its file under the upload's name).
		oldFile := filepath.Join(dir, "0000OLDSHOT.png")
		if err := os.WriteFile(oldFile, png, 0o600); err != nil {
			t.Fatal(err)
		}
		oldAt := a.clock.Now().Add(-366 * 24 * time.Hour)
		old := store.Feedback{ID: store.NewFeedbackID(oldAt), UserID: mustUserID(t, a, "mem-b"), To: store.FeedbackToOrganisation, Tenant: f.tenB, Kind: "idea", Text: "old", Screenshot: "0000OLDSHOT.png", Created: oldAt}
		if err := store.InsertFeedback(ctx, a.st.Q(), old); err != nil {
			t.Fatal(err)
		}
		// One of 300 days is kept, with its screenshot.
		up := uploadShot(f.memB, png).want(t, 201, "").body["id"].(string)
		b := fbBody("organisation", "recent")
		b["screenshot"] = up
		newID := sendFB(t, f.memB, b)
		newFile := filepath.Join(dir, up+".png")
		if _, err := a.st.Q().Exec(ctx, `UPDATE feedback SET id = ? WHERE id = ?`, store.NewFeedbackID(a.clock.Now().Add(-300*24*time.Hour)), newID); err != nil {
			t.Fatal(err)
		}
		pending := uploadShot(f.memA, png).want(t, 201, "").body["id"].(string)
		pendingFile := filepath.Join(dir, pending+".png")
		a.clock.Advance(2 * time.Hour)
		stray := filepath.Join(dir, "0000000STRAY.png")
		if err := os.WriteFile(stray, png, 0o600); err != nil {
			t.Fatal(err)
		}
		past := a.clock.Now().Add(-2 * time.Hour)
		for _, p := range []string{stray, newFile, oldFile} {
			if err := os.Chtimes(p, past, past); err != nil {
				t.Fatal(err)
			}
		}
		fresh := filepath.Join(dir, "0000000FRESH.png") // a file whose row is being written is left alone
		if err := os.WriteFile(fresh, png, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fresh, a.clock.Now(), a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if err := a.mgr.SweepFeedback(ctx); err != nil {
			t.Fatal(err)
		}
		exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
		if exists(oldFile) || exists(pendingFile) || exists(stray) {
			t.Fatal("a file that should be gone stayed")
		}
		if !exists(newFile) || !exists(fresh) {
			t.Fatal("a file that should stay was deleted")
		}
		f.admB.do("GET", fbPath+"/"+old.ID, nil).want(t, 404, "not_found")
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback_uploads`); n != 0 {
			t.Fatalf("%d uploads left", n)
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback`); n != 1 {
			t.Fatalf("%d items left", n)
		}
	})
}

func TestPurgingAnAccountDeletesItsFeedbackAndScreenshots(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tang := a.addUser("tang", pw, "member")
		keep := a.addUser("keep", pw, "member")
		tangID, keepID := mustUserID(t, a, "tang"), mustUserID(t, a, "keep")
		png := picture(t, 4, 4, pink)
		up := uploadShot(tang, png).want(t, 201, "").body["id"].(string)
		b := fbBody("site", "from tang")
		b["screenshot"] = up
		sendFB(t, tang, b)
		pend := uploadShot(tang, png).want(t, 201, "").body["id"].(string)
		sendFB(t, keep, fbBody("site", "from keep"))
		item := admin.do("DELETE", "/api/users/"+tangID, map[string]any{}).want(t, 200, "").body["id"].(string)
		// While the person waits in the recycle bin, what they sent is not purged yet (they may come back).
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback WHERE user_id = '`+tangID+`'`); n != 1 {
			t.Fatalf("%d", n)
		}
		tok := confirmFor(t, admin, "purge", "items", item)
		admin.do("DELETE", "/api/admin/recycle/"+item+"?confirm="+tok, nil).want(t, 202, "")
		waitPurges(t, a)
		for _, q := range []string{
			`SELECT COUNT(*) FROM feedback WHERE user_id = '` + tangID + `'`,
			`SELECT COUNT(*) FROM feedback_uploads WHERE user_id = '` + tangID + `'`,
		} {
			if n := a.countRows(t, q); n != 0 {
				t.Errorf("%d: %s", n, q)
			}
		}
		for _, id := range []string{up, pend} {
			if m, _ := filepath.Glob(filepath.Join(a.dir, "feedback", id+".*")); len(m) != 0 {
				t.Errorf("the file of %s stayed: %v", id, m)
			}
		}
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback WHERE user_id = '`+keepID+`'`); n != 1 {
			t.Fatalf("another person's feedback: %d", n)
		}
	})
}

func TestUploadsMadeAtOnceByOnePersonStayWithinFive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		png := picture(t, 4, 4, pink)
		const n = 20
		codes := make([]int, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range codes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				codes[i] = uploadShot(f.memB, png).code
			}()
		}
		close(start)
		wg.Wait()
		ok := 0
		for _, c := range codes {
			switch c {
			case 201:
				ok++
			case 429:
			default:
				t.Fatalf("%v", codes)
			}
		}
		rows := a.countRows(t, `SELECT COUNT(*) FROM feedback_uploads WHERE user_id = '`+mustUserID(t, a, "mem-b")+`'`)
		files, _ := filepath.Glob(filepath.Join(a.dir, "feedback", "*.png"))
		if ok != 5 || rows != 5 || len(files) != 5 {
			t.Fatalf("%d accepted, %d rows, %d files: %v", ok, rows, len(files), codes)
		}
	})
}

func TestFeedbackIsRefusedForAnUploadOlderThanAnHour(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		up := uploadShot(f.memB, picture(t, 4, 4, pink)).want(t, 201, "").body["id"].(string)
		a.clock.Advance(61 * time.Minute)
		b := fbBody("organisation", "late")
		b["screenshot"] = up
		f.memB.do("POST", "/api/feedback", b).want(t, 400, "invalid")
		if n := a.countRows(t, `SELECT COUNT(*) FROM feedback`); n != 0 {
			t.Fatalf("%d rows", n)
		}
	})
}
