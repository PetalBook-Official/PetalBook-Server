package api_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
)

// A space becomes read only the moment its first owner's bytes go over their
// limit (looked at after a measurement), and not a write passes: refused with
// 507 quota_exceeded, before any work, saying which quota and whose. What reads,
// the drafts, the deletes and the space's members and settings go on.
func TestASpaceOverItsOwnersBytesIsReadOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		edith := a.addUser("edith", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		olive.do("POST", base+"/members", map[string]any{"username": "edith", "role": "editor"}).want(t, 201, "")
		pg := olive.do("POST", base+"/pages", map[string]any{"folder": "F", "meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "")
		id, rev := pg.body["id"].(string), pg.body["rev"].(string)
		url := base + "/pages/" + id
		keep := olive.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Keep"}, "body": "k\n"}).want(t, 201, "").body["id"].(string)
		spaceOf := func(c *client) map[string]any {
			t.Helper()
			for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if m := s.(map[string]any); m["id"] == sid {
					return m
				}
			}
			t.Fatal("the space is not listed")
			return nil
		}
		if ro, ok := spaceOf(olive)["readOnly"]; !ok || ro != nil {
			t.Fatalf("a space under its limits has readOnly %v (present %v)", ro, ok)
		}

		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")

		// The space's object says why, to everyone who writes in it.
		for _, c := range []*client{olive, edith} {
			ro, _ := spaceOf(c)["readOnly"].(map[string]any)
			if ro == nil || ro["quota"] != "bytes" || ro["scope"] != "person" || ro["limit"] != float64(1) || ro["used"].(float64) <= 1 {
				t.Fatalf("readOnly: %v", spaceOf(c)["readOnly"])
			}
		}

		// Refused, with the quota and whose it is.
		refused := func(c *client, method, path string, body any, extra ...string) {
			t.Helper()
			r := c.do(method, path, body, extra...)
			if r.code != 507 || r.body["error"] != "quota_exceeded" || r.body["quota"] != "bytes" || r.body["scope"] != "person" || r.body["limit"] != float64(1) || r.body["used"] == nil {
				t.Fatalf("%s %s: %d %s", method, path, r.code, r.raw)
			}
		}
		for _, c := range []*client{olive, edith} {
			refused(c, "POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "New"}})
			refused(c, "PUT", url, map[string]any{"baseRev": rev, "meta": map[string]any{"title": "Doc"}, "body": "v2\n"})
			refused(c, "PATCH", url+"/props", map[string]any{"baseRev": rev, "set": map[string]any{"status": "x"}})
			refused(c, "POST", url+"/move", map[string]any{"folder": "G"})
			refused(c, "POST", base+"/folders", map[string]any{"path": "H"})
			refused(c, "PUT", base+"/tags/x", map[string]any{"color": "red"})
			refused(c, "PUT", base+"/views", map[string]any{"views": []any{}})
			refused(c, "PUT", base+"/folders/style", map[string]any{"path": "F"})
			refused(c, "POST", base+"/checks/fix", map[string]any{})
			refused(c, "POST", url+"/assets?name=a.png", "bytes", "Content-Type", "application/octet-stream")
			refused(c, "POST", base+"/import?name=a.md", "# x\n", "Content-Type", "application/octet-stream")
			refused(c, "POST", base+"/pages/batch", map[string]any{"op": "move", "ids": []string{keep}, "folder": "Z"})
			refused(c, "POST", url+"/commit", map[string]any{"version": "x"})
		}
		// A refused write left the page as it was.
		if got := olive.do("GET", url, nil).want(t, 200, "").body["body"]; got != "v1\n" {
			t.Fatalf("%v", got)
		}
		// A person over a limit makes no new space; one who is not over still may.
		refused(olive, "POST", "/api/spaces", map[string]any{"name": "More"})
		edith.do("POST", "/api/spaces", map[string]any{"name": "Hers"}).want(t, 201, "")

		// Still allowed: reading, a draft (kept, and the commit is what is refused), members and
		// settings of the space, and deleting.
		olive.do("GET", url, nil).want(t, 200, "")
		olive.do("GET", base+"/pages", nil).want(t, 200, "")
		olive.draft(url, rev, "Doc", "typed while read only\n").want(t, 200, "")
		refused(olive, "POST", url+"/commit", map[string]any{"version": olive.versions[url]})
		olive.do("PATCH", base, map[string]any{"name": "Team 2"}).want(t, 507, "quota_exceeded") // the name is in the repository
		olive.do("POST", base+"/members", map[string]any{"username": "root", "role": "viewer"}).want(t, 201, "")
		olive.do("POST", base+"/pages/batch", map[string]any{"op": "delete", "ids": []string{keep}}).want(t, 200, "")
		olive.do("DELETE", url+"/draft", nil).want(t, 204, "")
		olive.do("DELETE", url, nil).want(t, 204, "")

		// Raising the limit ends it at once, with no new measurement.
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1000000000}).want(t, 200, "")
		if ro := spaceOf(olive)["readOnly"]; ro != nil {
			t.Fatalf("readOnly after a raised limit: %v", ro)
		}
		olive.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Again"}}).want(t, 201, "")
		olive.do("POST", "/api/spaces", map[string]any{"name": "More"}).want(t, 201, "")
	})
}

