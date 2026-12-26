package api_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/store"
)

// The word filter (Core's docs/api.md, "The filter"). Every word here is invented.

// fltFx is a team whose space is on the public site, and the site's administrator, who added the words zzrefuse and
// 违禁示例 (refused), zzflag and 待查示例 (flagged).
type fltFx struct {
	team
	t    *testing.T
	a    *acc
	root *client
}

func newFltFx(t *testing.T, a *acc) *fltFx {
	t.Helper()
	f := &fltFx{t: t, a: a, root: a.setup("kazuha", pw)}
	f.team = newTeam(t, a)
	addWords(t, f.root, "", "refuse", "zzrefuse", "违禁示例")
	addWords(t, f.root, "", "flag", "zzflag", "待查示例")
	goPublic(t, f.owner, f.sid, "handbook", nil)
	return f
}

func (f *fltFx) url(tail string) string { return "/api/spaces/" + f.sid + tail }

func (f *fltFx) get(id string) map[string]any {
	f.t.Helper()
	return f.owner.do("GET", f.url("/pages/"+id), nil).want(f.t, 200, "").body
}

// save writes the page as the editor does, and waits for the rendering.
func (f *fltFx) save(id, title, body string, extra ...any) result {
	f.t.Helper()
	meta := map[string]any{"title": title}
	for i := 0; i+1 < len(extra); i += 2 {
		meta[extra[i].(string)] = extra[i+1]
	}
	r := f.editor.do("PUT", f.url("/pages/"+id), map[string]any{"meta": meta, "body": body, "baseRev": f.get(id)["rev"]}).want(f.t, 200, "")
	f.a.h.WaitPublic()
	return r
}

func (f *fltFx) publishing() map[string]any {
	f.t.Helper()
	return f.owner.do("GET", f.url("/publishing"), nil).want(f.t, 200, "").body
}

func (f *fltFx) wantWithheld(id string, words ...string) {
	f.t.Helper()
	p := f.publishing()
	for _, it := range p["withheld"].([]any) {
		if m := it.(map[string]any); m["id"] == id {
			if got := strings.Join(strs(m["words"]), "|"); got != strings.Join(words, "|") {
				f.t.Fatalf("withheld for %s, want %v", got, words)
			}
			site := f.owner.do("GET", f.url("/pages/"+id+"/sharing"), nil).want(f.t, 200, "").body["site"].(map[string]any)
			if site["on"] != true || site["url"] == "" || len(strs(site["withheld"])) != len(words) {
				f.t.Fatalf("%v", site)
			}
			for _, l := range p["pages"].([]any) {
				if l.(map[string]any)["id"] == id {
					f.t.Fatal("a withheld page is among the public ones")
				}
			}
			return
		}
	}
	if len(words) > 0 {
		f.t.Fatalf("%s is not withheld: %v", id, p["withheld"])
	}
}

func TestAPageWithARefusedWordIsNotMadePublic(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		body := "First line\n\nsome text before ZZrefuse 和违禁示例之后"
		id := mkPage(t, f.owner, f.sid, "Welcome", body, map[string]any{"secret": "zzrefuse"})
		before := f.get(id)["rev"]
		for _, r := range []result{
			f.owner.do("PUT", f.url("/pages/"+id+"/publish"), map[string]any{"publish": true}),
			f.owner.do("PUT", f.url("/pages/"+id+"/sharing"), map[string]any{"who": "anyone", "access": "read", "site": true}),
		} {
			r.want(t, 422, "content_refused")
			if r.body["field"] != "body" || strings.Join(strs(r.body["words"]), "|") != "ZZrefuse|违禁示例" ||
				r.body["message"] != "This text cannot be made public. It contains: ZZrefuse, 违禁示例. Change it and try again." {
				t.Fatal(r.raw)
			}
			pl := r.body["places"].([]any)[0].(map[string]any)
			text, start, end := pl["text"].(string), int(pl["start"].(float64)), int(pl["end"].(float64))
			if len(r.body["places"].([]any)) != 2 || pl["field"] != "body" || pl["word"] != "ZZrefuse" || text[start:end] != "ZZrefuse" {
				t.Fatal(r.raw)
			}
			cur := r.body["current"].(map[string]any)
			if cur["site"].(map[string]any)["on"] != false || cur["general"].(map[string]any)["who"] != "members" {
				t.Fatal(r.raw)
			}
		}
		// Nothing was written: the text, the header and the access are as they were.
		if p := f.get(id); p["rev"] != before || strings.TrimSpace(p["body"].(string)) != body || p["public"] != nil {
			t.Fatalf("%v", p)
		}
		a.wantPage(t, "/p/handbook/welcome", 404)
		// The title, the address and what else is shown.
		for _, c := range []struct {
			title, slug, field string
			extra              map[string]any
		}{{"zzrefuse", "", "title", nil}, {"Fine", "a-zzrefuse-b", "slug", nil}, {"Fine too", "", "field:shown", map[string]any{"shown": "zzrefuse"}}} {
			goPublic(t, f.owner, f.sid, "handbook", map[string]any{"fields": []string{"shown"}})
			id := mkPage(t, f.owner, f.sid, c.title, "text", c.extra)
			req := map[string]any{"publish": true}
			if c.slug != "" {
				req["slug"] = c.slug
			}
			if r := f.owner.do("PUT", f.url("/pages/"+id+"/publish"), req).want(t, 422, "content_refused"); r.body["field"] != c.field {
				t.Fatalf("%s: %s", c.field, r.raw)
			}
		}
		// The text can be corrected, and then it is public.
		f.save(id, "Welcome", "corrected", "secret", "zzrefuse")
		publishPage(t, a, f.owner, f.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
	})
}

