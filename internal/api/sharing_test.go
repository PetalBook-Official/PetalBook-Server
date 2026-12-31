package api_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store/storetest"
)

// shareOrg is an organisation with its administrator, a member who owns the
// space sid, and another member, mate, who is in no space.
type shareOrg struct {
	orgFx
	a    *acc
	root *client
	mate *client
}

func newShareOrg(t *testing.T, a *acc) shareOrg {
	t.Helper()
	root := a.setup("root", pw)
	f := shareOrg{orgFx: newOrgFx(t, a, root, "acme"), a: a, root: root}
	f.mate = f.join(t, "mate", "member")
	return f
}

func (f shareOrg) join(t *testing.T, username, role string) *client {
	t.Helper()
	inv := f.adm.do("POST", "/api/invites", map[string]any{"role": role}).want(t, 201, "").body["token"].(string)
	c := f.a.newClient("")
	c.do("POST", "/api/invites/accept", map[string]any{"token": inv, "username": username, "name": username, "password": pw}).want(t, 201, "")
	return c
}

func (f shareOrg) path(tail string) string { return "/api/spaces/" + f.sid + tail }

func (f shareOrg) open(t *testing.T, access string) {
	t.Helper()
	f.mem.do("PUT", f.path("/sharing"), general(access)).want(t, 200, "")
}

func (f shareOrg) tenantSetting(t *testing.T, key string, body map[string]any) {
	t.Helper()
	f.adm.do("PUT", "/api/admin/tenants/"+f.id+"/settings/"+key, body).want(t, 200, "")
}

func listLen(t *testing.T, c *client, path, key string) int {
	t.Helper()
	l, _ := c.do("GET", path, nil).want(t, 200, "").body[key].([]any)
	return len(l)
}

// general is a general access as a request gives it: "none", "read" or "edit", and
// "linkRead" or "linkEdit" for who opened the space's link too.
func general(word string) map[string]any {
	if a, ok := strings.CutPrefix(word, "link"); ok {
		return byLinkPair(strings.ToLower(a))
	}
	if word == "none" {
		return map[string]any{"who": "members", "access": ""}
	}
	return map[string]any{"who": "organization", "access": word}
}

// generalWord is the word of a general access in an answer; anything that is
// not one of the five pairs comes back as it is.
func generalWord(v any) string {
	for _, w := range []string{"none", "read", "edit", "linkRead", "linkEdit"} {
		if fmt.Sprint(v) == fmt.Sprint(general(w)) {
			return w
		}
	}
	return fmt.Sprintf("%#v", v)
}

func choiceWords(v any) string {
	var out []string
	l, _ := v.([]any)
	for _, c := range l {
		m := c.(map[string]any)
		for _, a := range m["access"].([]any) {
			out = append(out, generalWord(map[string]any{"who": m["who"], "access": a}))
		}
	}
	return fmt.Sprint(out)
}

func sharingWords(r result) string {
	return fmt.Sprint(generalWord(r.body["general"]), " ", generalWord(r.body["inEffect"]), " ", choiceWords(r.body["choices"]), " ", r.body["canChange"], " ", r.body["narrowOnly"])
}

