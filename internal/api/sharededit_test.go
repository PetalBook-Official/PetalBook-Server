package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Editing a page by what it is open to (Core's docs/api.md, "Editing a page that
// is shared", "Editing in the space"), over HTTP.

func editGeneral(who string) map[string]any { return map[string]any{"who": who, "access": "edit"} }

// editors opens the page for editing to whom has the link, which otto opened, and
// adds nina, from outside too, by name.
func (f *sharedFx) editors(t *testing.T) (nina *client) {
	t.Helper()
	link, key := linkOf(t, f.mem.do("PUT", f.sharing(f.id), editGeneral("signedIn")).want(t, 200, ""))
	if r := f.otto.openLink(link, key).want(t, 200, ""); r.body["access"] != "edit" {
		t.Fatalf("%s", r.raw)
	}
	nina = f.a.addUser("nina", pw, "member")
	f.add(f.mem, "edit", byName("nina")).want(t, 200, "")
	return nina
}

func (f *sharedFx) onDisk(t *testing.T) string {
	t.Helper()
	return f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "").body["body"].(string)
}

func edited(r result, body string) map[string]any {
	return map[string]any{"baseRev": r.body["rev"], "body": body}
}

var aCode = regexp.MustCompile(`hidden:[A-Za-z0-9_-]+`)

func TestAPersonFromOutsideEditsAPage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		// The two narrow answers first.
		link, key := f.openTo(t, f.id, "anyone")
		guest := a.newClient("203.0.113.30")
		guest.openLink(link, key).want(t, 200, "")
		f.otto.openLink(link, key).want(t, 200, "")
		for _, c := range []*client{guest, f.otto} {
			c.do("PUT", f.shared(""), map[string]any{"baseRev": "x", "body": "y"}).want(t, 403, "no_permission")
		}
		// One of the organisation reads what is open to anyone; who did not open it knows nothing of it.
		f.mate.do("PUT", f.shared(""), map[string]any{"baseRev": "x", "body": "y"}).want(t, 403, "no_permission")
		a.addUser("vera", pw, "member").do("PUT", f.shared(""), map[string]any{"baseRev": "x", "body": "y"}).want(t, 404, "not_found")

		nina := f.editors(t)
		was := f.onDisk(t)
		r := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		n := nina.do("GET", f.shared(""), nil).want(t, 200, "")
		if r.body["access"] != "edit" || r.body["editTitle"] != false || r.body["storeAfter"].(float64) < 5 || n.body["editTitle"] != true || n.body["storeAfter"].(float64) >= 5 {
			t.Fatalf("%s\n%s", r.raw, n.raw)
		}
		body := r.body["body"].(string)
		// A save that changes a word leaves every target as it was, byte for byte.
		s := f.otto.do("PUT", f.shared(""), edited(r, body+"\nMore.\n")).want(t, 200, "")
		if got := f.onDisk(t); got != was+"\nMore.\n" {
			t.Fatalf("saved as\n%s\nwant\n%s", got, was)
		}
		f.wantNoSecrets(t, "the answer of a save", s.raw)
		h, err := a.mgr.Open(ctxBG, mustUser(t, a, "mem-acme"), f.sid)
		if err != nil {
			t.Fatal(err)
		}
		err = h.Space.Flush()
		h.Release()
		if err != nil {
			t.Fatal(err)
		}
		if v := f.mem.do("GET", f.path("/pages/"+f.id), nil).raw; !strings.Contains(v, `"lastEditor":{"name":"otto"`) {
			t.Fatalf("the change has not their name: %s", v)
		}
		// A link moved and copied keeps its target; one that was made up is refused and stored nowhere.
		code := aCode.FindString(body)
		s = f.otto.do("PUT", f.shared(""), edited(s, "[copy]("+code+")\n\n"+body)).want(t, 200, "")
		if got := f.onDisk(t); !strings.HasPrefix(got, "[copy](<Whom we let go.md>") {
			t.Fatalf("%s", got)
		}
		keep := f.onDisk(t)
		for _, bad := range []string{"[x](hidden:AAAAAAAAAAAA)", "![x](/assets/" + f.sibling + "/theirs.png)", "![x](" + f.unused + ")"} {
			r := f.otto.do("PUT", f.shared(""), edited(s, bad+"\n\n"+body)).want(t, 409, "share_reference")
			f.wantNoSecrets(t, "a refused reference", r.raw)
			f.otto.do("PUT", f.shared("/draft"), edited(s, bad+"\n\n"+body)).want(t, 409, "share_reference")
		}
		if f.onDisk(t) != keep {
			t.Fatal("a refused text was stored")
		}
		// The title only by name; no other field by anybody.
		m := edited(s, body)
		m["title"] = "Renamed"
		f.otto.do("PUT", f.shared(""), m).want(t, 403, "no_permission")
		f.otto.do("PUT", f.shared("/draft"), m).want(t, 403, "no_permission")
		s = nina.do("PUT", f.shared(""), m).want(t, 200, "")
		meta := f.mem.do("GET", f.path("/pages/"+f.id), nil).body["meta"].(map[string]any)
		if meta["title"] != "Renamed" || meta["salary"] != "90000" {
			t.Fatalf("%v", meta)
		}

		// An upload, which is theirs to see before the text names it, and nobody else's.
		up := f.otto.do("POST", f.shared("/assets?name=new.png"), "new bytes", "Content-Type", "application/octet-stream").want(t, 201, "")
		path := up.body["path"].(string)
		f.otto.do("GET", f.shared("/files"+path), nil).want(t, 200, "")
		nina.do("GET", f.shared("/files"+path), nil).want(t, 404, "not_found")
		s = f.otto.do("PUT", f.shared(""), edited(s, "![n]("+path+")\n\n"+body)).want(t, 200, "")
		nina.do("GET", f.shared("/files"+path), nil).want(t, 200, "")

		// Taken away: the next request.
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("signedIn")).want(t, 200, "")
		f.otto.do("PUT", f.shared(""), edited(s, body)).want(t, 403, "no_permission")
		nina.do("PUT", f.shared(""), edited(s, body)).want(t, 200, "")
		f.mem.do("DELETE", f.sharing(f.id)+"/people/"+mustUserID(t, a, "nina"), nil).want(t, 200, "")
		nina.do("PUT", f.shared(""), edited(s, body)).want(t, 404, "not_found")
	})
}

