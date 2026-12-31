package api_test

import (
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// A token or a third-party app's authorization reaches a space only where its person may
// export it (Core's docs/api.md, "Policy: `exports.members`").

// credFx is mem-a of the two-organisation fixture, who writes in Space A without
// managing it, and owns two spaces of the same organisation: own (the
// credentials name it) and other (they do not).
type credFx struct {
	*tenFx
	own, other, page string
}

func newCredFx(t *testing.T, a *acc) credFx {
	t.Helper()
	f := credFx{tenFx: newTenFx(t, a)}
	f.own = f.memA.do("POST", "/api/spaces", map[string]any{"name": "Own"}).want(t, 201, "").body["id"].(string)
	f.other = f.memA.do("POST", "/api/spaces", map[string]any{"name": "Other"}).want(t, 201, "").body["id"].(string)
	f.page = f.memA.do("POST", spacePath(f.spaceA)+"/pages", map[string]any{"meta": map[string]any{"title": "Zebra", "tags": []string{"t"}}, "body": "zebra\n"}).want(t, 201, "").body["id"].(string)
	f.memA.do("POST", spacePath(f.own)+"/pages", map[string]any{"meta": map[string]any{"title": "Zebra own"}, "body": "zebra\n"}).want(t, 201, "")
	return f
}

func (f credFx) set(t *testing.T, value string) {
	t.Helper()
	f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/exports.members", map[string]any{"value": value}).want(t, 200, "")
}

// credentials are a token and an authorization of mem-a's that name Space A and own, both writing.
func (f credFx) credentials(t *testing.T) (token, app *client) {
	t.Helper()
	_, secret := mkToken(t, f.memA, "write", nil, f.spaceA, f.own)
	g := grant(t, f.a, f.memA, "write", f.spaceA, f.own)
	return f.a.bearer(secret, ""), f.a.bearer(g.access, "")
}

func listedIDs(t *testing.T, v any) []string {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("not a list: %v", v)
	}
	out := []string{}
	for _, x := range l {
		switch x := x.(type) {
		case string:
			out = append(out, x)
		case map[string]any:
			if id, ok := x["id"].(string); ok {
				out = append(out, id)
			} else {
				out = append(out, x["space"].(string))
			}
		}
	}
	sort.Strings(out)
	return out
}

var answerNumber = regexp.MustCompile(`"request":"[0-9A-Z]+"`)

func inOrder(ids ...string) []string { sort.Strings(ids); return append([]string{}, ids...) }