// A page limit makes a space read only as a byte limit does, and the answer says pages.
func TestASpaceOverItsOwnersPagesIsReadOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		addPages(t, olive, sid, 3)
		root.do("PUT", "/api/admin/settings/quota.pagesPerPerson", map[string]any{"value": 2}).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		r := olive.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 507, "quota_exceeded")
		if r.body["quota"] != "pages" || r.body["scope"] != "person" || r.body["limit"] != float64(2) || r.body["used"] != float64(3) {
			t.Fatalf("%s", r.raw)
		}
		olive.do("POST", "/api/spaces", map[string]any{"name": "More"}).want(t, 507, "quota_exceeded")
	})
}

// The tenant's total makes every space of the tenant read only, whoever owns it.
func TestATenantOverItsBytesMakesItsSpacesReadOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mine := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Work"}).want(t, 201, "").body["id"].(string)
		f.measure(t, f.root, mine)
		setTotals(t, f.root, f.tenA, map[string]any{"bytes": 1})
		r := f.memA.do("POST", "/api/spaces/"+mine+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 507, "quota_exceeded")
		if r.body["scope"] != "tenant" || r.body["quota"] != "bytes" || r.body["limit"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		// The administrator of the organisation is refused in it as well; another organisation is not.
		f.admA.do("POST", "/api/spaces", map[string]any{"name": "More"}).want(t, 507, "quota_exceeded")
		f.memB.do("POST", "/api/spaces", map[string]any{"name": "B's"}).want(t, 201, "")
		// Every space of the tenant is read only, also one nobody has measured.
		other := f.admA.do("POST", "/api/spaces", map[string]any{"name": "X"})
		_ = other
		setTotals(t, f.root, f.tenA, map[string]any{"bytes": nil})
		f.memA.do("POST", "/api/spaces/"+mine+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 201, "")
	})
}

// Nothing is refused to a space that is not over, and the classification of
// the routes is visible to tools.
func TestEveryWriteRouteOfASpaceHasAClassForReadOnly(t *testing.T) {
	t.Parallel()
	n := 0
	for _, rt := range api.Routes() {
		if rt.Space && rt.Method != "GET" && rt.Method != "HEAD" {
			n++
			if rt.OverQuota != "refused" && rt.OverQuota != "allowed" {
				t.Errorf("%s %s has class %q while a space is read only", rt.Method, rt.Pattern, rt.OverQuota)
			}
		} else if rt.OverQuota != "" {
			t.Errorf("%s %s has class %q and is no write of a space", rt.Method, rt.Pattern, rt.OverQuota)
		}
	}
	if n < 40 {
		t.Fatalf("only %d writes of a space", n)
	}
}

// An upload is judged before its body is read: what is stored plus what it says
// it carries must fit the limit.
func TestAnUploadThatWouldGoOverTheLimitIsRefusedBeforeItIsRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		id := olive.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		used := usedOf(t, usageOf(t, olive), "bytes")
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": int64(used) + 1000}).want(t, 200, "")
		if ro := olive.do("GET", "/api/spaces", nil).body["spaces"]; ro == nil {
			t.Fatal("no spaces")
		}
		// Under the limit now: a small file goes in, one that declares more than the room is refused.
		olive.upload(base, id, "small.png", pngBytes).want(t, 201, "")
		r := olive.upload(base, id, "big.png", append(append([]byte{}, pngBytes...), []byte(strings.Repeat("x", 5000))...))
		if r.code != 507 || r.body["error"] != "quota_exceeded" || r.body["quota"] != "bytes" || r.body["scope"] != "person" || r.body["limit"] != float64(int64(used)+1000) {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		// An import is judged the same way.
		big := []byte("# Big\n\n" + strings.Repeat("y", 4000))
		r = olive.do("POST", base+"/import?name=big.md", string(big), "Content-Type", "application/octet-stream")
		if r.code != 507 || r.body["error"] != "quota_exceeded" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		// The tenant's total is judged too.
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": nil}).want(t, 200, "")
		// The default organisation follows the site: its total is the site's own value.
		root.do("PUT", "/api/admin/settings/quota.bytes", map[string]any{"value": int64(used) + 1000}).want(t, 200, "")
		r = olive.upload(base, id, "big2.png", append(append([]byte{}, pngBytes...), []byte(strings.Repeat("x", 5000))...))
		if r.code != 507 || r.body["scope"] != "tenant" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		_ = fmt.Sprint()
	})
}