// Two people in different paragraphs lose nothing and are asked nothing; the same
// paragraph asks, and so does a base nobody knows. What is answered is hidden.
func TestTwoPeopleOnASharedPage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		f.write(t, f.id, "first\n\nsecond [s](/Personnel/Layoffs/Whom%20we%20let%20go.md)\n\nthird\n", map[string]any{"title": "Plan", "salary": "90000", "tags": []string{"confidential"}})
		was := f.onDisk(t)
		r := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		body := r.body["body"].(string)
		nina.do("PUT", f.shared(""), edited(r, strings.Replace(body, "first", "FIRST", 1))).want(t, 200, "")
		s := f.otto.do("PUT", f.shared(""), edited(r, strings.Replace(body, "third", "THIRD", 1))).want(t, 200, "")
		if s.body["merged"] != true {
			t.Fatalf("not merged: %s", s.raw)
		}
		if got := f.onDisk(t); got != strings.NewReplacer("first", "FIRST", "third", "THIRD").Replace(was) {
			t.Fatalf("%q", got)
		}
		c := f.otto.do("PUT", f.shared(""), edited(r, strings.Replace(body, "first", "Mine", 1))).want(t, 409, "conflict")
		f.wantNoSecrets(t, "a conflict", c.raw)
		if cur := c.body["current"].(map[string]any); !strings.HasPrefix(cur["body"].(string), "FIRST") {
			t.Fatalf("%s", c.raw)
		}
		c = f.otto.do("PUT", f.shared(""), map[string]any{"baseRev": strings.Repeat("0", 64), "body": body}).want(t, 409, "conflict")
		f.wantNoSecrets(t, "a conflict without a base", c.raw)
	})
}