// Every route of a space answers for a space that may not be exported exactly as
// for one the token does not name, and the routes across spaces leave it out.
func TestCredentialsFollowExportsOnEveryRoute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA, f.own)
		b := a.bearer(secret, "")
		d := &device{t: t, a: a, url: a.listen(), tok: secret, install: "install-0001"} // a device's answers are not all JSON
		answer := func(rt api.RouteInfo, sid string) (int, string) {
			t.Helper()
			a.clock.Advance(time.Minute) // the limits are a test of their own
			path := strings.ReplaceAll(routePath(rt, sid), "01JD3K8Q7Z", f.page)
			if rt.Device {
				body := `{"install":"install-0001","deviceName":"x","paths":["x.png"],"form":1,"change":"c","files":[]}`
				if strings.HasSuffix(rt.Pattern, "/files") {
					body = `{"paths":["x.png"]}`
				}
				r := d.send(rt.Method, path, "application/json", strings.NewReader(body))
				return r.code, answerNumber.ReplaceAllString(strings.ReplaceAll(string(r.raw), sid, "SPACE"), "")
			}
			r := b.do(rt.Method, path, "{}", typeFor(rt)...)
			return r.code, answerNumber.ReplaceAllString(strings.ReplaceAll(r.raw, sid, "SPACE"), "")
		}
		var routes []api.RouteInfo
		for _, rt := range api.Routes() {
			if strings.Contains(rt.Pattern, "{space}") {
				routes = append(routes, rt)
			}
		}
		for _, value := range []string{"managers", "off"} {
			f.set(t, value)
			for _, rt := range routes {
				code, got := answer(rt, f.spaceA)
				wantCode, want := answer(rt, f.other)
				if code != wantCode || got != want {
					t.Errorf("%s: %s %s: %d %.300s; a space the token does not name: %d %.300s", value, rt.Method, rt.Pattern, code, got, wantCode, want)
				}
				if value == "off" {
					if c, g := answer(rt, f.own); c != wantCode || g != want {
						t.Errorf("off, own space: %s %s: %d %.300s", rt.Method, rt.Pattern, c, g)
					}
				}
			}
		}

		// Allowed again, the same token reaches it.
		f.set(t, "readers")
		reached := 0
		for _, rt := range routes {
			if rt.Method != "GET" {
				continue
			}
			_, got := answer(rt, f.spaceA)
			_, other := answer(rt, f.other)
			if got != other {
				reached++
			}
		}
		if reached < 15 {
			t.Fatalf("only %d routes reach the space at readers", reached)
		}

		// Across spaces.
		listed := func(want ...string) {
			t.Helper()
			a.clock.Advance(time.Minute)
			want = inOrder(want...)
			for _, path := range []string{"/api/spaces", "/api/meta"} {
				if got := listedIDs(t, b.do("GET", path, nil).want(t, 200, "").body["spaces"]); !slices.Equal(got, want) {
					t.Errorf("%s: %v, want %v", path, got, want)
				}
			}
			tok := b.do("GET", "/api/session", nil).want(t, 200, "").body["token"].(map[string]any)
			if got := listedIDs(t, tok["spaces"]); !slices.Equal(got, want) {
				t.Errorf("/api/session: %v, want %v", got, want)
			}
			found := b.do("GET", "/api/search?q=zebra", nil).want(t, 200, "").raw
			for _, sid := range []string{f.spaceA, f.own} {
				if strings.Contains(found, sid) != slices.Contains(want, sid) {
					t.Errorf("/api/search: %s in the answer: %v; want %v: %s", sid, strings.Contains(found, sid), want, found)
				}
			}
			heads := func(sid string) string {
				r := b.do("POST", "/api/app/copies/heads", map[string]any{"spaces": []any{map[string]any{"id": sid}}}, "PetalBook-Install", "install-0001").want(t, 200, "")
				return strings.ReplaceAll(r.raw, sid, "SPACE")
			}
			copies := b.do("GET", "/api/app/copies", nil).want(t, 200, "").raw
			for _, sid := range []string{f.spaceA, f.own} {
				in := slices.Contains(want, sid)
				if !in && heads(sid) != heads(f.other) {
					t.Errorf("heads of %s: %s", sid, heads(sid))
				}
				if strings.Contains(copies, sid) != in {
					t.Errorf("/api/app/copies: %s: %s", sid, copies)
				}
			}
		}
		listed(f.spaceA, f.own)
		f.set(t, "managers")
		listed(f.own)
		f.set(t, "off")
		listed()
		f.set(t, "readers")
		listed(f.spaceA, f.own)
	})
}