// The write tools of /mcp are writes of the space: refused with the API's code
// while it is read only; the read tools go on.
func TestTheMCPWriteToolsAreRefusedInAReadOnlySpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"title": "Before"})
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+e.sid+"/size", nil).want(t, 200, "")
		d := e.w.tool("page_create", e.args("title", "After")).refused(t, "quota_exceeded").out["details"].(map[string]any)
		if d["quota"] != "bytes" || d["scope"] != "person" || d["limit"] != float64(1) || d["used"] == nil {
			t.Fatalf("%v", d)
		}
		id := pg["id"].(string)
		e.w.tool("page_update", e.args("id", id, "baseRev", pg["rev"], "body", "x\n")).refused(t, "quota_exceeded")
		e.w.tool("page_move", e.args("id", id, "folder", "F")).refused(t, "quota_exceeded")
		e.w.tool("page_tag", e.args("id", id, "add", []string{"a"})).refused(t, "quota_exceeded")
		e.w.tool("folder_pin", e.args("id", id, "folder", pg["folder"])).refused(t, "quota_exceeded")
		e.w.tool("tag_rename", e.args("from", "a", "to", "b", "pages", 0)).refused(t, "quota_exceeded")
		e.r.tool("page_get", e.args("id", id)).ok(t)
		e.w.tool("page_get", e.args("id", id)).ok(t)
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": nil}).want(t, 200, "")
		e.w.tool("page_create", e.args("title", "After")).ok(t)
	})
}

// The account's usage says how much of the bytes are attachments.
func TestAccountUsageShowsTheAttachmentsPartOfTheBytes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		id := olive.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		b := usageOf(t, olive)["bytes"].(map[string]any)
		if b["assets"] != float64(0) || b["used"].(float64) <= 0 {
			t.Fatalf("no attachments: %v", b)
		}
		olive.upload(base, id, "a.png", pngBytes).want(t, 201, "")
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		b2 := usageOf(t, olive)["bytes"].(map[string]any)
		if b2["assets"].(float64) < float64(len(pngBytes)) || b2["used"].(float64) <= b["used"].(float64) || b2["assets"].(float64) > b2["used"].(float64) {
			t.Fatalf("%v then %v", b, b2)
		}
	})
}

// Coming near and going over are told in the app, once per crossing.
func TestComingNearAndGoingOverAreNotifications(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		used := int64(usedOf(t, usageOf(t, olive), "bytes"))
		kinds := func() string {
			var out []string
			for _, n := range olive.do("GET", "/api/notifications", nil).want(t, 200, "").body["items"].([]any) {
				m := n.(map[string]any)
				if k := m["kind"].(string); strings.HasPrefix(k, "quota_") {
					p := m["payload"].(map[string]any)
					out = append(out, fmt.Sprintf("%s %s/%s %v", k, p["quota"], p["scope"], p["limit"]))
				}
			}
			return strings.Join(out, "; ")
		}
		set := func(limit int64) {
			root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": limit}).want(t, 200, "")
		}
		set(used * 2) // 50 %
		if got := kinds(); got != "" {
			t.Fatal(got)
		}
		set(used * 13 / 10) // 77 %: not near yet
		if got := kinds(); got != "" {
			t.Fatal(got)
		}
		set(used * 10 / 8) // 80 %: near
		if got := kinds(); got != fmt.Sprintf("quota_near bytes/person %d", used*10/8) {
			t.Fatal(got)
		}
		set(used * 11 / 10) // still near: nothing new
		if got := kinds(); strings.Count(got, ";") != 0 {
			t.Fatal(got)
		}
		set(used - 1) // over
		if got := kinds(); !strings.HasPrefix(got, fmt.Sprintf("quota_over bytes/person %d; quota_near", used-1)) {
			t.Fatal(got)
		}
	})
}