func TestASavedVersionWithARefusedWordIsKeptAndNotShown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "fine", nil)
		other := mkPage(t, f.owner, f.sid, "Other", "see [it](Welcome.md \""+id+"\")", nil)
		path := f.owner.do("POST", f.url("/pages/"+id+"/assets?name=pic.png"), "PNG", "Content-Type", "application/octet-stream").want(t, 201, "").body["path"].(string)
		f.save(id, "Welcome", "fine ![pic]("+path+")")
		publishPage(t, a, f.owner, f.sid, id, "")
		publishPage(t, a, f.owner, f.sid, id, "second")
		publishPage(t, a, f.owner, f.sid, other, "")
		goPublic(t, f.owner, f.sid, "handbook", map[string]any{"home": id, "index": true})
		a.h.WaitPublic()
		asset := "/p/handbook/assets/" + strings.TrimPrefix(path, "/assets/")
		a.wantPage(t, asset, 200)
		if !strings.Contains(a.wantPage(t, "/p/handbook/", 200), "fine") || !strings.Contains(a.wantPage(t, "/p/handbook/other", 200), "/p/handbook/second") {
			t.Fatal("the page is not the home page, or not linked")
		}

		// The save goes through and the text is there to the last character.
		bad := "fine ![pic](" + path + ")\n\nnow with zzrefuse, and more text after it"
		r := f.save(id, "Welcome", bad)
		if got := f.get(id); strings.TrimSpace(got["body"].(string)) != bad || got["rev"] != r.body["rev"] {
			t.Fatalf("the text is not what was saved: %v", got["body"])
		}
		nf := a.notFoundBody(t)
		for _, p := range []string{"/p/handbook/second", "/p/handbook/welcome", asset} {
			if a.wantPage(t, p, 404) != nf {
				t.Fatalf("%s answers in another way than what never was", p)
			}
		}
		// Its links are text, it is in no list, and the home page gives way to the list.
		if got := a.wantPage(t, "/p/handbook/other", 200); strings.Contains(got, "/p/handbook/second") || !strings.Contains(got, "it") {
			t.Fatal("a link leads to a withheld page")
		}
		if got := a.wantPage(t, "/p/handbook/", 200); strings.Contains(got, "zzrefuse") || strings.Contains(got, "Welcome") || !strings.Contains(got, "Other") {
			t.Fatal(got)
		}
		if got := a.wantPage(t, "/p/handbook/sitemap.xml", 200); strings.Contains(got, "second") {
			t.Fatal(got)
		}
		f.wantWithheld(id, "zzrefuse")
		if p := f.publishing(); p["withheldCount"] != float64(1) || p["notPublished"] != float64(0) || f.get(id)["public"] == nil {
			t.Fatalf("%v", p)
		}
		// Both owners would be told, once, until it is shown again.
		notes := func() []map[string]any { t.Helper(); return fbNotes(t, f.owner, "publishing_withheld") }
		n := notes()
		if len(n) != 1 || len(fbNotes(t, f.editor, "publishing_withheld")) != 0 {
			t.Fatalf("%v", n)
		}
		if p := n[0]["payload"].(map[string]any); n[0]["ref"] != f.sid || p["page"] != id || p["title"] != "Welcome" || p["space"] != "Team" || p["count"] != float64(1) || strs(p["words"])[0] != "zzrefuse" {
			t.Fatalf("%v", n[0])
		}
		f.save(id, "Welcome", bad+" again")
		if len(notes()) != 1 {
			t.Fatal("told again of a page that was withheld already")
		}
		a.auth.FlushAudit(ctxBG)
		if r := f.root.do("GET", "/api/admin/audit?kind=publishing_withheld", nil).want(t, 200, ""); len(r.body["items"].([]any)) != 1 || !strings.Contains(r.raw, "zzrefuse") {
			t.Fatal(r.raw)
		}
		// Corrected, it has its address again, and nobody else took it.
		f.save(id, "Welcome", "fine again")
		a.wantPage(t, "/p/handbook/second", 200)
		if rec := a.page("/p/handbook/welcome"); rec.Code != 301 {
			t.Fatal(rec.Code)
		}
		if len(f.publishing()["withheld"].([]any)) != 0 {
			t.Fatal("still withheld")
		}
		f.save(id, "Welcome", bad)
		if len(notes()) != 2 {
			t.Fatal("not told when it stopped being shown again")
		}
		// It can always be taken off.
		f.owner.do("PUT", f.url("/pages/"+id+"/publish"), map[string]any{"publish": false}).want(t, 200, "")
		if len(f.publishing()["withheld"].([]any)) != 0 {
			t.Fatal("still listed")
		}
	})
}