// Every tool that takes a space, and everything that answers across spaces, does
// the same for both kinds of credential.
func TestCredentialsFollowExportsOnEveryTool(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		token, app := f.credentials(t)
		const commit = "0000000000000000000000000000000000000000"
		args := map[string]map[string]any{
			"folders_list": {}, "tags_list": {}, "types_list": {}, "pages_query": {},
			"pages_search":   {"q": "zebra"},
			"page_get":       {"id": f.page},
			"page_history":   {"id": f.page},
			"page_version":   {"id": f.page, "commit": commit},
			"page_backlinks": {"id": f.page},
			"page_create":    {"title": "New", "requestId": "r1"},
			"page_update":    {"id": f.page, "baseRev": "x", "body": "y\n"},
			"page_move":      {"id": f.page, "folder": "F"},
			"page_tag":       {"id": f.page, "add": []string{"u"}},
			"tag_rename":     {"from": "t", "to": "v", "pages": 9},
			"tag_merge":      {"from": "t", "into": "v", "pages": 9},
			"folder_pin":     {"id": f.page, "folder": ""},
			"folder_unpin":   {"id": f.page, "folder": ""},
		}
		toolNames := func(c *client) []string {
			t.Helper()
			var out []string
			l := c.rpc("tools/list", nil).want(t, 200, "").body["result"].(map[string]any)["tools"].([]any)
			for _, x := range l {
				m := x.(map[string]any)
				name := m["name"].(string)
				out = append(out, name)
				in, _ := m["inputSchema"].(map[string]any)
				props, _ := in["properties"].(map[string]any)
				if _, takes := props["space"]; takes && args[name] == nil {
					t.Fatalf("the tool %s takes a space and is not in this test", name)
				}
				if _, takes := props["space"]; !takes && name != "spaces_list" && name != "pages_search_all" {
					t.Fatalf("the tool %s answers across spaces and is not in this test", name)
				}
			}
			return out
		}
		call := func(c *client, name, sid string) string {
			t.Helper()
			in := map[string]any{"space": sid}
			for k, v := range args[name] {
				in[k] = v
			}
			r := c.tool(name, in)
			b, _ := json.Marshal([]any{r.r.code, r.isErr, r.out, r.rpcErr})
			return strings.ReplaceAll(string(b), sid, "SPACE")
		}
		read := func(c *client, sid string) string {
			t.Helper()
			uri := "petalbook://spaces/" + sid + "/pages/" + f.page
			return strings.ReplaceAll(c.rpc("resources/read", map[string]any{"uri": uri}).raw, sid, "SPACE")
		}
		across := func(c *client, who string, want ...string) {
			t.Helper()
			want = inOrder(want...)
			if got := listedIDs(t, c.tool("spaces_list", nil).ok(t).out["spaces"]); !slices.Equal(got, want) {
				t.Errorf("%s: spaces_list: %v, want %v", who, got, want)
			}
			found := c.tool("pages_search_all", map[string]any{"q": "zebra"}).ok(t).r.raw
			res := c.rpc("resources/list", nil).want(t, 200, "").raw
			for _, sid := range []string{f.spaceA, f.own} {
				in := slices.Contains(want, sid)
				if strings.Contains(found, sid) != in {
					t.Errorf("%s: pages_search_all: %s: %s", who, sid, found)
				}
				if strings.Contains(res, sid) != in {
					t.Errorf("%s: resources/list: %s: %s", who, sid, res)
				}
			}
			writes := slices.Contains(toolNames(c), "page_create")
			if writes != (len(want) > 0) {
				t.Errorf("%s: the write tools listed: %v", who, writes)
			}
		}
		for who, c := range map[string]*client{"token": token, "app": app} {
			across(c, who, f.spaceA, f.own)
			for _, value := range []string{"managers", "off"} {
				f.set(t, value)
				for name := range args {
					want := call(c, name, f.other)
					if got := call(c, name, f.spaceA); got != want || !strings.Contains(got, "token_scope") {
						t.Errorf("%s, %s, %s: %s; a space it does not name: %s", who, value, name, got, want)
					}
				}
				if got := read(c, f.spaceA); got != read(c, f.other) {
					t.Errorf("%s, %s: resources/read: %s", who, value, got)
				}
				if value == "managers" {
					across(c, who+" managers", f.own)
				} else {
					across(c, who+" off")
				}
				f.set(t, "readers")
				c.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).ok(t)
			}
			across(c, who+" again", f.spaceA, f.own)
		}
	})
}

