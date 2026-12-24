package api_test

import (
	"fmt"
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

// Nobody from outside fills the last tenth of a quota, which would make the space
// read only for its members.
func TestPeopleFromOutsideStopBeforeAQuota(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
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