// The answers of the sharing routes, the Space, and who has them.
func TestSharingASpaceOverTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		f.mate.do("GET", f.path(""), nil).want(t, 404, "not_found")
		f.mate.do("GET", f.path("/sharing"), nil).want(t, 404, "not_found")
		if got := sharingWords(f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, "")); got != "none none [none read edit linkRead linkEdit] true false" {
			t.Fatal(got)
		}
		f.mem.do("PUT", f.path("/sharing"), general("all")).want(t, 400, "invalid")
		// Half a pair, a step that spaces do not have, and the word of before.
		for _, bad := range []map[string]any{{"who": "organization"}, {"who": "members"}, {"who": "members", "access": nil}, {"who": "members", "access": "read"}, {"who": "anyone", "access": "read"}, {"access": "read"}} {
			f.mem.do("PUT", f.path("/sharing"), bad).want(t, 400, "invalid")
		}
		if got := fmt.Sprint(f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, "").body["choices"]); got != "[map[access:[] who:members] map[access:[read edit] who:organization] map[access:[read edit] who:signedIn]]" {
			t.Fatal(got)
		}
		f.open(t, "read")
		sp := f.mate.do("GET", f.path(""), nil).want(t, 200, "").body["space"].(map[string]any)
		if sp["role"] != "viewer" || sp["directRole"] != "" || sp["viaOrganization"] != true || sp["added"] != false || generalWord(sp["openTo"]) != "read" || fmt.Sprint(sp["permissions"]) != "[read]" {
			t.Fatalf("%v", sp)
		}
		f.mate.do("PUT", f.path("/sharing"), general("edit")).want(t, 403, "no_permission")
		if o, _ := f.mate.do("GET", f.path("/members"), nil).want(t, 200, "").body["general"].(map[string]any); generalWord(o) != "read" {
			t.Fatalf("members: %v", o)
		}
		if o, _ := f.mate.do("GET", f.path("/members/effective"), nil).want(t, 200, "").body["general"].(map[string]any); generalWord(o) != "read" {
			t.Fatalf("effective: %v", o)
		}
		row := f.adm.do("GET", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "").body
		if generalWord(row["openTo"]) != "read" {
			t.Fatalf("admin row: %v", row["openTo"])
		}

		// The list of the open ones, and one's own list.
		open := f.mate.do("GET", "/api/spaces/open", nil).want(t, 200, "").body["spaces"].([]any)
		if len(open) != 1 || open[0].(map[string]any)["id"] != f.sid || open[0].(map[string]any)["access"] != "read" || open[0].(map[string]any)["listed"] != false {
			t.Fatalf("%v", open)
		}
		f.mate.do("PUT", f.path("/added"), nil).want(t, 204, "")
		f.mate.do("PUT", f.path("/added"), nil).want(t, 204, "")
		if n := listLen(t, f.mate, "/api/spaces", "spaces"); n != 1 {
			t.Fatalf("list %d", n)
		}
		// A member's add and remove change nothing.
		f.mem.do("PUT", f.path("/added"), nil).want(t, 204, "")
		f.mem.do("DELETE", f.path("/added"), nil).want(t, 204, "")
		if n := listLen(t, f.mem, "/api/spaces", "spaces"); n != 1 {
			t.Fatalf("member's list %d", n)
		}
		f.mate.do("DELETE", f.path("/added"), nil).want(t, 204, "")
		if n := listLen(t, f.mate, "/api/spaces", "spaces"); n != 0 {
			t.Fatalf("list after removing %d", n)
		}
		a.auth.FlushAudit(ctxBG)
		items := f.root.do("GET", "/api/admin/audit?kind=space_sharing_changed&tenant="+f.id, nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("audit: %v", items)
		}
		d := items[0].(map[string]any)["detail"].(map[string]any)
		if generalWord(d["from"]) != "none" || generalWord(d["to"]) != "read" || d["via"] != "member" || d["space"] != f.sid {
			t.Fatalf("audit detail: %v", d)
		}
		// A personal space and a space of the personal home cannot be opened.
		personal := f.root.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any)[0].(map[string]any)["id"].(string)
		f.root.do("PUT", "/api/spaces/"+personal+"/sharing", general("read")).want(t, 409, "personal_space")
		home := f.root.do("POST", "/api/spaces", map[string]any{"name": "At home"}).want(t, 201, "").body["id"].(string)
		f.root.do("PUT", "/api/spaces/"+home+"/sharing", general("read")).want(t, 409, "no_organization")
		f.root.do("POST", "/api/spaces", map[string]any{"name": "At home too", "general": general("read")}).want(t, 409, "no_organization")

		// A new space: asked for, or the default.
		made := f.mem.do("POST", "/api/spaces", map[string]any{"name": "Open one", "general": general("edit")}).want(t, 201, "").body
		if generalWord(made["openTo"]) != "edit" {
			t.Fatalf("made: %v", made["openTo"])
		}
		f.mem.do("POST", "/api/spaces", map[string]any{"name": "Bad", "general": general("x")}).want(t, 400, "invalid")
		// null is not "left out": the space would open as far as the default says.
		for _, bad := range []any{nil, map[string]any{}, map[string]any{"who": "members"}, map[string]any{"who": "organization", "access": nil}, "read"} {
			if r := f.mem.do("POST", "/api/spaces", map[string]any{"name": "Bad", "general": bad}); r.code != 400 {
				t.Fatalf("general %v: %d %s", bad, r.code, r.raw)
			}
		}
	})
}