// Who counts as a manager of a space: its own managers, by name or through a
// group. A member does not, nor an administrator of the organisation who has
// the space only as one of its people.
func TestCredentialsFollowExportsByStanding(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		f := shareOrg{orgFx: newOrgFx(t, a, root, "acme"), a: a, root: root}
		member, manager, inGroup, reader := f.join(t, "member-x", "member"), f.join(t, "manager-x", "member"), f.join(t, "grouped-x", "member"), f.join(t, "reader-x", "member")
		f.mem.adds(t, f.sid, "member-x", "editor")
		f.mem.adds(t, f.sid, "manager-x", "owner")
		g := f.adm.mkGroup(t, "Leads", "local")
		f.adm.groupAdd(t, g, mustUserID(t, a, "grouped-x")).want(t, 200, "")
		f.mem.do("POST", f.path("/groups"), map[string]any{"groupId": g, "role": "owner"}).want(t, 201, "")
		newPage(t, f.mem, f.sid, "Plan")
		// The space is open to the organisation: its administrator and a member who
		// was not added have it as everyone there does.
		f.open(t, "read")
		f.adm.do("PUT", f.path("/added"), nil).want(t, 204, "")
		reader.do("PUT", f.path("/added"), nil).want(t, 204, "")

		people := map[string]*client{"owner": f.mem, "manager": manager, "group manager": inGroup, "member": member, "reader by the organisation": reader, "administrator": f.adm}
		manages := map[string]bool{"owner": true, "manager": true, "group manager": true}
		creds := map[string]*client{}
		for who, c := range people {
			_, secret := mkToken(t, c, "read", nil, f.sid)
			creds[who] = a.bearer(secret, "")
		}
		check := func(value string) {
			t.Helper()
			f.tenantSetting(t, "exports.members", map[string]any{"value": value})
			for who, c := range creds {
				a.clock.Advance(time.Minute)
				ok := value == "readers" || value == "managers" && manages[who]
				r := c.do("GET", f.path("/tree"), nil)
				switch {
				case ok:
					r.want(t, 200, "")
				case r.code != 403 || r.body["error"] != "token_scope":
					t.Errorf("%s at %s: %d %s", who, value, r.code, r.raw)
				}
				// The person's own session reads as before.
				people[who].do("GET", f.path("/tree"), nil).want(t, 200, "")
			}
		}
		check("readers")
		check("managers")
		check("off")
		check("managers")
		// A member who becomes a manager reaches it with the same token.
		f.mem.do("PATCH", f.path("/members/"+mustUserID(t, a, "member-x")), map[string]any{"role": "owner"}).want(t, 200, "")
		manages["member"] = true
		check("managers")
		check("readers")
		// Shared by its link instead of with the organisation: the same for those
		// who were added by name, and a token never reaches a space by its link.
		f.openByLink(t, "edit")
		delete(creds, "administrator")
		delete(creds, "reader by the organisation")
		check("managers")
		check("off")
		check("readers")
	})
}

// The site's value holds in every organisation, and each organisation's own in
// it alone. A person's own space follows the rule of their home.
func TestCredentialsFollowExportsByLayer(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admA.adds(t, f.spaceA, "dual", "viewer")
		f.admB.adds(t, f.spaceB, "dual", "viewer")
		mine := f.dual.personalSpace()
		tokenIn := func(c *client, sid string) *client {
			t.Helper()
			_, secret := mkToken(t, c, "read", nil, sid)
			return a.bearer(secret, "")
		}
		home := a.newClient("")
		home.do("POST", "/api/login", map[string]any{"identifier": "dual", "password": pw}).want(t, 200, "")
		home.headers[tenantHeader] = "0000000000"
		inA, inB, own := tokenIn(f.dualA, f.spaceA), tokenIn(f.dualB, f.spaceB), tokenIn(home, mine)
		check := func(what string, a1, b1, o1 bool) {
			t.Helper()
			a.clock.Advance(time.Minute)
			for _, x := range []struct {
				who, sid string
				c        *client
				ok       bool
			}{{"A", f.spaceA, inA, a1}, {"B", f.spaceB, inB, b1}, {"own", mine, own, o1}} {
				r := x.c.do("GET", spacePath(x.sid)+"/tree", nil)
				if x.ok && r.code != 200 || !x.ok && (r.code != 403 || r.body["error"] != "token_scope") {
					t.Errorf("%s, %s: %d %s", what, x.who, r.code, r.raw)
				}
			}
		}
		tenant := func(id string, c *client, v string) {
			t.Helper()
			c.do("PUT", "/api/admin/tenants/"+id+"/settings/exports.members", map[string]any{"value": v}).want(t, 200, "")
		}
		site := func(v string) {
			t.Helper()
			f.root.do("PUT", "/api/admin/settings/exports.members", map[string]any{"value": v, "lower": map[string]any{"mode": "tighten"}}).want(t, 200, "")
		}
		check("the default", true, true, true)
		tenant(f.tenA, f.admA, "off")
		check("A off", false, true, true)
		tenant(f.tenA, f.admA, "managers")
		check("A managers", false, true, true)
		tenant(f.tenA, f.admA, "readers")
		site("managers")
		check("the site managers", false, false, true) // their own space is theirs to manage
		site("off")
		check("the site off", false, false, false)
		site("readers")
		check("loosened", true, true, true)
	})
}