func TestDraftsOfPeopleFromOutside(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.editors(t)
		was := f.onDisk(t)
		r := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		body := r.body["body"].(string)
		d := f.otto.do("PUT", f.shared("/draft"), edited(r, "Mine.\n\n"+body)).want(t, 200, "")
		g := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		f.wantNoSecrets(t, "a page with a draft", g.raw)
		if dr, _ := g.body["draft"].(map[string]any); dr == nil || dr["body"] != "Mine.\n\n"+body || dr["version"] != d.body["version"] || f.onDisk(t) != was {
			t.Fatalf("%s", g.raw)
		}
		if m := f.mem.do("GET", f.shared("/state"), nil).raw; strings.Contains(m, "Mine") {
			t.Fatal(m)
		}
		f.otto.do("POST", f.shared("/commit"), map[string]any{"version": d.body["version"]}).want(t, 200, "")
		if got := f.onDisk(t); got != "Mine.\n\n"+was {
			t.Fatalf("%s", got)
		}
		// Written by itself after a while; but not once the right has ended, and it is kept then.
		r = f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		body = r.body["body"].(string)
		f.otto.do("PUT", f.shared("/draft"), edited(r, "Late. "+body)).want(t, 200, "")
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("signedIn")).want(t, 200, "")
		a.clock.Advance(time.Hour)
		a.drafts.Sweep(ctxBG)
		if strings.HasPrefix(f.onDisk(t), "Late.") {
			t.Fatal("a draft was written after the right ended")
		}
		f.mem.do("PUT", f.sharing(f.id), editGeneral("signedIn")).want(t, 200, "")
		if g := f.otto.do("GET", f.shared(""), nil).want(t, 200, ""); g.body["draft"] == nil {
			t.Fatalf("the draft is gone: %s", g.raw)
		}
		a.clock.Advance(time.Hour)
		a.drafts.Sweep(ctxBG)
		if !strings.HasPrefix(f.onDisk(t), "Late.") {
			t.Fatalf("not written when the right came back: %s", f.onDisk(t))
		}
		r = f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		d = f.otto.do("PUT", f.shared("/draft"), edited(r, "gone")).want(t, 200, "")
		f.otto.do("DELETE", f.shared("/draft?version="+fmt.Sprint(d.body["version"])), nil).want(t, 204, "")
		if g := f.otto.do("GET", f.shared(""), nil).want(t, 200, ""); g.body["draft"] != nil {
			t.Fatalf("%s", g.raw)
		}
	})
}

// The budget of who edits by a link only, at its edge; nobody else has one.
func TestTheBudgetOfAnEditorByALink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		drafts := func(c *client, n int) (refused int, last result) {
			t.Helper()
			r := c.do("GET", f.shared(""), nil).want(t, 200, "")
			var version any
			for i := range n {
				m := edited(r, fmt.Sprintf("%d", i))
				if version != nil {
					m["prev"] = version
				}
				if last = c.do("PUT", f.shared("/draft"), m); last.code == 429 {
					refused++
					continue
				}
				version = last.want(t, 200, "").body["version"]
			}
			return refused, last
		}
		n, last := drafts(f.otto, 13)
		if last.want(t, 429, "link_limit"); n != 1 || last.resp.Header.Get("Retry-After") != "5" {
			t.Fatalf("%d refused, %v", n, last.resp.Header)
		}
		if n, _ := drafts(nina, 20); n != 0 {
			t.Fatal("somebody added by name has a budget")
		}
		f.otto.do("DELETE", f.shared("/draft"), nil).want(t, 204, "")
		saves := func(c *client, n int) (refused int) {
			t.Helper()
			for i := range n {
				r := c.do("GET", f.shared(""), nil).want(t, 200, "")
				if s := c.do("PUT", f.shared(""), edited(r, fmt.Sprintf("%s %d", c.ip, i))); s.code == 429 {
					s.want(t, 429, "link_limit")
					refused++
				} else {
					s.want(t, 200, "")
				}
			}
			return refused
		}
		if n := saves(f.otto, 61); n != 1 {
			t.Fatalf("%d of 61 saves refused, want 1", n)
		}
		if n := saves(nina, 62); n != 0 {
			t.Fatalf("%d saves of a named person refused", n)
		}
		a.clock.Advance(time.Minute)
		if n := saves(f.otto, 1); n != 0 {
			t.Fatal("it does not refill")
		}
	})
}