// 6. Lists, search, notifications and the account data do not grow when spaces open.
func TestOpenSpacesEnterNoListByThemselves(t *testing.T) {
	t.Parallel()
	needGit(t)
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	f := newShareOrg(t, a)
	f.tenantSetting(t, "quota.spacesPerPerson", map[string]any{"value": 100})
	first := ""
	for i := range 50 {
		sid := f.mem.do("POST", "/api/spaces", map[string]any{"name": fmt.Sprintf("Open %02d", i), "general": general("edit")}).want(t, 201, "").body["id"].(string)
		if i == 0 {
			first = sid
			addSearchPage(t, f.mem, sid, "Fish", "about zebrafish")
		}
	}
	// One of them has a problem to tell of.
	writeRaw(t, filepath.Join(a.dir, "spaces", first), "noid.md", "---\ntitle: no id\n---\nx\n")
	f.mem.do("POST", "/api/spaces/"+first+"/reindex", nil).want(t, 200, "")
	a.clock.Advance(time.Minute)
	found := func(c *client) (groups int, total any) {
		t.Helper()
		r := c.do("GET", "/api/search?q=zebrafish", nil).want(t, 200, "")
		return len(r.body["groups"].([]any)), r.body["total"]
	}
	problems := func(c *client) int {
		t.Helper()
		return listLen(t, c, "/api/notifications?kind=problems", "items")
	}
	if n, _ := found(f.mem); n != 1 {
		t.Fatalf("the owner finds the page in %d spaces", n)
	}
	if n := problems(f.mem); n != 1 {
		t.Fatalf("the owner is told of %d problems", n)
	}
	if n := listLen(t, f.mate, "/api/spaces", "spaces"); n != 0 {
		t.Fatalf("list %d", n)
	}
	if n, total := found(f.mate); n != 0 || total != float64(0) {
		t.Fatalf("the search of another person: %d groups of %v spaces", n, total)
	}
	if n := problems(f.mate); n != 0 {
		t.Fatalf("problems %d", n)
	}
	// Added, it is searched; its problems and the account data stay its members'.
	f.mate.do("PUT", "/api/spaces/"+first+"/added", nil).want(t, 204, "")
	if n, total := found(f.mate); n != 1 || total != float64(1) {
		t.Fatalf("the search after adding: %d groups of %v spaces", n, total)
	}
	if n := problems(f.mate); n != 0 {
		t.Fatalf("problems after adding %d", n)
	}
	accountSpaces := func(c *client) string {
		t.Helper()
		c.reverify(t)
		id := jobIDOf(c.do("POST", "/api/account/export", nil).want(t, 202, ""))
		if done := waitMine(t, c, id); done["state"] != "ready" {
			t.Fatalf("%v", done)
		}
		dl := c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
		return unzipped(t, []byte(dl.raw))["memberships.json"]
	}
	if got := accountSpaces(f.mem); !strings.Contains(got, "Open 00") {
		t.Fatalf("the owner's account data: %s", got)
	}
	if got := accountSpaces(f.mate); got == "" || strings.Contains(got, "Open 0") {
		t.Fatalf("the account data of who added it: %s", got)
	}
	page := f.mate.do("GET", "/api/spaces/open?limit=30", nil).want(t, 200, "").body
	next, _ := page["next"].(string)
	if len(page["spaces"].([]any)) != 30 || next == "" {
		t.Fatalf("first page: %d %q", len(page["spaces"].([]any)), next)
	}
	if n := listLen(t, f.mate, "/api/spaces/open?cursor="+next, "spaces"); n != 20 {
		t.Fatalf("second page %d", n)
	}
	if n := listLen(t, f.mate, "/api/spaces/open?q=open+4", "spaces"); n != 10 {
		t.Fatalf("by name %d", n)
	}
	f.mate.do("GET", "/api/spaces/open?cursor=!!", nil).want(t, 400, "invalid")
}