// A device's changes and a commit from elsewhere are taken in whole, whatever they say.
func TestNoWriteFailsForARefusedWord(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "fine", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		a.flush(f.sid)
		d := newDevice(t, a, f.editor, "write", f.sid)
		text := d.changes(f.sid, "form=1").texts["Welcome.md"]
		if text == "" {
			t.Fatal("no page")
		}
		body := strings.Replace(text, "fine", "from a phone: 违禁示例 and the rest", 1)
		file := obj{"page": id, "path": "Welcome.md", "content": body, "base": obj{"commit": a.tip(f.sid), "path": "Welcome.md", "blob": gitstore.BlobID([]byte(text))}}
		r := d.apply(f.sid, "chg-w1", file, newFile("AAAAAAAAA2", "Private.md", "zzrefuse")).want(t, 200, "")
		a.h.WaitPublic()
		if got := f.get(id)["body"].(string); !strings.Contains(got, "from a phone: 违禁示例 and the rest") {
			t.Fatalf("%s\n%s", got, r.raw)
		}
		if got := f.get("AAAAAAAAA2")["body"].(string); !strings.Contains(got, "zzrefuse") {
			t.Fatal(got)
		}
		a.wantPage(t, "/p/handbook/welcome", 404)
		f.wantWithheld(id, "违禁示例")
	})
}

func TestAWordAddedLaterTakesNoUnchangedPageDown(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "an innocent zzlater", map[string]any{"note": "zzhidden"})
		other := mkPage(t, f.owner, f.sid, "Other", "text", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		publishPage(t, a, f.owner, f.sid, other, "")
		addWords(t, f.root, "", "refuse", "zzlater", "zzhidden")
		f.save(other, "Other", "changed") // the space is rendered again
		a.wantPage(t, "/p/handbook/welcome", 200)
		// The person who makes it public again is told.
		f.owner.do("PUT", f.url("/pages/"+id+"/publish"), map[string]any{"publish": true}).want(t, 422, "content_refused")
		a.wantPage(t, "/p/handbook/welcome", 200)
		// A new version is looked at.
		f.save(id, "Welcome", "an innocent zzlater, changed", "note", "zzhidden")
		a.wantPage(t, "/p/handbook/welcome", 404)
		// A word that is allowed lifts it at the next rendering of the space.
		addWords(t, f.root, "", "allow", "zzlater")
		f.save(other, "Other", "changed again")
		a.wantPage(t, "/p/handbook/welcome", 200)
		// Showing another field looks at every page again.
		goPublic(t, f.owner, f.sid, "handbook", map[string]any{"fields": []string{"note"}})
		a.h.WaitPublic()
		f.wantWithheld(id, "zzhidden")
		// "Check again" is making it public again, also after the filter was turned off.
		f.root.putSetting("moderation.filter", "off").want(t, 200, "")
		publishPage(t, a, f.owner, f.sid, id, "")
		a.wantPage(t, "/p/handbook/welcome", 200)
	})
}