// Somebody who reads the space edits the one page that lets them, in the space.
func TestAReaderOfTheSpaceEditsOnePageOfIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		p, other := f.path("/pages/"+f.id), f.path("/pages/"+f.sibling)
		r := f.mate.do("GET", p, nil).want(t, 200, "")
		if r.body["pageAccess"] != nil {
			t.Fatalf("%s", r.raw)
		}
		body := func(r result, text string, more map[string]any) map[string]any {
			m := map[string]any{}
			for k, v := range r.body["meta"].(map[string]any) {
				m[k] = v
			}
			for k, v := range more {
				m[k] = v
			}
			return map[string]any{"baseRev": r.body["rev"], "meta": m, "body": text}
		}
		f.mate.do("PUT", p, body(r, "x", nil)).want(t, 403, "no_permission")
		f.mem.do("PUT", f.sharing(f.id), editGeneral("organization")).want(t, 200, "")
		r = f.mate.do("GET", p, nil).want(t, 200, "")
		if fmt.Sprint(r.body["pageAccess"]) != "map[access:edit editTitle:false]" {
			t.Fatalf("%s", r.raw)
		}
		f.mate.do("PUT", p, body(r, "x", map[string]any{"title": "New"})).want(t, 403, "no_permission")
		f.mate.do("PUT", p, body(r, "x", map[string]any{"publish": true})).want(t, 403, "no_permission")
		f.mate.do("PUT", p+"/draft", body(r, "x", map[string]any{"salary": "1"})).want(t, 403, "no_permission")
		s := f.mate.do("PUT", p, body(r, "x", nil)).want(t, 200, "")
		d := f.mate.do("PUT", p+"/draft", body(s, "y", nil)).want(t, 200, "")
		f.mate.do("POST", p+"/commit", map[string]any{"version": d.body["version"]}).want(t, 200, "")
		if f.onDisk(t) != "y" && f.onDisk(t) != "y\n" {
			t.Fatalf("%q", f.onDisk(t))
		}
		f.mate.do("POST", p+"/assets?name=a.png", "bytes", "Content-Type", "application/octet-stream").want(t, 201, "")
		f.add(f.mem, "edit", byName("mate")).want(t, 200, "")
		r = f.mate.do("GET", p, nil).want(t, 200, "")
		f.mate.do("PUT", p, body(r, "z", map[string]any{"title": "New"})).want(t, 200, "")

		o := f.mate.do("GET", other, nil).want(t, 200, "")
		f.mate.do("PUT", other, body(o, "x", nil)).want(t, 403, "no_permission")
		f.mate.do("DELETE", p, nil).want(t, 403, "no_permission")
		f.mate.do("POST", f.path("/pages"), map[string]any{"meta": map[string]any{"title": "N"}, "body": ""}).want(t, 403, "no_permission")
		f.mate.do("GET", f.shared(""), nil).want(t, 200, "")
		if v := f.mem.do("GET", f.path("/pages/"+f.id), nil); v.body["pageAccess"] != nil {
			t.Fatalf("a writer is told: %s", v.raw)
		}
	})
}