// 7. The settings over the API.
func TestSharingLimitsOverTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		f.open(t, "edit")
		setting := func() map[string]any {
			t.Helper()
			for _, it := range f.mem.do("GET", "/api/settings", nil).want(t, 200, "").body["settings"].([]any) {
				if m := it.(map[string]any); m["key"] == "sharing.spaceDefault" {
					return m
				}
			}
			t.Fatal("no sharing.spaceDefault")
			return nil
		}
		if s := setting(); generalWord(s["effective"]) != "none" || choiceWords(s["choices"]) != "[none read edit]" || s["locked"] != false {
			t.Fatalf("%v", s)
		}
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "members"})
		sh := f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, "")
		if got := sharingWords(sh); got != "edit read [none read linkRead] true false" {
			t.Fatal(got)
		}
		if r, _ := sh.body["reason"].(map[string]any); r["key"] != "sharing.maxEdit" || r["by"] != "tenant" || r["mode"] != "tighten" {
			t.Fatalf("reason %v", sh.body["reason"])
		}
		// The stored choice again is nothing; another value outside the limit is refused with what holds.
		f.mem.do("PUT", f.path("/sharing"), general("edit")).want(t, 200, "")
		f.mem.do("PUT", f.path("/sharing"), general("read")).want(t, 200, "")
		no := f.mem.do("PUT", f.path("/sharing"), general("edit")).want(t, 409, "setting_restricted")
		if cur, _ := no.body["current"].(map[string]any); generalWord(cur["general"]) != "read" {
			t.Fatalf("current %v", no.body["current"])
		}
		f.mem.do("POST", "/api/spaces", map[string]any{"name": "No", "general": general("edit")}).want(t, 409, "setting_restricted")
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "members"})
		f.mate.do("GET", f.path(""), nil).want(t, 404, "not_found")
		if n := listLen(t, f.mate, "/api/spaces/open", "spaces"); n != 0 {
			t.Fatalf("open list %d", n)
		}
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "organization"})
		f.mate.do("GET", f.path(""), nil).want(t, 200, "")

		f.tenantSetting(t, "sharing.spaceDefault", map[string]any{"value": "organizationRead", "lower": map[string]any{"mode": "lock"}})
		if s := setting(); generalWord(s["effective"]) != "read" || choiceWords(s["choices"]) != "[read]" || s["locked"] != true {
			t.Fatalf("locked: %v", s)
		}
		sh = f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, "")
		if got := sharingWords(sh); got != "read read [read] false false" {
			t.Fatal(got)
		}
		no = f.mem.do("PUT", f.path("/sharing"), general("none")).want(t, 409, "setting_locked")
		if cur, _ := no.body["current"].(map[string]any); generalWord(cur["inEffect"]) != "read" {
			t.Fatalf("current %v", no.body["current"])
		}
		f.mem.do("POST", "/api/spaces", map[string]any{"name": "No", "general": general("none")}).want(t, 409, "setting_locked")
	})
}