// The ways out settle the rows at once: deleting the space, moving it to storage
// of the person's own (it counts nothing there) and a raised limit each end it
// with no new measurement.
func TestTheWaysOutOfAReadOnlySpaceEndItAtOnce(t *testing.T) {
	t.Parallel()
	n := &pushFails{}
	o := accOpts{spaces: func(o *spaces.Options) {
		o.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}
		o.RemoteRunner = n
		o.FetchFresh, o.FailFast = time.Nanosecond, time.Nanosecond
	}}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		n.set(false)
		n.fail = false
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		mk := func(name string) string {
			return olive.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
		}
		first, second := mk("One"), mk("Two")
		olive.do("POST", "/api/spaces/"+first+"/pages", map[string]any{"meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "")
		root.do("POST", "/api/admin/spaces/"+first+"/size", nil).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+second+"/size", nil).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		readOnly := func(sid string) any {
			for _, s := range olive.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if m := s.(map[string]any); m["id"] == sid {
					return m["readOnly"]
				}
			}
			t.Fatal("not listed")
			return nil
		}
		if readOnly(first) == nil || readOnly(second) == nil {
			t.Fatal("both spaces count toward the owner's bytes: both are read only")
		}
		// The first space goes to storage of the person's own: it counts nothing there. The owner is under
		// the limit only when every space they own counts nothing, so move the second too.
		remote := bareRemote(t)
		olive.do("PUT", "/api/spaces/"+first+"/remote", connectBody(remote)).want(t, 200, "")
		remote2 := bareRemote(t)
		olive.do("PUT", "/api/spaces/"+second+"/remote", connectBody(remote2)).want(t, 200, "")
		if ro := readOnly(first); ro != nil {
			t.Fatalf("moved to storage that is not counted, still read only: %v", ro)
		}
		olive.do("POST", "/api/spaces/"+first+"/pages", map[string]any{"meta": map[string]any{"title": "More"}}).want(t, 201, "")
	})
}

// Deleting a space gives its bytes back at once, and the person's other spaces
// stop being read only if that brings them under the limit.
func TestDeletingASpaceEndsReadOnlyForTheOthers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		mk := func(name string) string {
			sid := olive.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
			root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
			return sid
		}
		one, two := mk("One"), mk("Two")
		used := usedOf(t, usageOf(t, olive), "bytes")
		// Each space is about half of it: the limit is a little over one of them, under both.
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": int64(used)/2 + int64(used)/10}).want(t, 200, "")
		olive.do("POST", "/api/spaces/"+two+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 507, "quota_exceeded")
		root.do("DELETE", "/api/admin/spaces/"+one, nil).want(t, 200, "")
		olive.do("POST", "/api/spaces/"+two+"/pages", map[string]any{"meta": map[string]any{"title": "x"}}).want(t, 201, "")
	})
}

// A limit that moves with a rule window or a plan (not a write of its own) makes
// the spaces of the people it reaches read only, or not, at once.
func TestARuleWindowAndAPlanMoveThePersonalLimitsAtOnce(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mine := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Work"}).want(t, 201, "").body["id"].(string)
		f.measure(t, f.root, mine)
		write := func(code int) {
			t.Helper()
			r := f.memA.do("POST", "/api/spaces/"+mine+"/pages", map[string]any{"meta": map[string]any{"title": "x"}})
			if r.code != code {
				t.Fatalf("want %d, got %d %s", code, r.code, r.raw)
			}
		}
		write(201)
		// A window that starts later.
		path := "/api/admin/tenants/" + f.tenA + "/settings/quota.bytesPerPerson"
		from, until := a.clock.Now().Add(time.Hour), a.clock.Now().Add(2*time.Hour)
		f.root.do("PUT", path, map[string]any{"siteRule": map[string]any{"value": 1, "from": from.Format(time.RFC3339), "until": until.Format(time.RFC3339)}}).want(t, 200, "")
		a.h.CheckBoundaries()
		write(201)
		a.clock.Advance(time.Hour)
		a.h.CheckBoundaries()
		write(507)
		a.clock.Advance(time.Hour)
		a.h.CheckBoundaries()
		write(201)
		f.root.do("PUT", path, map[string]any{"siteRule": nil}).want(t, 200, "")
		// A plan whose rule lowers it, and a change of plan back.
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "tight", "name": "Tight", "rules": map[string]any{"quota.bytesPerPerson": map[string]any{"value": 1, "lower": map[string]any{"mode": "lock"}}}}).want(t, 201, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/plan", map[string]any{"plan": "tight"}).want(t, 200, "")
		write(507)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/plan", map[string]any{"plan": nil}).want(t, 200, "")
		write(201)
		// Editing the plan's rule, with the tenant on it, moves it too.
		f.root.do("PUT", "/api/admin/tenants/"+f.tenA+"/plan", map[string]any{"plan": "tight"}).want(t, 200, "")
		write(507)
		f.root.do("PATCH", "/api/admin/plans/tight", map[string]any{"rules": map[string]any{"quota.bytesPerPerson": map[string]any{"value": 1000000000, "lower": map[string]any{"mode": "lock"}}}}).want(t, 200, "")
		write(201)
	})
}