// A credential is not made for a space its person may not export.
func TestNoCredentialIsMadeForASpaceThatIsNotExported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		cid := registerClient(t, a, "Notes helper")
		_, ch := pkcePair("a")
		consent := func() (map[string]bool, string) {
			t.Helper()
			a.clock.Advance(time.Minute)
			req := startConsent(t, f.memA, params(cid, ch))
			r := f.memA.do("GET", "/api/oauth/consent?req="+req, nil).want(t, 200, "")
			out := map[string]bool{}
			for _, s := range r.body["spaces"].([]any) {
				m := s.(map[string]any)
				out[m["id"].(string)] = m["canExport"] == true
			}
			return out, req
		}
		makeToken := func(spaces ...string) result {
			t.Helper()
			return f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "s", "spaces": spaces})
		}
		if got, _ := consent(); !got[f.spaceA] || !got[f.own] {
			t.Fatalf("readers: %v", got)
		}
		f.set(t, "managers")
		got, req := consent()
		if got[f.spaceA] || !got[f.own] || len(got) < 3 {
			t.Fatalf("managers: %v", got)
		}
		for _, r := range []result{makeToken(f.own, f.spaceA), decide(t, f.memA, req, true, "read", f.own, f.spaceA)} {
			if r.want(t, 403, "export_forbidden").body["space"] != f.spaceA {
				t.Errorf("the refusal does not name the space: %s", r.raw)
			}
		}
		decide(t, f.memA, req, true, "read", f.own).want(t, 200, "")
		makeToken(f.own).want(t, 201, "")
		// A space that is not the person's is still one that does not exist.
		makeToken(f.spaceB).want(t, 404, "not_found")
		f.set(t, "off")
		got, req = consent()
		if got[f.spaceA] || got[f.own] {
			t.Fatalf("off: %v", got)
		}
		makeToken(f.own).want(t, 403, "export_forbidden")
		decide(t, f.memA, req, true, "read", f.own).want(t, 403, "export_forbidden")
		decide(t, f.memA, req, false, "", "").want(t, 200, "")
	})
}

// A space the token names and that is gone is asked of the database once, also
// while every space of the organisation is open to it.
func TestADeletedSpaceIsNotReadAgainAndAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "read", nil, f.own, f.other)
		b := a.bearer(secret, "")
		f.root.do("DELETE", "/api/admin/spaces/"+f.other, map[string]any{"reason": "tidy up"}).want(t, 200, "")
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/sharing.spaceDefault",
			map[string]any{"value": "organizationRead", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		f.set(t, "managers")
		ask := func() {
			t.Helper()
			b.do("GET", spacePath(f.own)+"/tree", nil).want(t, 200, "")
			b.do("GET", spacePath(f.other)+"/tree", nil).want(t, 404, "not_found")
		}
		ask()
		a.exec(t, `ALTER TABLE spaces RENAME TO spaces_away`)
		for range 5 {
			ask()
		}
		a.exec(t, `ALTER TABLE spaces_away RENAME TO spaces`)
	})
}