// 8. An administrator of the organisation who is not a member.
func TestAnAdministratorWhoIsNotAMemberOnAnOpenSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		page := f.mem.do("POST", f.path("/pages"), map[string]any{"title": "Notes"}).want(t, 201, "").body["id"].(string)
		f.adm.do("GET", f.path(""), nil).want(t, 403, "no_permission")
		f.adm.do("PUT", f.path("/added"), nil).want(t, 403, "no_permission")
		if got := sharingWords(f.adm.do("GET", f.path("/sharing"), nil).want(t, 200, "")); got != "none none [none read edit linkRead linkEdit] true true" {
			t.Fatal(got)
		}
		f.adm.do("PUT", f.path("/sharing"), general("read")).want(t, 403, "takeover_required")
		for _, access := range []string{"read", "edit"} {
			f.open(t, access)
			sp := f.adm.do("GET", f.path(""), nil).want(t, 200, "").body["space"].(map[string]any)
			perms := "[read members manage]"
			if access == "edit" {
				perms = "[read write members manage]"
			}
			if sp["role"] != "" || sp["viaOrganization"] != true || fmt.Sprint(sp["permissions"]) != perms {
				t.Fatalf("%s: %v", access, sp)
			}
			f.adm.do("GET", f.path("/tree"), nil).want(t, 200, "")
			f.adm.do("POST", f.path("/favorites"), map[string]any{"kind": "page", "target": page}).want(t, 200, "")
			f.adm.do("PUT", f.path("/added"), nil).want(t, 204, "")
			l := f.adm.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any)
			if len(l) != 1 || fmt.Sprint(l[0].(map[string]any)["permissions"]) != perms || l[0].(map[string]any)["role"] != "" {
				t.Fatalf("list: %v", l)
			}
			f.adm.do("PATCH", f.path(""), map[string]any{"name": "Renamed"}).want(t, 200, "")
			f.adm.do("GET", f.path("/members"), nil).want(t, 200, "")
			f.adm.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "owner"}).want(t, 403, "takeover_required")
			f.adm.do("POST", f.path("/remote/key"), nil).want(t, 403, "takeover_required")
		}
		f.adm.do("PUT", f.path("/sharing"), general("read")).want(t, 200, "")
		f.adm.do("PUT", f.path("/sharing"), general("edit")).want(t, 403, "takeover_required")
		f.adm.do("PUT", f.path("/sharing"), general("none")).want(t, 200, "")
		f.open(t, "read")
		f.tenantSetting(t, "sharing.spaceDefault", map[string]any{"value": "organizationEdit", "lower": map[string]any{"mode": "lock"}})
		f.adm.do("PUT", f.path("/sharing"), general("none")).want(t, 409, "setting_locked")
		f.adm.do("GET", f.path("/tree"), nil).want(t, 200, "")
	})
}

// 8. A member who cannot write neither gives nor takes away editing.
func TestAMemberWithoutWriteCannotGiveOrTakeEdit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		f.root.putSetting("features.customRoles", true).want(t, 200, "")
		role := mkSpaceRole(t, f.adm, f.id, "Keeper", "space.read", "space.members.manage")
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": role}).want(t, 201, "")
		f.mate.do("PUT", f.path("/sharing"), general("read")).want(t, 200, "")
		r := f.mate.do("PUT", f.path("/sharing"), general("edit")).want(t, 403, "forbidden")
		if r.body["reason"] != "outranked" {
			t.Fatalf("%v", r.body)
		}
		f.mem.do("PUT", f.path("/sharing"), general("edit")).want(t, 200, "")
		// What the organisation gives them does not count.
		f.mate.do("PUT", f.path("/sharing"), general("read")).want(t, 403, "forbidden")
	})
}

// 10. A token follows the space; the organisation's proof comes first.
func TestATokenForAnOpenSpaceStopsWithIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		f.open(t, "read")
		// An open space that was not added cannot be chosen.
		f.mate.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "spaces": []string{f.sid}}).want(t, 404, "not_found")
		f.mate.do("PUT", f.path("/added"), nil).want(t, 204, "")
		_, secret := mkToken(t, f.mate, "read", 30, f.sid)
		bot := a.bearer(secret, "")
		bot.do("GET", f.path("/tree"), nil).want(t, 200, "")
		bot.do("GET", f.path(""), nil).want(t, 200, "")
		bot.do("GET", f.path("/sharing"), nil).want(t, 403, "token_scope")
		bot.do("GET", "/api/spaces/open", nil).want(t, 403, "token_scope")
		bot.do("PUT", f.path("/added"), nil).want(t, 403, "token_scope")
		f.open(t, "none")
		bot.do("GET", f.path("/tree"), nil).want(t, 404, "not_found")
		if n := listLen(t, bot, "/api/spaces", "spaces"); n != 0 {
			t.Fatalf("the token lists %d", n)
		}
	})
}

// 11. An open space that was not added is exported, until it closes.
func TestAnExportOfAnOpenSpaceStopsWhenItCloses(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		f.mem.do("POST", f.path("/pages"), map[string]any{"title": "Notes"}).want(t, 201, "")
		f.open(t, "read")
		id := f.mate.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		row := waitMyExport(t, f.mate, id)
		if row["state"] != "ready" || row["space"].(map[string]any)["open"] != true {
			t.Fatalf("%v", row)
		}
		if code := f.mate.do("GET", "/api/exports/"+id+"/download", nil).code; code != 200 {
			t.Fatalf("download %d", code)
		}
		f.open(t, "none")
		f.mate.do("GET", "/api/exports/"+id+"/download", nil).want(t, 403, "forbidden")
		f.mate.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 404, "not_found")
		if row := waitMyExport(t, f.mate, id); row["space"].(map[string]any)["open"] != false {
			t.Fatalf("%v", row)
		}
	})
}