// A lock is no right: whoever the page lets edit unlocks it and locks it, and text that
// was typed before is taken on a locked page. Without an account nobody unlocks it.
func TestALockedPageThatIsShared(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		first := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		text := first.body["body"].(string)
		was := f.onDisk(t)
		onDisk := func() any {
			return f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "").body["meta"].(map[string]any)["page_locked"]
		}
		if first.body["locked"] != nil {
			t.Fatalf("%s", first.raw)
		}
		r := nina.do("PUT", f.shared("/lock"), map[string]any{"locked": true}).want(t, 200, "")
		if r.body["locked"] != true || r.body["access"] != "edit" || onDisk() != true || f.onDisk(t) != was {
			t.Fatalf("%s", r.raw)
		}
		f.wantNoSecrets(t, "the answer of a lock", r.raw)
		// Typed before the lock was known: saved, and the page stays locked.
		f.otto.do("PUT", f.shared(""), edited(first, text+"\nMore.\n")).want(t, 200, "")
		if f.onDisk(t) != was+"\nMore.\n" || onDisk() != true {
			t.Fatalf("%v %q", onDisk(), f.onDisk(t))
		}
		for _, bad := range []any{map[string]any{}, map[string]any{"locked": nil}} {
			f.otto.do("PUT", f.shared("/lock"), bad).want(t, 400, "invalid")
		}
		r = f.otto.do("PUT", f.shared("/lock"), map[string]any{"locked": false}).want(t, 200, "")
		if r.body["locked"] != nil || onDisk() != nil || f.onDisk(t) != was+"\nMore.\n" {
			t.Fatalf("%s", r.raw)
		}

		// A guest is told and cannot change it; who only reads is told nothing of it.
		f.guestEdit(t, true)
		link, key := linkOf(t, f.mem.do("PUT", f.sharing(f.id), editGeneral("anyone")).want(t, 200, ""))
		guest := a.newClient("203.0.113.30")
		guest.openLink(link, key).want(t, 200, "")
		nina.do("PUT", f.shared("/lock"), map[string]any{"locked": true}).want(t, 200, "")
		if r := guest.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["access"] != "edit" || r.body["locked"] != true {
			t.Fatalf("%s", r.raw)
		}
		guest.do("PUT", f.shared("/lock"), map[string]any{"locked": false}).want(t, 403, "no_permission")
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("anyone")).want(t, 200, "")
		if r := guest.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["access"] != "read" || r.body["locked"] != nil {
			t.Fatalf("%s", r.raw)
		}
		guest.do("PUT", f.shared("/lock"), map[string]any{"locked": false}).want(t, 403, "no_permission")
		if onDisk() != true {
			t.Fatal("somebody who may not write unlocked the page")
		}
	})
}

// In the space the header of the one page somebody may edit takes the lock, and nothing else.
func TestAReaderOfTheSpaceUnlocksTheirPage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		f.mem.do("PUT", f.sharing(f.id), editGeneral("organization")).want(t, 200, "")
		p := f.path("/pages/" + f.id)
		r := f.mate.do("GET", p, nil).want(t, 200, "")
		for _, c := range []struct {
			value any
			want  int
		}{{true, 200}, {"yes", 403}, {map[string]any{"a": 1}, 403}, {false, 200}} {
			meta := r.body["meta"].(map[string]any)
			meta["page_locked"] = c.value
			s := f.mate.do("PUT", p, map[string]any{"baseRev": r.body["rev"], "meta": meta, "body": r.body["body"]})
			if s.code != c.want {
				t.Fatalf("%v: %d %s", c.value, s.code, s.raw)
			}
			if c.want == 200 {
				r = f.mate.do("GET", p, nil).want(t, 200, "")
			}
		}
	})
}

// Nobody from outside fills the last tenth of a quota, which would make the space
// read only for its members.
func TestPeopleFromOutsideStopBeforeAQuota(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		f := newSharedFx(t, a)
		nina := f.editors(t)
		const limit = 1 << 20
		f.root.do("PUT", "/api/admin/tenants/"+f.id0()+"/settings/quota.bytes", map[string]any{"value": limit}).want(t, 200, "")
		r := nina.do("GET", f.shared(""), nil).want(t, 200, "")
		if r.body["access"] != "edit" {
			t.Fatalf("%s", r.raw)
		}
		big := strings.Repeat("words ", limit*92/100/6)
		nina.do("PUT", f.shared(""), edited(r, big)).want(t, 507, "quota_exceeded")
		nina.do("POST", f.shared("/assets?name=big.bin"), big, "Content-Type", "application/octet-stream").want(t, 507, "quota_exceeded")
		m := f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "")
		f.mem.do("PUT", f.path("/pages/"+f.id), map[string]any{"baseRev": m.body["rev"], "meta": m.body["meta"], "body": big}).want(t, 200, "")
	})
}