// A token that is in memory asks the database nothing to follow the rule.
func TestFollowingExportsAsksNoQuestionOfTheDatabase(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "read", nil, f.spaceA, f.own)
		b := a.bearer(secret, "")
		f.set(t, "managers")
		b.do("GET", spacePath(f.own)+"/tree", nil).want(t, 200, "")
		b.do("GET", spacePath(f.spaceA)+"/tree", nil).want(t, 403, "token_scope")
		a.exec(t, `DELETE FROM api_tokens`)
		a.exec(t, `DELETE FROM space_members`)
		for range 5 {
			b.do("GET", spacePath(f.own)+"/tree", nil).want(t, 200, "")
			b.do("GET", spacePath(f.spaceA)+"/tree", nil).want(t, 403, "token_scope")
		}
	})
}

// The rule is asked again of a change once its body has arrived.
func TestExportsTightenedWhileAChangeArrives(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA)
		b := a.bearer(secret, "")
		body := &whileRead{r: strings.NewReader(`{"form":1,"change":"c","files":[]}`), then: func() { f.set(t, "managers") }}
		b.do("POST", "/api/app/spaces/"+f.spaceA+"/apply", body).want(t, 404, "not_found") // as a space the token does not name
		if body.then != nil {
			t.Fatal("the body was not read")
		}

		// So it is of any other write with a body, and of a tool.
		f.set(t, "readers")
		pages := func() int {
			return strings.Count(f.memA.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 200, "").raw, `"title":"Late"`)
		}
		before := pages() // none is called Late
		body = &whileRead{r: strings.NewReader(`{"meta":{"title":"Late"},"body":"x\n"}`), then: func() { f.set(t, "managers") }}
		b.do("POST", spacePath(f.spaceA)+"/pages", body).want(t, 403, "token_scope")
		f.set(t, "readers")
		body = &whileRead{r: strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"page_create","arguments":{"space":"` + f.spaceA + `","title":"Late"}}}`), then: func() { f.set(t, "managers") }}
		r := b.do("POST", "/mcp", body, "Accept", "application/json, text/event-stream").want(t, 200, "")
		if body.then != nil || !strings.Contains(r.raw, "token_scope") {
			t.Errorf("mcp: %s", r.raw)
		}
		f.set(t, "readers")
		body = &whileRead{r: strings.NewReader(`{"spaces":[{"id":"` + f.spaceA + `"}]}`), then: func() { f.set(t, "off") }}
		r = b.do("POST", "/api/app/copies/heads", body, "PetalBook-Install", "install-0001").want(t, 200, "")
		if body.then != nil || !strings.Contains(r.raw, `"state":"gone"`) && !strings.Contains(r.raw, `"state":"unshared"`) {
			t.Errorf("heads: %s", r.raw)
		}
		f.set(t, "readers")
		if got := pages(); got != before {
			t.Errorf("%d pages were made", got-before)
		}
	})
}

// A requestId made a page in one space: it says nothing of it in another, nor
// when the credential does not reach the space any more.
func TestARequestIDIsOfItsSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		token, app := f.credentials(t)
		for who, c := range map[string]*client{"token": token, "app": app} {
			f.set(t, "readers")
			make := func(sid string) toolRes {
				t.Helper()
				return c.tool("page_create", map[string]any{"space": sid, "title": "Secret " + who, "requestId": "r-" + who})
			}
			first := make(f.spaceA).ok(t).out["page"].(map[string]any)["id"].(string)
			other := make(f.own).ok(t)
			if other.out["replayed"] != false || other.out["page"].(map[string]any)["id"] == first {
				t.Errorf("%s: the same id in another space: %s", who, other.r.raw)
			}
			if again := make(f.spaceA).ok(t); again.out["replayed"] != true {
				t.Errorf("%s: sent again: %s", who, again.r.raw)
			}
			f.set(t, "managers")
			r := make(f.spaceA)
			r.refused(t, "token_scope")
			if strings.Contains(r.r.raw, first) {
				t.Errorf("%s: %s", who, r.r.raw)
			}
		}
	})
}

// An answer remembered for a PetalBook-Request is not given of a space the token
// does not reach any more.
func TestARememberedAnswerIsAskedAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA)
		b := a.bearer(secret, "")
		heads := func() result {
			return b.do("POST", "/api/app/copies/heads", map[string]any{"spaces": []any{map[string]any{"id": f.spaceA}}},
				"PetalBook-Install", "install-0001", "PetalBook-Request", "heads-1")
		}
		keep := func() result {
			return b.do("PUT", "/api/app/copies/"+f.spaceA, map[string]any{"install": "install-0001", "deviceName": "d"}, "PetalBook-Request", "keep-1")
		}
		keep().want(t, 200, "")
		if r := heads().want(t, 200, ""); !strings.Contains(r.raw, `"state":"ok"`) {
			t.Fatal(r.raw)
		}
		f.set(t, "off")
		if r := heads().want(t, 200, ""); !strings.Contains(r.raw, `"state":"unshared"`) || strings.Contains(r.raw, `"tip":"`) {
			t.Errorf("heads: %s", r.raw)
		}
		keep().want(t, 404, "not_found")
	})
}