func waitMyExport(t *testing.T, c *client, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		row := c.do("GET", "/api/exports/"+id, nil).want(t, 200, "").body
		if row["state"] == "ready" || row["state"] == "failed" {
			return row
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the export did not finish")
	return nil
}

// Asking what a space is, or what it is open to, brings nothing back to the disk.
func TestAnArchivedSpaceStaysArchivedWhenItIsLookedAt(t *testing.T) {
	t.Parallel()
	n := &countingRunner{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.EvictEvery = -1
	}), func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		f.sid = f.mem.do("POST", "/api/spaces", map[string]any{"name": "Followed", "general": general("read"), "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		f.root.do("POST", "/api/admin/spaces/"+f.sid+"/archive", nil).want(t, 202, "")
		cache := func() any {
			return f.root.do("GET", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]
		}
		if c := cache(); c != "archived" {
			t.Fatal(c)
		}
		before := n.count()
		for name, c := range map[string]*client{"member": f.mem, "mate": f.mate, "administrator": f.adm} {
			sp := c.do("GET", f.path(""), nil).want(t, 200, "").body["space"].(map[string]any)
			if sp["name"] != "Followed" || generalWord(sp["openTo"]) != "read" || sp["storage"].(map[string]any)["cache"] != "archived" {
				t.Fatalf("%s: %v", name, sp)
			}
			if sh := c.do("GET", f.path("/sharing"), nil).want(t, 200, ""); generalWord(sh.body["inEffect"]) != "read" {
				t.Fatalf("%s: %s", name, sh.raw)
			}
		}
		f.mate.do("PUT", f.path("/added"), nil).want(t, 204, "")
		f.mate.reverify(t)
		_, secret := mkToken(t, f.mate, "read", 30, f.sid)
		a.bearer(secret, "").do("GET", f.path(""), nil).want(t, 200, "")
		time.Sleep(200 * time.Millisecond) // a restore would run in the background
		if c := cache(); c != "archived" || n.count() != before {
			t.Fatalf("cache %v, %d git commands against the remote", c, n.count()-before)
		}
		// Switched off, it says so, as every space route does.
		f.root.reverify(t)
		f.root.do("POST", "/api/admin/spaces/"+f.sid+"/disable", nil).want(t, 204, "")
		for _, c := range []*client{f.mem, f.mate, f.adm} {
			c.do("GET", f.path(""), nil).want(t, 403, "space_disabled")
			c.do("GET", f.path("/sharing"), nil).want(t, 403, "space_disabled")
		}
	})
}

// An administrator who is not a member exports an open space as everyone in the
// organisation may: what they manage the space with does not count, in any of the ways to export.
func TestAnAdministratorWhoIsNotAMemberExportsAsEveryoneDoes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newShareOrg(t, a)
		addSearchPage(t, f.mem, f.sid, "Notes", "text")
		f.open(t, "read")
		f.adm.do("PUT", f.path("/added"), nil).want(t, 204, "")
		can := func(c *client) string {
			t.Helper()
			one := c.do("GET", f.path(""), nil).want(t, 200, "").body["space"].(map[string]any)["canExport"]
			for _, sp := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if m := sp.(map[string]any); m["id"] == f.sid {
					return fmt.Sprint(one, " ", m["canExport"])
				}
			}
			t.Fatal("not in the list")
			return ""
		}
		if got := can(f.adm); got != "true true" {
			t.Fatalf("readers: %s", got)
		}
		id := f.adm.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if row := waitMyExport(t, f.adm, id); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}

		f.tenantSetting(t, "exports.members", map[string]any{"value": "managers"})
		if got := can(f.adm); got != "false false" {
			t.Fatalf("managers: %s", got)
		}
		f.adm.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 403, "export_forbidden")
		f.adm.do("GET", f.path("/export/plan?folder=&format=md"), nil).want(t, 403, "export_forbidden")
		f.adm.do("GET", f.path("/export?folder=&format=md"), nil).want(t, 403, "export_forbidden")
		f.adm.do("GET", "/api/exports/"+id+"/download", nil).want(t, 403, "export_forbidden")
		// Its owner manages it as a member.
		if got := can(f.mem); got != "true true" {
			t.Fatalf("the owner: %s", got)
		}
		f.mem.do("GET", f.path("/export?folder=&format=md"), nil).want(t, 200, "")
		id = f.mem.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if row := waitMyExport(t, f.mem, id); row["state"] != "ready" {
			t.Fatalf("%v", row)
		}

		// In a view of a closed space nothing is exported, and the space says so.
		f.tenantSetting(t, "exports.members", map[string]any{"value": "readers"})
		f.open(t, "none")
		f.adm.do("POST", "/api/admin/spaces/"+f.sid+"/view", map[string]any{"reason": "a check"}).want(t, 200, "")
		if sp := f.adm.do("GET", f.path(""), nil).want(t, 200, "").body["space"].(map[string]any); sp["canExport"] != false {
			t.Fatalf("in a view: %v", sp)
		}
		f.adm.do("POST", f.path("/exports"), map[string]any{"format": "md"}).want(t, 403, "export_forbidden")
	})
}