// The largest file of somebody from outside is what the organisation of the page allows: not what their own allows, and
// a limit of their own only where it is lower.
func TestTheLargestFileOfAPersonFromOutside(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "attachments.types", []string{"*"})
		f := newSharedFx(t, a)
		nina := f.editors(t)
		site := func(m map[string]any) {
			t.Helper()
			f.root.do("PUT", "/api/admin/settings/files.maxBytes", m).want(t, 200, "")
		}
		own := func(v any) {
			t.Helper()
			f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "nina"), map[string]any{"quota": map[string]any{"fileBytes": v}}).want(t, 200, "")
		}
		n := 0
		limit := func(c *client, want int) {
			t.Helper()
			if got := c.do("GET", f.shared(""), nil).want(t, 200, "").body["maxUpload"]; got != float64(want) {
				t.Fatalf("maxUpload %v, want %d", got, want)
			}
			n++
			put := func(size int) result {
				return c.do("POST", f.shared(fmt.Sprintf("/assets?name=f%d-%d.bin", n, size)), strings.Repeat("x", size), "Content-Type", "application/octet-stream")
			}
			if r := put(want+1).want(t, 413, "file_too_large"); r.body["limit"] != float64(want) {
				t.Fatal(r.raw)
			}
			put(want).want(t, 201, "")
		}
		site(map[string]any{"value": 8000})
		limit(nina, 8000)
		// The organisation's, below the site's, which is what holds in nina's own.
		setFileLimit(t, f.root, f.id0(), 3000).want(t, 200, "")
		limit(nina, 3000)
		limit(f.otto, 3000)
		// One of their own that is larger, by the site's administrator: for their own spaces, not for this one.
		own(6000)
		if got := nina.do("GET", "/api/meta", nil).want(t, 200, "").body["maxUpload"]; got != float64(6000) {
			t.Fatalf("maxUpload in their own %v", got)
		}
		limit(nina, 3000)
		own(2000)
		limit(nina, 2000)
		// The page itself is a file too, and so is a draft, also one that waits while the limit is lowered.
		r := nina.do("GET", f.shared(""), nil).want(t, 200, "")
		if r := nina.do("PUT", f.shared(""), edited(r, strings.Repeat("w", 2100))).want(t, 413, "file_too_large"); r.body["limit"] != float64(2000) {
			t.Fatal(r.raw)
		}
		nina.do("PUT", f.shared("/draft"), edited(r, strings.Repeat("w", 2100))).want(t, 413, "file_too_large")
		was := f.onDisk(t)
		d := nina.do("PUT", f.shared("/draft"), edited(r, strings.Repeat("w", 1700))).want(t, 200, "")
		setFileLimit(t, f.root, f.id0(), 1500).want(t, 200, "")
		nina.do("POST", f.shared("/commit"), map[string]any{"version": d.body["version"]}).want(t, 413, "file_too_large")
		if f.onDisk(t) != was {
			t.Fatal("a draft over the limit was written")
		}
		// Who only reads is told no limit.
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("signedIn")).want(t, 200, "")
		if got, there := f.otto.do("GET", f.shared(""), nil).want(t, 200, "").body["maxUpload"]; there {
			t.Fatalf("maxUpload of a reader %v", got)
		}
	})
}

// A body that two readers take differently is refused by the first: what is saved is what was checked.
func TestAReaderOfTheSpaceSavesNothingUnchecked(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		f.mem.do("PUT", f.sharing(f.id), editGeneral("organization")).want(t, 200, "")
		p := f.path("/pages/" + f.id)
		was := f.mate.do("GET", p, nil).want(t, 200, "")
		raw, err := json.Marshal(map[string]any{"baseRev": was.body["rev"], "body": "x", "meta": map[string]any{"title": "Taken over", "salary": "1", "publish": true}})
		if err != nil {
			t.Fatal(err)
		}
		f.mate.do("PUT", p, string(raw)).want(t, 403, "no_permission")
		for _, tail := range []string{"}", "]", " }", "{}", "x"} {
			for _, at := range []string{p, p + "/draft"} {
				f.mate.do("PUT", at, string(raw)+tail).want(t, 400, "invalid")
			}
		}
		f.mate.do("PUT", p, `{"baseRev":"x","body":"y"}`).want(t, 400, "invalid")
		if now := f.mem.do("GET", p, nil).want(t, 200, ""); now.body["rev"] != was.body["rev"] {
			t.Fatalf("%s", now.raw)
		}
	})
}

