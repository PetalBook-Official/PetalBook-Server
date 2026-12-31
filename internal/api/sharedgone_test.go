package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The text somebody had not saved of a shared page that is gone (Core's docs/api.md,
// "A shared page that is gone"), and what a refusal over a quota tells people who
// have not the space.

// typed stores a draft on the shared page and returns its version.
func (f *sharedFx) typed(t *testing.T, c *client, more map[string]any) string {
	t.Helper()
	r := c.do("GET", f.shared(""), nil).want(t, 200, "")
	m := edited(r, "only here\n\n"+r.body["body"].(string))
	for k, v := range more {
		m[k] = v
	}
	return c.do("PUT", f.shared("/draft"), m).want(t, 200, "").body["version"].(string)
}

func (f *sharedFx) wantNothing(t *testing.T, what string, c *client) {
	t.Helper()
	never := c.do("GET", sharedPath(f.sid, "01JZZZZZZZ", ""), nil).want(t, 404, "not_found")
	if r := c.do("GET", f.shared(""), nil).want(t, 404, "not_found"); r.raw != never.raw {
		t.Errorf("%s: %s, and of a page that never was %s", what, r.raw, never.raw)
	}
	c.do("DELETE", f.shared("/draft"), nil).want(t, 404, "not_found")
}

func (f *sharedFx) wantKept(t *testing.T, what string, c *client, title string) string {
	t.Helper()
	r := c.do("GET", f.shared(""), nil).want(t, 404, "not_found")
	d, _ := r.body["draft"].(map[string]any)
	if d == nil {
		t.Fatalf("%s: %s", what, r.raw)
	}
	if !strings.HasPrefix(d["body"].(string), "only here\n") || d["title"] != title || d["stale"] != true || len(r.body) != 3 {
		t.Errorf("%s: %s", what, r.raw)
	}
	f.wantNoSecrets(t, what, r.raw)
	if title == "" && strings.Contains(r.raw, "Plan") {
		t.Errorf("%s has the page's title: %s", what, r.raw)
	}
	return d["version"].(string)
}

func TestASharedPageThatIsGoneGivesItsEditorsTheirText(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		nina := f.editors(t)
		link, key := linkOf(t, f.mem.do("GET", f.sharing(f.id), nil))
		vera := a.addUser("vera", pw, "member") // has the link and typed nothing
		vera.openLink(link, key).want(t, 200, "")
		f.typed(t, f.otto, nil)
		f.typed(t, nina, map[string]any{"title": "My own"})

		gone := f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "")
		if gone.raw != "" {
			t.Fatalf("who deletes is told %s", gone.raw)
		}
		f.wantNothing(t, "who typed nothing", vera)
		f.wantNothing(t, "nobody signed in", a.newClient("203.0.113.31"))
		f.wantNothing(t, "who never had it", a.addUser("wanda", pw, "member"))
		v := f.wantKept(t, "by the link", f.otto, "")
		f.wantKept(t, "by name", nina, "My own")
		for _, tail := range []string{"/state", "/files" + f.used} {
			if r := f.otto.do("GET", f.shared(tail), nil).want(t, 404, "not_found"); strings.Contains(r.raw, "draft") {
				t.Errorf("%s: %s", tail, r.raw)
			}
		}
		f.otto.do("PUT", f.shared("/draft"), map[string]any{"baseRev": "x", "body": "y"}).want(t, 404, "not_found")
		f.otto.do("POST", f.shared("/commit"), map[string]any{"version": v}).want(t, 404, "not_found")

		// While the space is away or closed there is nothing, and then it is there again.
		f.root.do("POST", "/api/admin/spaces/"+f.sid+"/disable", nil).want(t, 204, "")
		f.wantNothing(t, "a disabled space", f.otto)
		f.root.do("POST", "/api/admin/spaces/"+f.sid+"/enable", nil).want(t, 204, "")
		f.wantKept(t, "enabled again", f.otto, "")

		// It ends as the draft of a page does.
		f.otto.do("DELETE", f.shared("/draft?version=another"), nil).want(t, 404, "not_found")
		f.wantKept(t, "after another version", f.otto, "")
		f.otto.do("DELETE", f.shared("/draft?version="+v), nil).want(t, 204, "")
		f.wantNothing(t, "after they gave it up", f.otto)
		f.wantKept(t, "the other one's", nina, "My own")
	})
}

// Who had the page no more when it was deleted has nothing, their own text included,
// as by the link of a space.
func TestAPageThatWasTakenAwayBeforeItWasDeletedGivesNothing(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	nina := f.editors(t)
	ottoID := mustUserID(t, a, "otto")
	page := func() { // another page with the sharing of the first
		f.id = f.mem.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": "Plan"}, "body": "x"}).want(t, 201, "").body["id"].(string)
		link, key := linkOf(t, f.mem.do("PUT", f.sharing(f.id), editGeneral("signedIn")).want(t, 200, ""))
		f.otto.openLink(link, key).want(t, 200, "")
		f.add(f.mem, "edit", byName("nina")).want(t, 200, "")
	}
	for name, c := range map[string]struct {
		c   *client
		end func()
	}{
		"the link withdrawn": {f.otto, func() { f.openTo(t, f.id, "organization") }},
		"a new link":         {f.otto, func() { f.mem.do("POST", f.sharing(f.id)+"/link/renew", nil).want(t, 200, "") }},
		"blocked":            {f.otto, func() { f.mem.do("PUT", f.sharing(f.id)+"/blocked/"+ottoID, nil).want(t, 204, "") }},
		"given up":           {f.otto, func() { f.otto.do("DELETE", f.shared("/me"), nil).want(t, 204, "") }},
		"their name off": {nina, func() {
			f.mem.do("DELETE", f.sharing(f.id)+"/people/"+mustUserID(t, a, "nina"), nil).want(t, 200, "")
		}},
	} {
		page()
		f.typed(t, c.c, nil)
		c.end()
		f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "")
		f.wantNothing(t, name, c.c)
	}

	// What was said of the page's first end does not count at its second.
	page()
	f.typed(t, f.otto, nil)
	del := func() { f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "") }
	del()
	f.wantKept(t, "deleted once", f.otto, "")
	newDevice(t, a, f.mem, "write", f.sid).apply(f.sid, "chg-1", newFile(f.id, "Plan again.md", "back")).want(t, 200, "")
	f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "")
	f.wantNothing(t, "back, for members", f.otto)
	del()
	f.wantNothing(t, "deleted again", f.otto)
}