func TestTheFilterReadsNothingThatIsNotPublic(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		var mu sync.Mutex
		var seen []string
		a.h.WaitPublic() // the title of the site is looked at
		moderation.FilterOf(a.st).Watch(func(x moderation.Text) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, x.Value)
		})
		look := func() string {
			a.h.WaitPublic()
			mu.Lock()
			defer mu.Unlock()
			return strings.Join(seen, "\n")
		}
		// A personal space, a page of a shared space that is not public, one open to anyone with the link, a draft.
		home := f.owner.personalSpace()
		mkPage(t, f.owner, home, "PRIVATE-title", "PRIVATE-body zzrefuse", nil)
		shared := mkPage(t, f.owner, f.sid, "PRIVATE-shared", "PRIVATE-body zzrefuse", nil)
		linked := mkPage(t, f.owner, f.sid, "PRIVATE-linked", "PRIVATE-body zzrefuse", nil)
		f.owner.do("PUT", f.url("/pages/"+linked+"/sharing"), map[string]any{"who": "anyone", "access": "read"}).want(t, 200, "")
		f.save(shared, "PRIVATE-shared", "PRIVATE-body changed zzrefuse")
		public := mkPage(t, f.owner, f.sid, "Public title", "Public body", map[string]any{"hidden": "PRIVATE-field"})
		if got := look(); got != "" {
			t.Fatalf("read before anything was public:\n%s", got)
		}
		publishPage(t, a, f.owner, f.sid, public, "")
		dr := f.owner.do("PUT", f.url("/pages/"+public+"/draft"), map[string]any{"meta": map[string]any{"title": "PRIVATE-draft"}, "body": "PRIVATE-draft zzrefuse", "baseRev": f.get(public)["rev"]})
		if dr.code >= 300 {
			t.Fatal(dr.raw)
		}
		got := look()
		if strings.Contains(got, "PRIVATE") || !strings.Contains(got, "Public body") {
			t.Fatalf("read:\n%s", got)
		}
		a.wantPage(t, "/p/handbook/public-title", 200)
	})
}

func TestThePublicTitleAndAddress(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		id := mkPage(t, f.owner, f.sid, "Welcome", "fine", nil)
		publishPage(t, a, f.owner, f.sid, id, "")
		put := func(c map[string]any) result { return f.owner.do("PUT", f.url("/publishing"), c) }
		if r := put(map[string]any{"site": true, "slug": "handbook", "title": "Our zzrefuse", "fields": []string{}}).want(t, 422, "content_refused"); r.body["field"] != "title" || len(r.body["places"].([]any)) != 1 {
			t.Fatal(r.raw)
		}
		if r := put(map[string]any{"site": true, "slug": "my-zzrefuse", "title": "Team handbook", "fields": []string{}}).want(t, 422, "content_refused"); r.body["field"] != "slug" {
			t.Fatal(r.raw)
		}
		if p := f.publishing()["publish"].(map[string]any); p["title"] != "Team handbook" || p["slug"] != "handbook" {
			t.Fatalf("%v", p)
		}
		if r := f.owner.do("GET", f.url("/publishing/name?name=my-zzrefuse"), nil).want(t, 200, ""); r.body["available"] != false || r.body["reason"] != "refused" {
			t.Fatal(r.raw)
		}
		// One that arrives with a pull is kept in the space and not shown.
		pull := func(title string) {
			t.Helper()
			sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			cfg := *sp.Publish()
			cfg.Title = title
			if _, err := sp.SetPublish(space.Author{}, &cfg); err != nil {
				t.Fatal(err)
			}
			if err := sp.Flush(); err != nil {
				t.Fatal(err)
			}
			a.h.WaitPublic()
		}
		pull("Pulled zzrefuse")
		if got := a.wantPage(t, "/p/handbook/", 200) + a.wantPage(t, "/p/handbook/welcome", 200); strings.Contains(got, "zzrefuse") || !strings.Contains(got, "handbook") {
			t.Fatal(got)
		}
		p := f.publishing()
		if p["publish"].(map[string]any)["title"] != "Pulled zzrefuse" || strings.Join(strs(p["titleWithheld"]), "|") != "zzrefuse" {
			t.Fatalf("%v", p)
		}
		pull("Pulled fine")
		if got := a.wantPage(t, "/p/handbook/", 200); !strings.Contains(got, "Pulled fine") {
			t.Fatal(got)
		}
		if p := f.publishing(); len(strs(p["titleWithheld"])) != 0 {
			t.Fatalf("%v", p)
		}
		// What was set while nothing was public is looked at when it is turned on.
		put(map[string]any{"site": false, "slug": "my-zzrefuse", "title": "", "fields": []string{}}).want(t, 200, "")
		put(map[string]any{"site": true, "slug": "my-zzrefuse", "title": "", "fields": []string{}}).want(t, 422, "content_refused")
	})
}