// What an editor cut from the page and saved goes back in: an undo, or a paste further down.
func TestAnEditorPutsBackWhatTheyCut(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		was := f.onDisk(t)
		r := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		body := r.body["body"].(string)
		s := f.otto.do("PUT", f.shared(""), edited(r, "all cut")).want(t, 200, "")
		// By way of a draft the server writes itself, too.
		f.otto.do("PUT", f.shared("/draft"), edited(s, "cut again")).want(t, 200, "")
		a.clock.Advance(time.Hour)
		a.drafts.Sweep(ctxBG)
		if got := f.onDisk(t); got != "cut again" {
			t.Fatalf("%q", got)
		}
		s = f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		d := f.otto.do("PUT", f.shared("/draft"), edited(s, body+"\nMore.\n")).want(t, 200, "")
		f.wantNoSecrets(t, "a draft", d.raw)
		s = f.otto.do("POST", f.shared("/commit"), map[string]any{"version": d.body["version"]}).want(t, 200, "")
		f.wantNoSecrets(t, "a page put back", s.raw)
		got := f.onDisk(t)
		for _, want := range []string{"Whom we let go.md", "[all](", "[app](/s/" + f.sid + "/p/" + f.sibling + ")", f.used, "More."} {
			if !strings.Contains(got, want) && !strings.Contains(got, strings.ReplaceAll(want, " ", "%20")) {
				t.Fatalf("no %s in\n%s\nit was\n%s", want, got, was)
			}
		}
		if strings.Contains(got, "hidden:") {
			t.Fatalf("%s", got)
		}
		// Only what this person was given of this page.
		f.write(t, f.id, "nothing", map[string]any{"title": "Plan", "salary": "90000", "tags": []string{"confidential"}})
		s = nina.do("GET", f.shared(""), nil).want(t, 200, "")
		nina.do("PUT", f.shared(""), edited(s, body)).want(t, 409, "share_reference")
	})
}

// midway is a body of which the second half waits for something to happen.
type midway struct {
	halves [2]string
	then   func()
	n      int
}

func (m *midway) Read(p []byte) (int, error) {
	for m.n < 2 {
		if m.halves[m.n] != "" {
			n := copy(p, m.halves[m.n])
			m.halves[m.n] = m.halves[m.n][n:]
			return n, nil
		}
		if m.n++; m.n == 1 {
			m.then()
		}
	}
	return 0, io.EOF
}

// A right that ends while the text or the file still arrives is not used by it.
func TestARightThatEndsWhileTheBodyArrives(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("signedIn")).want(t, 200, "") // who edits does by name
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		id, mate := mustUserID(t, a, "nina"), mustUserID(t, a, "mate")
		was, inSpace := f.onDisk(t), f.path("/pages/"+f.id)
		for _, c := range []struct {
			who          *client
			user, method string
			path         string
			code         int
			word         string
		}{
			{nina, id, "PUT", f.shared(""), 404, "not_found"},
			{nina, id, "PUT", f.shared("/draft"), 404, "not_found"},
			{nina, id, "POST", f.shared("/assets?name=late.png"), 404, "not_found"},
			{f.mate, mate, "PUT", inSpace, 403, "no_permission"},
			{f.mate, mate, "PUT", inSpace + "/draft", 403, "no_permission"},
			{f.mate, mate, "POST", inSpace + "/assets?name=late.png", 403, "no_permission"},
		} {
			name := "nina"
			if c.who == f.mate {
				name = "mate"
			}
			f.add(f.mem, "edit", byName(name)).want(t, 200, "")
			get := f.shared("")
			if c.who == f.mate {
				get = inSpace
			}
			r := c.who.do("GET", get, nil).want(t, 200, "")
			m := edited(r, "Late.")
			if c.who == f.mate {
				m["meta"] = r.body["meta"]
			}
			raw, _ := json.Marshal(m)
			kind := "application/json"
			if c.method == "POST" {
				raw, kind = []byte("late bytes of a file"), "application/octet-stream"
			}
			body := &midway{halves: [2]string{string(raw[:10]), string(raw[10:])}, then: func() {
				f.mem.do("DELETE", f.sharing(f.id)+"/people/"+c.user, nil).want(t, 200, "")
			}}
			if r := c.who.do(c.method, c.path, body, "Content-Type", kind); r.code != c.code || r.body["error"] != c.word {
				t.Errorf("%s %s: %d %s", c.method, c.path, r.code, r.raw)
			}
		}
		if f.onDisk(t) != was {
			t.Fatal("the late text was written")
		}
	})
}