// A space opened or closed is in the audit log even when the answer cannot be
// made any more: here the space is gone the moment its access is stored.
func TestASharingChangeIsAuditedWhateverBecomesOfItsAnswer(t *testing.T) {
	t.Parallel()
	needGit(t)
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	f := newShareOrg(t, a)
	a.exec(t, `CREATE TRIGGER gone_once_open AFTER UPDATE OF open_role ON spaces BEGIN DELETE FROM spaces WHERE id = NEW.id; END`)
	f.mem.do("PUT", f.path("/sharing"), general("read")).want(t, 404, "not_found")
	a.auth.FlushAudit(ctxBG)
	if n := rowCount(t, a, `SELECT COUNT(*) FROM audit_log WHERE kind = 'space_sharing_changed'`); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
}

// The organisation's proof comes before anything of a space that is open to it.
func TestAnOpenSpaceAsksForTheOrganisationsSignInFirst(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		// Open to B; duo is a person of B and no member of it.
		sid := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Open B", "general": general("read")}).want(t, 201, "").body["id"].(string)
		path := "/api/spaces/" + sid
		pw, viaSSO := f.signIn(t, "duo"), f.signIn(t, "duo")
		if loc := f.verifySSO(t, viaSSO, "acme-sso", "alice", f.tenB); loc != "/" {
			t.Fatal(loc)
		}
		pw.do("PUT", path+"/added", nil).want(t, 204, "")
		_, secret := f.token(t, pw, f.tenB, sid)
		openTo := func(c *client) int {
			t.Helper()
			return len(c.do("GET", "/api/spaces/open", nil, tenantHeader, f.tenB).want(t, 200, "").body["spaces"].([]any))
		}
		pw.do("GET", path, nil).want(t, 200, "")
		a.bearer(secret, "").do("GET", path, nil).want(t, 200, "")
		if n := openTo(pw); n != 1 {
			t.Fatalf("before the rule: %d", n)
		}
		f.ssoOnly(t, f.root, f.tenB, true)
		for _, tail := range []string{"", "/tree", "/sharing"} {
			// Also while another organisation is the current one.
			for _, tenant := range []string{f.tenB, f.tenC} {
				r := pw.do("GET", path+tail, nil, tenantHeader, tenant).want(t, 403, "tenant_sso_required")
				if r.body["tenant"] != f.tenB || strings.Contains(r.raw, "Open B") {
					t.Fatalf("%s: %s", tail, r.raw)
				}
			}
		}
		pw.do("DELETE", path+"/added", nil).want(t, 403, "tenant_sso_required")
		a.bearer(secret, "").do("GET", path, nil).want(t, 403, "tenant_sso_required")
		pw.do("GET", "/api/spaces/open", nil, tenantHeader, f.tenB).want(t, 403, "tenant_sso_required")
		viaSSO.do("GET", path, nil).want(t, 200, "")
		if n := openTo(viaSSO); n != 1 {
			t.Fatalf("with the proof: %d", n)
		}
	})
}