// One of the organisation who had the page through it: until they leave. A page that went without the server's
// doing keeps its sharing, and gives the text the same way.
func TestTheTextOfAPageThatIsGoneInTheOrganization(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.mem.do("PUT", f.sharing(f.id), editGeneral("organization")).want(t, 200, "")
		f.typed(t, f.mate, nil)
		h, err := a.mgr.Open(ctxBG, mustUser(t, a, "mem-acme"), f.sid)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Space.Delete(space.Author{Name: "x", Email: "x@example.com"}, f.id); err != nil {
			t.Fatal(err)
		}
		h.Release()
		f.wantKept(t, "a page that a pull took", f.mate, "")
		f.wantNothing(t, "an outsider", f.otto)

		// Deleted by the server, another.
		f.id = f.mem.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": "Plan"}, "body": "x"}).want(t, 201, "").body["id"].(string)
		f.mem.do("PUT", f.sharing(f.id), editGeneral("organization")).want(t, 200, "")
		f.typed(t, f.mate, nil)
		f.mem.do("DELETE", f.path("/pages/"+f.id), nil).want(t, 204, "")
		f.wantKept(t, "deleted", f.mate, "")
		f.root.do("DELETE", "/api/admin/tenants/"+f.id0()+"/members/"+mustUserID(t, a, "mate"), nil)
		f.wantNothing(t, "who left", f.mate)
	})
}

// People who have not the space are told that nothing fits, and no number of the organisation.
func TestAQuotaTellsNoNumbersToPeopleWithoutTheSpace(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	a.setSetting(t, "attachments.types", []string{"*"})
	f := newSharedFx(t, a)
	nina := f.editors(t)
	link, key := f.openByLink(t, "edit")
	vera := a.addUser("vera", pw, "member")
	vera.openLink(link, key).want(t, 200, "")
	quiet := func(what string, r result) {
		t.Helper()
		r.want(t, 507, "quota_exceeded")
		if len(r.body) != 2 || strings.ContainsAny(r.raw, "0123456789") {
			t.Errorf("%s: %s", what, r.raw)
		}
	}
	page := func(c *client) result {
		return c.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": "N"}, "body": "x"})
	}
	up := func(c *client, path string) result {
		return c.do("POST", path+"/assets?name=a.bin", strings.Repeat("x", 4000), "Content-Type", "application/octet-stream")
	}
	r := nina.do("GET", f.shared(""), nil).want(t, 200, "")
	o := f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
	const limit = 1 << 20
	f.root.do("PUT", "/api/admin/tenants/"+f.id0()+"/settings/quota.bytes", map[string]any{"value": limit}).want(t, 200, "")
	for _, percent := range []int64{95, 120} { // nearly full for people from outside; read only for everybody
		if _, err := a.st.RecordMeasurement(ctxBG, f.sid, store.Measurement{Bytes: limit * percent / 100, Pages: 3, HavePages: true, At: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		f.root.do("PUT", "/api/admin/tenants/"+f.id0()+"/settings/quota.bytes", map[string]any{"value": limit - percent}).want(t, 200, "")
		for name, c := range map[string]*client{"by the page's link": f.otto, "by name": nina} {
			base := o
			if c == nina {
				base = r
			}
			quiet(name+", an upload", up(c, f.shared("")))
			quiet(name+", a save", c.do("PUT", f.shared(""), edited(base, "x")))
		}
		quiet("by the space's link, a page", page(vera))
		quiet("by the space's link, an upload", up(vera, f.path("/pages/"+f.id)))
	}
	if m := page(f.mem).want(t, http.StatusInsufficientStorage, "quota_exceeded"); fmt.Sprintf("%.0f %v %v", m.body["limit"], m.body["quota"], m.body["scope"]) != "1048456 bytes tenant" || m.body["used"] == nil {
		t.Errorf("a member: %s", m.raw)
	}
}

// Nor of the site, whose limit on spaces that are only here is another refusal.
func TestAFullSpaceTellsNoNumbersToPeopleWithoutIt(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	a.setSetting(t, "attachments.types", []string{"*"})
	f := newSharedFx(t, a)
	link, key := f.openByLink(t, "edit")
	f.otto.openLink(link, key).want(t, 200, "")
	f.root.do("PUT", "/api/admin/settings/storage.localSpaces.maxBytes", map[string]any{"value": 1 << 20}).want(t, 200, "")
	up := func(c *client) result {
		return c.do("POST", f.path("/pages/"+f.id+"/assets?name=a.bin"), strings.Repeat("x", 1_500_000), "Content-Type", "application/octet-stream").want(t, 507, "space_full")
	}
	if r := up(f.otto); strings.ContainsAny(r.raw, "0123456789") {
		t.Errorf("%s", r.raw)
	}
	if r := up(f.mem); !strings.Contains(r.raw, "1048576") {
		t.Errorf("a member: %s", r.raw)
	}
}