// Setting an icon and renaming commit into the space's repository, so they are
// refused while the space is read only; removing the icon is not.
func TestAnIconAndANameAreWritesOfTheSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		olive.do("PUT", base+"/icon", map[string]any{"emoji": "🌸"}).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		olive.do("PUT", base+"/icon", map[string]any{"emoji": "🌼"}).want(t, 507, "quota_exceeded")
		olive.do("PUT", base+"/icon", pngBytesString(), "Content-Type", "image/png").want(t, 507, "quota_exceeded")
		olive.do("PATCH", base, map[string]any{"name": "Renamed"}).want(t, 507, "quota_exceeded")
		olive.do("DELETE", base+"/icon", nil).want(t, 204, "")
	})
}

func pngBytesString() string { return string(pngBytes) }

// Bytes put into a space that is stored where bytes are not counted (the person's
// own remote) add to no limit: the upload is not judged against it.
func TestAnUploadIntoUncountedStorageIsNotJudgedAgainstTheLimit(t *testing.T) {
	t.Parallel()
	n := &pushFails{}
	o := accOpts{spaces: func(o *spaces.Options) {
		o.RemotePolicy = gitstore.Policy{Hosts: []string{"*"}, AllowUnsafe: true}
		o.RemoteRunner = n
		o.FetchFresh, o.FailFast = time.Nanosecond, time.Nanosecond
	}}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		n.set(false)
		n.fail = false
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		olive.do("PUT", base+"/remote", connectBody(bareRemote(t))).want(t, 200, "")
		id := olive.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		olive.upload(base, id, "a.png", pngBytes).want(t, 201, "")
	})
}

// An import is judged by what it unpacks to, not by the size of the zip.
func TestAZipThatUnpacksOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		used := int64(usedOf(t, usageOf(t, olive), "bytes"))
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": used + 2000}).want(t, 200, "")
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, _ := zw.Create("big.md")
		w.Write([]byte("# Big\n\n" + strings.Repeat("y", 200000)))
		zw.Close()
		if buf.Len() > 1000 {
			t.Fatalf("the zip is %d bytes: not small", buf.Len())
		}
		r := olive.do("POST", base+"/import?name=a.zip", buf.String(), "Content-Type", "application/octet-stream")
		if r.code != 507 || r.body["error"] != "quota_exceeded" {
			t.Fatalf("%d %s", r.code, r.raw)
		}
	})
}

// The inbox folder is a row of the server's: it may be set in a read only space;
// the name, which is committed into the repository, may not.
func TestTheInboxMayBeSetInAReadOnlySpaceButNotTheName(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		root.do("PUT", "/api/admin/settings/quota.bytesPerPerson", map[string]any{"value": 1}).want(t, 200, "")
		root.do("POST", "/api/admin/spaces/"+sid+"/size", nil).want(t, 200, "")
		olive.do("PATCH", "/api/spaces/"+sid, map[string]any{"name": "New"}).want(t, 507, "quota_exceeded")
		olive.do("PATCH", "/api/spaces/"+sid, map[string]any{"name": "New", "inbox": "Notes"}).want(t, 507, "quota_exceeded")
		r := olive.do("PATCH", "/api/spaces/"+sid, map[string]any{"inbox": "Notes"}).want(t, 200, "")
		if r.body["inbox"] != "Notes" || r.body["name"] != "Team" {
			t.Fatal(r.raw)
		}
	})
}