// A person who is suspended is answered of a space they may not export as of one
// the token does not name; whether they manage it is what it was.
func TestExportsOfASuspendedPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA, f.own)
		b := a.bearer(secret, "")
		id := mustUserID(t, a, "mem-a")
		suspend := func(state string) {
			t.Helper()
			if err := a.auth.SetMemberState(context.Background(), f.tenA, id, state); err != nil {
				t.Fatal(err)
			}
		}
		info := func(sid, code string, status int) {
			t.Helper()
			b.do("GET", "/api/app/copies/"+sid, nil, "PetalBook-Install", "install-0001").want(t, status, code)
		}
		suspend("suspended")
		info(f.spaceA, "space_disabled", 403)
		f.set(t, "managers")
		info(f.spaceA, "not_found", 404)
		info(f.own, "space_disabled", 403)
		f.set(t, "off")
		info(f.spaceA, "not_found", 404)
		info(f.own, "not_found", 404)
		suspend("active")
		f.set(t, "managers")
		info(f.own, "", 200)
	})
}

// whileRead calls then as the first of r is read.
type whileRead struct {
	r    io.Reader
	then func()
}

func (w *whileRead) Read(p []byte) (int, error) {
	if f := w.then; f != nil {
		w.then = nil
		f()
	}
	return w.r.Read(p)
}

// A copy that a device keeps with a token is answered as one of a space the
// token does not name.
func TestACopyOfASpaceThatIsNotExportedIsUnshared(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newCredFx(t, a)
		_, secret := mkToken(t, f.memA, "write", nil, f.spaceA)
		b := a.bearer(secret, "")
		install := []string{"PetalBook-Install", "install-0001"}
		b.do("PUT", "/api/app/copies/"+f.spaceA, map[string]any{"install": "install-0001", "deviceName": "d"}, install...).want(t, 200, "")
		state := func() (string, any) {
			t.Helper()
			r := b.do("POST", "/api/app/copies/heads", map[string]any{"spaces": []any{map[string]any{"id": f.spaceA}}}, install...).want(t, 200, "")
			m := r.body["spaces"].([]any)[0].(map[string]any)
			return m["state"].(string), m["reason"]
		}
		f.set(t, "off")
		if s, why := state(); s != "unshared" || why != "space" {
			t.Fatalf("%s %v", s, why)
		}
		f.set(t, "readers")
		if s, _ := state(); s != "ok" {
			t.Fatalf("allowed again: %s", s)
		}
	})
}