func TestAnOrganisationsWordsHoldInItsSpacesOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addWords(t, f.admB, f.tenB, "refuse", "zzours")
		page := func(c *client, slug string) result {
			sid := c.do("POST", "/api/spaces", map[string]any{"name": "Notes " + slug}).want(t, 201, "").body["id"].(string)
			goPublic(t, c, sid, slug, nil)
			return c.do("PUT", "/api/spaces/"+sid+"/pages/"+mkPage(t, c, sid, "P", "zzours", nil)+"/publish", map[string]any{"publish": true})
		}
		page(f.admB, "of-b").want(t, 422, "content_refused")
		page(f.admA, "of-a").want(t, 200, "")
		// An organisation may be stricter than the site, never looser.
		f.root.putSetting("moderation.filter", "flag").want(t, 200, "")
		page(f.admB, "of-b2").want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/moderation.filter", map[string]any{"value": "off"}).want(t, 409, "setting_restricted")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/moderation.filter", map[string]any{"value": "refuse"}).want(t, 200, "")
		page(f.admB, "of-b3").want(t, 422, "content_refused")
	})
}

func TestAWithheldPageLeavesGitHubPages(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, true)
		addWords(t, e.admin, "", "refuse", "zzrefuse")
		e.enable(t, e.target(nil))
		id := e.publish(t, "Alpha", "fine")
		e.publish(t, "Beta", "fine")
		there := func() bool { _, ok := e.files()["alpha/index.html"]; return ok }
		eventually(t, "the page", there)
		setBody(t, e, id, "now zzrefuse")
		a.h.WaitPublic()
		eventually(t, "the removal", func() bool { return !there() })
		if _, ok := e.files()["beta/index.html"]; !ok {
			t.Fatal("the other page went too")
		}
		for name, b := range e.files() {
			if strings.Contains(string(b), "zzrefuse") {
				t.Fatalf("%s has the word", name)
			}
		}
	})
}

func TestPagesWithheldTogetherAreOneNotice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(func(o *api.Options) { o.PublishDelay = 0 }), func(t *testing.T, a *acc) {
		f := newFltFx(t, a)
		var ids []string
		for i := range 3 {
			ids = append(ids, mkPage(t, f.owner, f.sid, fmt.Sprintf("Page %d", i), "fine", nil))
			publishPage(t, a, f.owner, f.sid, ids[i], "")
		}
		// Changed by one commit, they are one notice.
		sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			p, err := sp.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sp.Save(space.Author{}, id, p.Rev, p.Meta, "zzrefuse"); err != nil {
				t.Fatal(err)
			}
		}
		if err := sp.Flush(); err != nil {
			t.Fatal(err)
		}
		release()
		a.h.WaitPublic()
		rows, _ := store.PublicPages(ctxBG, a.st.Q(), f.sid)
		for _, r := range rows {
			if r.Matched != "zzrefuse" {
				t.Fatalf("%+v", r)
			}
		}
		n := fbNotes(t, f.owner, "publishing_withheld")
		if len(n) != 1 || n[0]["payload"].(map[string]any)["count"] != float64(3) || n[0]["payload"].(map[string]any)["page"] != ids[0] {
			t.Fatalf("%v", n)
		}
	})
}
