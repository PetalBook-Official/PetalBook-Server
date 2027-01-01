package api_test

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What somebody who has a whole space by its link may ask of it, and nothing else
// (Core's docs/api.md, "A whole space by its link"): written here from the contract,
// not taken from the routes.
var linkRoutes = map[string]string{}

func init() {
	for class, l := range map[string]string{
		"read": `GET | GET /pages | GET /pages/groups | GET /pages/{id} | GET /pages/{id}/backlinks | GET /pages/{id}/links | GET /pages/{id}/headings |
			GET /tree | GET /tags | GET /types | GET /views | GET /appearance | GET /sources | GET /templates | GET /templates/{name} | GET /files/{path...}`,
		"own": `PUT /added | DELETE /added | PUT /pin | DELETE /pin | GET /favorites | POST /favorites | DELETE /favorites | PUT /favorites/order |
			GET /pages/{id}/todo | PUT /pages/{id}/todo | DELETE /pages/{id}/todo | DELETE /pages/{id}/draft`,
		"edit": `POST /pages | PUT /pages/{id} | DELETE /pages/{id} | PUT /pages/{id}/draft | POST /pages/{id}/commit | PATCH /pages/{id}/props |
			POST /pages/{id}/move | POST /pages/{id}/assets | POST /folders | DELETE /folders | POST /folders/move | POST /folders/pins | PUT /folders/pins |
			PUT /folders/style | POST /pages/batch | PUT /views | PUT /tags/{tag} | POST /tags/rename | DELETE /tags`,
		"undo": `GET /pages/{id}/history | GET /pages/{id}/versions/{commit}`,
	} {
		for _, r := range strings.Split(l, "|") {
			m, tail, _ := strings.Cut(strings.TrimSpace(r), " ")
			linkRoutes[m+" /api/spaces/{space}"+tail] = class
		}
	}
}

func byLinkPair(access string) map[string]any {
	return map[string]any{"who": "signedIn", "access": access}
}

func (f shareOrg) openByLink(t *testing.T, access string) (link, key string) {
	t.Helper()
	return linkOf(t, f.mem.do("PUT", f.path("/sharing"), byLinkPair(access)).want(t, 200, ""))
}

// Every route of a space, for every person there is, through everything that gives
// or takes the link. A new route is closed until it is entered in linkRoutes.
func TestEveryRouteOfASpaceOpenByItsLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		stranger, blocked, out := a.addUser("stranger", pw, "member"), a.addUser("blake", pw, "member"), a.newClient("")
		ottoID, blockedID := mustUserID(t, a, "otto"), mustUserID(t, a, "blake")
		fx := &routeAccessFx{a: a, space: f.sid, ownerID: mustUserID(t, a, "mem-acme")}
		var routes []api.RouteInfo
		for _, rt := range api.Routes() {
			if rt.Space && !rt.Device {
				routes = append(routes, rt)
			}
		}
		for name := range linkRoutes {
			if !slices.ContainsFunc(routes, func(rt api.RouteInfo) bool { return rt.Method+" "+rt.Pattern == name }) {
				t.Errorf("%s is no route", name)
			}
		}
		checks := 0
		is := func(state, who string, c *client, want func(class string) string) {
			t.Helper()
			a.clock.Advance(61 * time.Minute) // the budget of the time before is over
			for _, rt := range routes {
				name := rt.Method + " " + rt.Pattern
				checks++
				if got, w := fx.decide(t, c, rt), want(linkRoutes[name]); got != w {
					t.Errorf("%s, %s, %s: %s, want %s", state, who, name, got, w)
				}
			}
		}
		nothing := func(string) string { return "404 not_found" }
		reader := func(class string) string {
			switch class {
			case "":
				return "404 not_found"
			case "read", "own":
				return "ok"
			}
			return "403 no_permission"
		}
		editor := func(class string) string {
			if class == "" {
				return "404 not_found"
			}
			return "ok"
		}
		decisions := func(c *client) map[string]string {
			out := map[string]string{}
			for _, rt := range routes {
				out[rt.Method+" "+rt.Pattern] = fx.decide(t, c, rt)
			}
			return out
		}
		same := func(state, who string, c *client, before map[string]string) {
			t.Helper()
			for name, got := range decisions(c) {
				checks++
				if got != before[name] {
					t.Errorf("%s, %s, %s: %s, and %s without the link", state, who, name, got, before[name])
				}
			}
		}
		orgRead := func() (mem, mate map[string]string) {
			f.open(t, "read")
			return decisions(f.mem), decisions(f.mate)
		}
		memRead, mateRead := orgRead()
		f.open(t, "edit")
		mateEdit := decisions(f.mate)
		if mateRead["GET /api/spaces/{space}/members"] != "ok" || mateEdit["POST /api/spaces/{space}/pages"] != "ok" {
			t.Fatal("the organisation's people have nothing to compare with")
		}
		is("open to the organisation", "outside", f.otto, nothing)

		link, key := f.openByLink(t, "read")
		is("read, not opened", "outside", f.otto, nothing)
		for _, c := range []*client{f.otto, blocked, f.mate, f.mem} {
			c.openLink(link, key).want(t, 200, "")
		}
		out.openLink(link, key).want(t, 401, "sign_in_required")
		is("read", "reader", f.otto, reader)
		is("read", "stranger", stranger, nothing)
		is("read", "signed out", out, func(string) string { return "401 unauthenticated" })
		same("read", "member", f.mem, memRead)
		same("read", "organisation", f.mate, mateRead)

		f.openByLink(t, "edit")
		is("edit", "editor", f.otto, editor)
		is("edit", "stranger", stranger, nothing)
		same("edit", "member", f.mem, memRead)
		same("edit", "organisation", f.mate, mateEdit)

		f.mem.do("PUT", f.path("/sharing/blocked/"+blockedID), nil).want(t, 204, "")
		is("edit", "blocked", blocked, nothing)
		blocked.openLink(link, key).want(t, 404, "not_found")
		is("edit, opened again", "blocked", blocked, nothing)

		// A token, and an administrator's view, of the person who opened it.
		f.otto.reverify(t)
		_, secret := mkToken(t, f.otto, "write", nil, f.otto.personalSpace())
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + secret
		is("edit", "a token of the editor", tok, func(string) string { return "403 token_scope" })
		f.otto.reverify(t)
		f.otto.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "spaces": []string{f.sid}}).want(t, 404, "not_found")

		view := f.root.do("POST", "/api/admin/users/"+ottoID+"/view-as", map[string]any{"reason": "looking"}).want(t, 200, "").body["id"].(string)
		f.root.headers[viewAsHeader] = view
		for _, rt := range routes {
			w := "403 view_as_read_only"
			if rt.Viewable {
				w = "404 not_found"
			}
			checks++
			if got := fx.decide(t, f.root, rt); got != w {
				t.Errorf("an administrator's view as the editor, %s %s: %s, want %s", rt.Method, rt.Pattern, got, w)
			}
		}
		if l := f.root.do("GET", "/api/spaces", nil).want(t, 200, ""); strings.Contains(l.raw, f.sid) {
			t.Error("the view lists the space")
		}
		delete(f.root.headers, viewAsHeader)

		// Another link, and an end.
		f.mem.do("POST", f.path("/sharing/link/renew"), nil).want(t, 200, "")
		is("another link", "editor", f.otto, nothing)
		same("another link", "organisation", f.mate, mateEdit)
		f.otto.openLink(link, key).want(t, 404, "not_found")
		link, key = linkOf(t, f.mem.do("GET", f.path("/sharing"), nil))
		f.otto.openLink(link, key).want(t, 200, "")
		is("the new link", "editor", f.otto, editor)
		f.mem.do("PATCH", f.path("/sharing/link"), map[string]any{"ends": a.clock.Now().Add(90 * time.Minute).Format(time.RFC3339)}).want(t, 200, "")
		is("before its end", "editor", f.otto, editor)
		is("after its end", "editor", f.otto, nothing)
		f.mem.do("PATCH", f.path("/sharing/link"), map[string]any{"ends": nil}).want(t, 200, "")

		// The settings of the organisation and of the site: at the next request.
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "organization"})
		is("editing for the organisation", "editor", f.otto, reader)
		same("editing for the organisation", "organisation", f.mate, mateEdit)
		f.tenantSetting(t, "sharing.maxEdit", map[string]any{"value": "signedIn"})
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "organization"})
		is("open to the organisation at most", "editor", f.otto, nothing)
		same("open to the organisation at most", "organisation", f.mate, mateEdit)
		f.tenantSetting(t, "sharing.maxOpen", map[string]any{"value": "signedIn"})
		f.root.reverify(t)
		f.root.do("PUT", "/api/admin/settings/sharing.maxOpen", map[string]any{"value": "organization", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		is("the site's limit", "editor", f.otto, nothing)
		f.root.do("PUT", "/api/admin/settings/sharing.maxOpen", map[string]any{"value": "signedIn", "lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
		is("without the limits", "editor", f.otto, editor)

		// Deleted and restored, a takedown, and another organisation.
		f.root.reverify(t)
		item := f.root.do("DELETE", "/api/admin/spaces/"+f.sid, nil).want(t, 200, "").body["id"].(string)
		is("in the recycle bin", "editor", f.otto, nothing)
		f.root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
		is("restored", "editor", f.otto, editor)
		is("restored", "blocked", blocked, nothing)
		f.root.reverify(t)
		f.root.do("POST", "/api/admin/spaces/"+f.sid+"/publishing/takedown", map[string]any{"reason": "x"}).want(t, 204, "")
		is("taken down", "editor", f.otto, nothing)
		f.root.do("DELETE", "/api/admin/spaces/"+f.sid+"/publishing/takedown", nil).want(t, 204, "")
		is("lifted", "editor", f.otto, editor)

		// Beside the space's own: the member who is themselves in the path of a route about members.
		f.otto.do("DELETE", f.path("/members/"+ottoID), nil).want(t, 404, "not_found")

		f.otto.do("DELETE", "/api/shared/"+f.sid+"/me", nil).want(t, 204, "")
		is("left", "editor", f.otto, nothing)
		f.otto.openLink(link, key).want(t, 200, "")

		f.root.reverify(t)
		other := newOrgFx(t, a, f.root, "other")
		moveSpaceTo(t, f, other.id, "mem-other")
		is("moved to another organisation", "editor", f.otto, nothing)
		is("moved to another organisation", "of the one before", f.mate, nothing)
		f.otto.openLink(link, key).want(t, 404, "not_found")
		t.Logf("%d decisions over %d routes", checks, len(routes))
	})
}

// Every route that names a space, asked for real by somebody who edits the space by
// its link: what is closed says nothing of the space, and what is open names nobody
// by address.
func TestWhatAnEditorByTheLinkIsTold(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	f.mem.do("PATCH", f.path(""), map[string]any{"name": "Handbook"}).want(t, 200, "")
	link, key := f.openByLink(t, "edit")
	f.otto.openLink(link, key).want(t, 200, "")
	secrets := append(slices.Clone(f.secrets), "Handbook", "acme")
	for _, rt := range api.Routes() {
		name := rt.Method + " " + rt.Pattern
		if !strings.Contains(rt.Pattern, "{space}") || rt.Public {
			continue
		}
		class := linkRoutes[name]
		if class != "" && rt.Method != "GET" {
			continue
		}
		path := strings.NewReplacer("{space}", f.sid, "{id}", f.id, "{path...}", strings.TrimPrefix(f.used, "/"), "{user}", mustUserID(t, a, "mem-acme"), "{tenant}", f.id0(), "{group}", fakeID,
			"{name}", "x", "{tag}", "x", "{commit}", "0000000").Replace(rt.Pattern)
		var body any
		if rt.Method != "GET" {
			body = map[string]any{}
		}
		r := f.otto.do(rt.Method, path, body)
		if class != "" {
			if strings.Contains(r.raw, "@") || strings.Contains(r.raw, "email") {
				t.Errorf("%s names an address: %s", name, r.raw)
			}
			continue
		}
		if (name == "DELETE /api/account/space-invites/{space}" || name == "DELETE /api/shared/{space}/{id}/accept" || name == "DELETE /api/shared/{space}/me") && r.code == 204 {
			continue // their own, and the same for every space
		}
		if r.code != 401 && r.code != 403 && r.code != 404 && r.code != 415 {
			t.Errorf("%s: %d %s", name, r.code, r.raw)
		}
		for _, s := range secrets {
			if strings.Contains(r.raw, s) {
				t.Errorf("%s contains %q: %s", name, s, r.raw)
			}
		}
	}
}

// The routes the link opens that change something have a cost, or are of what is
// the person's own.
func TestEveryChangeByALinkHasACost(t *testing.T) {
	for name, class := range linkRoutes {
		if strings.HasPrefix(name, "GET ") {
			continue
		}
		cost, free := api.LinkCostOf(name)
		if cost == (class == "own") || free != (class == "own") {
			t.Errorf("%s (%s): a cost %v, free %v", name, class, cost, free)
		}
	}
}

func moveSpaceTo(t *testing.T, f *sharedFx, tenant, owner string) {
	t.Helper()
	r := f.root.do("POST", "/api/admin/spaces/"+f.sid+"/move-tenant", map[string]any{"tenant": tenant, "owner": mustUserID(t, f.a, owner)})
	if j := waitJob(t, f.root, r.want(t, 202, "").body["job"].(map[string]any)["id"].(string)); j["state"] != "done" {
		t.Fatalf("%v", j)
	}
}

func theSpace(t *testing.T, r result) map[string]any {
	t.Helper()
	return r.want(t, 200, "").body["space"].(map[string]any)
}

// The answers: the sharing of the space and its link, the Space of who came by it,
// their lists and search, who opened it, and the audit log.
func TestASpaceByItsLinkOverTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		ottoID := mustUserID(t, a, "otto")
		sh := f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, "").body
		if sh["link"] != nil || sh["takenDown"] != false || sh["canLink"] != true || fmt.Sprint(sh["choices"]) != "[map[access:[] who:members] map[access:[read edit] who:organization] map[access:[read edit] who:signedIn]]" {
			t.Fatalf("%v", sh)
		}
		link, key := f.openByLink(t, "edit")
		f.mem.do("PUT", f.path("/sharing"), byLinkPair("edit")).want(t, 200, "")
		if l, k := linkOf(t, f.mem.do("GET", f.path("/sharing"), nil)); l != link || k != key {
			t.Fatal("asking for what holds made another link")
		}
		if r := f.otto.openLink(link, key).want(t, 200, ""); fmt.Sprint(r.body) != fmt.Sprint(map[string]any{"kind": "space", "space": f.sid, "page": "", "access": "edit", "guest": false}) {
			t.Fatal(r.raw)
		}
		sp := theSpace(t, f.otto.do("GET", f.path(""), nil))
		if sp["role"] != "editor" || sp["viaLink"] != true || sp["viaOrganization"] != false || sp["added"] != false || sp["storeAfter"] != float64(6) || sp["readOnly"] != nil ||
			fmt.Sprint(sp["openTo"]) != "map[access:edit who:signedIn]" || fmt.Sprint(sp["permissions"]) != "[read write]" || sp["canExport"] != true {
			t.Fatalf("%v", sp)
		}
		if sp := theSpace(t, f.mate.do("GET", f.path(""), nil)); sp["viaLink"] != false || sp["viaOrganization"] != true || sp["storeAfter"] != nil {
			t.Fatalf("the organisation's person: %v", sp)
		}
		// In nobody's list by itself, and in theirs once they add it.
		if n := listLen(t, f.mate, "/api/spaces/open", "spaces"); n != 0 {
			t.Fatalf("listed as open: %d", n)
		}
		spaces, found := func(c *client, tenant string) string {
			t.Helper()
			var out []string
			for _, x := range in(c, tenant).want(t, 200, "").body["spaces"].([]any) {
				out = append(out, x.(map[string]any)["name"].(string))
			}
			return fmt.Sprint(out)
		}, func(c *client) int {
			t.Helper()
			return listLen(t, c, "/api/search?q=names", "groups")
		}
		before := spaces(f.otto, store.DefaultTenantID)
		if strings.Contains(before, "Reorganisation") || found(f.otto) != 0 {
			t.Fatal("listed or searched before it was added:", before)
		}
		f.otto.do("PUT", f.path("/added"), nil).want(t, 204, "")
		if got := spaces(f.otto, store.DefaultTenantID); !strings.Contains(got, "Reorganisation") {
			t.Fatal("not listed:", got)
		}
		if n := found(f.otto); n != 1 {
			t.Fatalf("searched in %d spaces", n)
		}
		shared := f.otto.do("GET", "/api/shared", nil).want(t, 200, "").body["items"].([]any)
		if len(shared) != 1 || shared[0].(map[string]any)["kind"] != "space" || shared[0].(map[string]any)["page"] != "" || shared[0].(map[string]any)["title"] != "Reorganisation" || shared[0].(map[string]any)["access"] != "edit" {
			t.Fatalf("%v", shared)
		}
		if _, has := shared[0].(map[string]any)["icon"]; has {
			t.Fatalf("an icon the space does not have: %v", shared)
		}
		f.mem.do("PUT", f.path("/icon"), map[string]any{"emoji": "🌸"}).want(t, 200, "")
		shared = f.otto.do("GET", "/api/shared", nil).want(t, 200, "").body["items"].([]any)
		if len(shared) != 1 || fmt.Sprint(shared[0].(map[string]any)["icon"]) != "map[emoji:🌸]" {
			t.Fatalf("the icon of the space: %v", shared)
		}
		// Their own to-do on a page of it.
		f.otto.do("PUT", f.path("/pages/"+f.id+"/todo"), map[string]any{"remindAt": nil}).want(t, 200, "")
		if l := f.otto.do("GET", "/api/todos", nil).want(t, 200, "").body["items"].([]any); len(l) != 1 || l[0].(map[string]any)["access"] != "ok" {
			t.Fatalf("%v", l)
		}

		// Who opened it: names, and no address.
		l := f.mem.do("GET", f.path("/sharing/opened"), nil).want(t, 200, "")
		if p := l.body["people"].([]any); len(p) != 1 || p[0].(map[string]any)["id"] != ottoID || strings.Contains(l.raw, "@") {
			t.Fatal(l.raw)
		}
		if r := f.mem.do("GET", f.path("/sharing"), nil).want(t, 200, ""); r.body["link"].(map[string]any)["opened"] != float64(1) {
			t.Fatal(r.raw)
		}
		// Somebody who manages members and not the space is told that there is a link, and no more.
		f.mem.adds(t, f.sid, "mate", "editor")
		if r := f.mate.do("GET", f.path("/sharing"), nil).want(t, 200, ""); r.body["link"].(map[string]any)["url"] != "" || r.body["link"].(map[string]any)["opened"] != float64(0) || r.body["canLink"] != false {
			t.Fatal(r.raw)
		}
		f.mate.do("GET", f.path("/sharing/opened"), nil).want(t, 403, "no_permission")
		f.mate.do("POST", f.path("/sharing/link/renew"), nil).want(t, 403, "no_permission")
		// An administrator who is no member narrows it and does not widen it.
		if r := f.adm.do("GET", f.path("/sharing"), nil).want(t, 200, ""); r.body["narrowOnly"] != true || r.body["canLink"] != false || r.body["link"].(map[string]any)["url"] != "" {
			t.Fatal(r.raw)
		}
		f.adm.do("PUT", f.path("/sharing"), byLinkPair("read")).want(t, 200, "")
		f.adm.do("PUT", f.path("/sharing"), byLinkPair("edit")).want(t, 403, "takeover_required")
		f.adm.do("PUT", f.path("/sharing"), general("edit")).want(t, 403, "takeover_required")

		f.mem.do("PUT", f.path("/sharing"), map[string]any{"who": "anyone", "access": "read"}).want(t, 400, "invalid")
		f.mem.do("POST", "/api/spaces", map[string]any{"name": "New", "general": byLinkPair("read")}).want(t, 400, "invalid")
		f.mem.do("PATCH", f.path("/sharing/link"), map[string]any{"ends": "yesterday"}).want(t, 400, "invalid")
		f.mem.do("PUT", f.path("/sharing/blocked/"+mustUserID(t, a, "mem-acme")), nil).want(t, 404, "user_not_found")
		f.mem.do("PUT", f.path("/sharing/blocked/"+ottoID), nil).want(t, 204, "")
		if got := spaces(f.otto, store.DefaultTenantID); strings.Contains(got, "Reorganisation") {
			t.Fatal("blocked, still listed:", got)
		}
		f.otto.do("DELETE", "/api/shared/"+f.sid+"/me", nil).want(t, 404, "not_found")
		f.mem.do("DELETE", f.path("/sharing/blocked/"+ottoID), nil).want(t, 204, "")
		f.mem.do("PUT", f.path("/sharing"), general("none")).want(t, 200, "")
		f.mem.do("PATCH", f.path("/sharing/link"), map[string]any{"ends": nil}).want(t, 404, "not_found")
		f.otto.openLink(link, key).want(t, 404, "not_found")

		a.auth.FlushAudit(ctxBG)
		var kinds []string
		for _, x := range f.root.do("GET", "/api/admin/audit?space="+f.sid+"&limit=100&tenant="+f.id0(), nil).want(t, 200, "").body["items"].([]any) {
			e := x.(map[string]any)
			d, _ := e["detail"].(map[string]any)
			if k := e["kind"].(string); d["space"] == f.sid && (strings.HasPrefix(k, "link_") || k == "space_sharing_changed") {
				if _, page := d["page"]; page {
					t.Errorf("%s has a page: %v", k, d)
				}
				kinds = append(kinds, k)
			}
		}
		slices.Sort(kinds)
		if got := fmt.Sprint(kinds); got != "[link_created link_ended link_person_blocked link_person_unblocked space_sharing_changed space_sharing_changed space_sharing_changed]" {
			t.Fatal(got)
		}
	})
}

// What an editor by the link may write: the budget, the room of people from outside,
// drafts, and an answer given again from memory.
func TestTheBudgetOfAnEditorByTheLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openByLink(t, "edit")
		f.otto.openLink(link, key).want(t, 200, "")
		mk := func(c *client, title string, extra ...string) result {
			t.Helper()
			return c.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": title}, "body": "x"}, extra...)
		}
		// 60 an hour. The first is asked twice with one id, and counts once.
		first := mk(f.otto, "0", "PetalBook-Request", "01JF6Q2R9T0123456789ABCDEF").want(t, 201, "")
		if r := mk(f.otto, "0", "PetalBook-Request", "01JF6Q2R9T0123456789ABCDEF").want(t, 201, ""); r.body["id"] != first.body["id"] {
			t.Fatal("made twice")
		}
		// A draft and its commit: one change, and the draft has a line of its own.
		id := first.body["id"].(string)
		cur := f.otto.do("GET", f.path("/pages/"+id), nil).want(t, 200, "").body
		d := f.otto.do("PUT", f.path("/pages/"+id+"/draft"), map[string]any{"baseRev": cur["rev"], "meta": map[string]any{"title": "0"}, "body": "typed"}).want(t, 200, "").body
		f.otto.do("POST", f.path("/pages/"+id+"/commit"), map[string]any{"version": d["version"]}).want(t, 200, "")
		f.otto.do("POST", f.path("/pages/"+f.id+"/assets?name=a.png"), "bytes", "Content-Type", "application/octet-stream").want(t, 201, "")
		n := 0
		for ; n < 60; n++ {
			if r := mk(f.otto, fmt.Sprint(n)); r.code != 201 {
				if r.want(t, 429, "link_limit"); r.resp.Header.Get("Retry-After") == "" {
					t.Fatal("no Retry-After")
				}
				break
			}
		}
		if n < 55 || n > 58 {
			t.Fatalf("stopped after %d", n)
		}
		mk(f.mem, "a member has none").want(t, 201, "")
		a.clock.Advance(61 * time.Minute)
		// Deleting and moving pages costs five each, also in a folder.
		f.otto.do("DELETE", f.path("/pages/"+id), nil).want(t, 204, "")
		f.otto.do("POST", f.path("/folders/move"), map[string]any{"from": "Personnel", "to": "People"}).want(t, 200, "")
		left := 60 - 5 - 10
		for range left {
			mk(f.otto, "more").want(t, 201, "")
		}
		mk(f.otto, "more").want(t, 429, "link_limit")

		// Who wrote a version is told by name, never by address.
		sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
		if err != nil {
			t.Fatal(err)
		}
		err = sp.Flush()
		release()
		if err != nil {
			t.Fatal(err)
		}
		for tail, name := range map[string]string{"": `"lastEditor":{`, "/history": "mem-acme"} {
			if r := f.otto.do("GET", f.path("/pages/"+f.id+tail), nil).want(t, 200, ""); strings.Contains(r.raw, "@") || !strings.Contains(r.raw, name) {
				t.Fatalf("%q: %s", tail, r.raw)
			}
		}

		// Only reading: refused in the middle of what they were writing, too.
		a.clock.Advance(61 * time.Minute)
		page := mk(f.otto, "Last").want(t, 201, "").body
		f.otto.do("PUT", f.path("/pages/"+page["id"].(string)+"/draft"), map[string]any{"baseRev": page["rev"], "meta": map[string]any{"title": "Last"}, "body": "typed"}).want(t, 200, "")
		f.openByLink(t, "read")
		mk(f.otto, "no").want(t, 403, "no_permission")
		f.otto.do("GET", f.path("/pages/"+page["id"].(string)+"/history"), nil).want(t, 403, "no_permission")
		a.clock.Advance(time.Hour)
		a.drafts.Sweep(ctxBG)
		if got := f.mem.do("GET", f.path("/pages/"+page["id"].(string)), nil).want(t, 200, ""); strings.Contains(fmt.Sprint(got.body["body"]), "typed") {
			t.Fatal("a draft was written by somebody who only reads by now")
		}
	})
}

// People from outside stop before the organisation's do, are told so in the Space
// without its numbers, and may still delete.
func TestAnEditorByTheLinkStopsBeforeAQuota(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	link, key := f.openByLink(t, "edit")
	f.otto.openLink(link, key).want(t, 200, "")
	page := func(c *client, body string) result {
		return c.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": "More"}, "body": body})
	}
	id := page(f.otto, "x").want(t, 201, "").body["id"].(string)
	const limit = 1 << 20
	f.root.do("PUT", "/api/admin/tenants/"+f.id0()+"/settings/quota.bytes", map[string]any{"value": limit}).want(t, 200, "")
	if _, err := a.st.RecordMeasurement(ctxBG, f.sid, store.Measurement{Bytes: limit * 95 / 100, Pages: 3, HavePages: true, At: a.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	page(f.otto, "small").want(t, 507, "quota_exceeded")
	f.otto.do("POST", f.path("/pages/"+f.id+"/assets?name=a.png"), "bytes", "Content-Type", "application/octet-stream").want(t, 507, "quota_exceeded")
	ro, _ := theSpace(t, f.otto.do("GET", f.path(""), nil))["readOnly"].(map[string]any)
	if ro == nil || ro["limit"] != float64(0) || ro["used"] != float64(0) {
		t.Fatalf("%v", ro)
	}
	if sp := theSpace(t, f.mem.do("GET", f.path(""), nil)); sp["readOnly"] != nil {
		t.Fatalf("a member: %v", sp["readOnly"])
	}
	page(f.mem, "small").want(t, 201, "")
	f.otto.do("DELETE", f.path("/pages/"+id), nil).want(t, 204, "")
}

// A person's own session and nothing else counts the link; the picture and a report
// are beside the space's routes.
func TestWhatElseCountsTheLinkOfASpace(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	f := newSharedFx(t, a)
	link, key := f.openByLink(t, "read")
	f.mem.putImage(f.path("/icon"), picture(t, 300, 200, pink), "image/png").want(t, 200, "")
	report := rpBody(map[string]any{"kind": "page", "space": f.sid, "page": f.id}, "spam")
	f.otto.do("GET", "/api/avatars/spaces/"+f.sid, nil).want(t, 404, "not_found")
	f.otto.do("POST", "/api/reports", report).want(t, 404, "not_found")
	f.otto.openLink(link, key).want(t, 200, "")
	f.otto.do("GET", "/api/avatars/spaces/"+f.sid, nil).want(t, 200, "")
	f.otto.do("POST", "/api/reports", report).want(t, 201, "")

	// Nothing of the space reaches the notifications, the account's data or the people lists of who came by the link.
	f.otto.do("PUT", f.path("/added"), nil).want(t, 204, "")
	for _, path := range []string{"/api/notifications", "/api/notifications?kind=problems", "/api/people?q=mem", "/api/spaces/open"} {
		if r := f.otto.do("GET", path, nil); strings.Contains(r.raw, f.sid) || strings.Contains(r.raw, "mem-acme") {
			t.Errorf("%s: %s", path, r.raw)
		}
	}
	// Nor is a member's list of people told of them.
	for _, tail := range []string{"/members", "/members/effective"} {
		if r := f.mem.do("GET", f.path(tail), nil).want(t, 200, ""); strings.Contains(r.raw, "otto") {
			t.Errorf("%s: %s", tail, r.raw)
		}
	}
}

// A shared space of the personal home has a link and no organisation; a viewer who
// opens it writes by the link, and reads again without it.
func TestTheLinkOfASpaceOfThePersonalHomeOverTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		otto, vera := a.addUser("otto", pw, "member"), a.addUser("vera", pw, "member")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Holiday"}).want(t, 201, "").body["id"].(string)
		root.adds(t, sid, "vera", "viewer")
		p := "/api/spaces/" + sid
		if got := fmt.Sprint(root.do("GET", p+"/sharing", nil).want(t, 200, "").body["choices"]); got != "[map[access:[] who:members] map[access:[read edit] who:signedIn]]" {
			t.Fatal(got)
		}
		root.do("PUT", p+"/sharing", general("read")).want(t, 409, "no_organization")
		link, key := linkOf(t, root.do("PUT", p+"/sharing", byLinkPair("edit")).want(t, 200, ""))
		make := func(c *client) result {
			return c.do("POST", p+"/pages", map[string]any{"folder": "", "meta": map[string]any{"title": "Packing"}, "body": "x"})
		}
		make(vera).want(t, 403, "no_permission")
		for _, c := range []*client{otto, vera} {
			c.openLink(link, key).want(t, 200, "")
			make(c).want(t, 201, "")
		}
		sp := theSpace(t, vera.do("GET", p, nil))
		if sp["role"] != "viewer" || sp["directRole"] != "viewer" || sp["viaLink"] != true || sp["storeAfter"] != float64(6) || fmt.Sprint(sp["permissions"]) != "[read write]" {
			t.Fatalf("%v", sp)
		}
		vera.do("GET", p+"/members", nil).want(t, 200, "")
		otto.do("GET", p+"/members", nil).want(t, 404, "not_found")
		root.do("PUT", p+"/sharing", general("none")).want(t, 200, "")
		make(vera).want(t, 403, "no_permission")
		vera.do("GET", p+"/pages", nil).want(t, 200, "")
		otto.do("GET", p+"/pages", nil).want(t, 404, "not_found")
	})
}

// A session that is for one organisation only, and one that is held, have nothing by
// the link of a space elsewhere.
func TestASessionThatIsNotFullHasNoSpaceByALink(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	a := newAcc(t, storetest.Open(t, "sqlite"), providersOpts())
	f := newAutoLinkFx(t, a, idp)
	f.personal(t, "vera", "vera@acme.example", true, false)
	scoped := a.newClient("")
	if loc := idp.signIn2(t, scoped, "acme-sso", "vera", nil); loc != "/" {
		t.Fatal(loc)
	}
	full := a.newClient("")
	full.do("POST", "/api/login", map[string]any{"identifier": "vera", "password": pw}).want(t, 200, "")
	sid := f.root.do("POST", "/api/spaces", map[string]any{"name": "Holiday"}).want(t, 201, "").body["id"].(string)
	link, key := linkOf(t, f.root.do("PUT", "/api/spaces/"+sid+"/sharing", byLinkPair("edit")).want(t, 200, ""))
	scoped.openLink(link, key).want(t, 403, "session_scoped")
	full.openLink(link, key).want(t, 200, "")
	full.do("GET", "/api/spaces/"+sid, nil).want(t, 200, "")
	for _, p := range []string{"", "/pages", "/tree"} {
		if r := scoped.do("GET", "/api/spaces/"+sid+p, nil); r.code != 404 && r.code != 403 || strings.Contains(r.raw, "Holiday") {
			t.Fatal(p, r.code, r.raw)
		}
	}
}

// onRead does something once the body is asked for, and then gives it.
type onRead struct {
	io.Reader
	do func()
}

func (r *onRead) Read(p []byte) (int, error) {
	if r.do != nil {
		r.do()
		r.do = nil
	}
	return r.Reader.Read(p)
}

// Whether the link still lets them is asked again once the body is here: it may be
// long in coming.
func TestAChangeByTheLinkAsksAgainOnceItsBodyIsHere(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	f := newSharedFx(t, a)
	ottoID := mustUserID(t, a, "otto")
	link, key := f.openByLink(t, "edit")
	f.otto.openLink(link, key).want(t, 200, "")
	pages := func() int { return listLen(t, f.mem, f.path("/pages"), "items") }
	was := pages()
	for name, c := range map[string]struct {
		end, back func()
		code      int
		err       string
	}{
		"blocked": {func() { f.mem.do("PUT", f.path("/sharing/blocked/"+ottoID), nil).want(t, 204, "") },
			func() { f.mem.do("DELETE", f.path("/sharing/blocked/"+ottoID), nil).want(t, 204, "") }, 404, "not_found"},
		"only reading": {func() { f.openByLink(t, "read") }, func() { f.openByLink(t, "edit") }, 403, "no_permission"},
	} {
		body := &onRead{strings.NewReader(`{"folder":"","meta":{"title":"Late"},"body":"x"}`), c.end}
		f.otto.do("POST", f.path("/pages"), body).want(t, c.code, c.err)
		if body.do != nil {
			t.Errorf("%s: the body was not read", name)
		}
		c.back()
		body = &onRead{strings.NewReader("bytes"), c.end}
		f.otto.do("POST", f.path("/pages/"+f.id+"/assets?name=late.png"), body, "Content-Type", "application/octet-stream").want(t, c.code, c.err)
		c.back()
	}
	if n := pages(); n != was {
		t.Fatalf("%d pages, and %d before", n, was)
	}
	f.otto.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": map[string]any{"title": "Now"}, "body": "x"}).want(t, 201, "")
}

// A change that an hour's budget never holds is refused as that, with the most that is possible, and costs nothing.
func TestAChangeByTheLinkThatNeverFits(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	f := newSharedFx(t, a)
	link, key := f.openByLink(t, "edit")
	f.otto.openLink(link, key).want(t, 200, "")
	var ids []string
	for i := range 13 {
		ids = append(ids, f.mem.do("POST", f.path("/pages"), map[string]any{"folder": "Many", "meta": map[string]any{"title": fmt.Sprint("P", i)}, "body": "x"}).want(t, 201, "").body["id"].(string))
	}
	many := make([]string, 61)
	for i := range many {
		many[i] = fmt.Sprintf("%010d", i)
	}
	never := func(r result, most int) {
		t.Helper()
		if cur, _ := r.want(t, 409, "link_pages_limit").body["current"].(map[string]any); cur["max"] != float64(most) || r.resp.Header.Get("Retry-After") != "" {
			t.Fatal(r.raw)
		}
	}
	never(f.otto.do("DELETE", f.path("/folders?path=Many&recursive=true"), nil), 12)
	never(f.otto.do("POST", f.path("/folders/move"), map[string]any{"from": "Many", "to": "More"}), 12)
	never(f.otto.do("POST", f.path("/pages/batch"), map[string]any{"op": "delete", "ids": ids}), 12)
	never(f.otto.do("POST", f.path("/pages/batch"), map[string]any{"op": "move", "ids": ids, "folder": ""}), 12)
	never(f.otto.do("POST", f.path("/pages/batch"), map[string]any{"op": "set", "ids": many, "key": "a", "value": "b"}), 60)
	never(f.otto.do("POST", f.path("/tags/rename"), map[string]any{"from": "a", "to": "b", "pages": 61}), 60)
	never(f.otto.do("DELETE", f.path("/tags?tag=a&pages=61"), nil), 60)
	// The most that is possible is.
	f.otto.do("POST", f.path("/pages/batch"), map[string]any{"op": "delete", "ids": ids[:12]}).want(t, 200, "")
	f.otto.do("DELETE", f.path("/pages/"+ids[12]), nil).want(t, 429, "link_limit")
	a.clock.Advance(61 * time.Minute)
	f.otto.do("DELETE", f.path("/folders?path=Many&recursive=true"), nil).want(t, 204, "")
}

// What a member had not saved of a page that somebody else deletes is kept for them,
// and nobody is told: neither who deletes, nor by the link nor as a member.
func TestADeletedPageLeavesWhatOthersHadNotSaved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openByLink(t, "edit")
		f.otto.openLink(link, key).want(t, 200, "")
		f.mem.adds(t, f.sid, "mate", "editor")
		typed := func(c *client, folder string) (id string) {
			t.Helper()
			p := f.mem.do("POST", f.path("/pages"), map[string]any{"folder": folder, "meta": map[string]any{"title": "Mine"}, "body": "x"}).want(t, 201, "").body
			id = p["id"].(string)
			c.do("PUT", f.path("/pages/"+id+"/draft"), map[string]any{"baseRev": p["rev"], "meta": map[string]any{"title": "Mine"}, "body": "only here\n"}).want(t, 200, "")
			return id
		}
		for i, del := range []func(c *client, id string) result{
			func(c *client, id string) result { return c.do("DELETE", f.path("/pages/"+id), nil) },
			func(c *client, id string) result {
				return c.do("POST", f.path("/pages/batch"), map[string]any{"op": "delete", "ids": []string{id}})
			},
			func(c *client, id string) result {
				return c.do("DELETE", f.path("/folders?path=Away&recursive=true"), nil)
			},
		} {
			for who, c := range map[string]*client{"by the link": f.otto, "a member": f.mate} {
				a.clock.Advance(61 * time.Minute)
				id := typed(f.mem, "Away")
				if r := del(c, id); r.code >= 300 || strings.Contains(r.raw, "draft") {
					t.Fatalf("%d %s: %d %s", i, who, r.code, r.raw)
				}
				if r := c.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found"); strings.Contains(r.raw, "draft") {
					t.Fatalf("%d %s is told: %s", i, who, r.raw)
				}
				d, _ := f.mem.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found").body["draft"].(map[string]any)
				if d == nil || d["body"] != "only here\n" {
					t.Fatalf("%d %s: the author has %v", i, who, d)
				}
				f.mem.do("POST", f.path("/pages"), map[string]any{"folder": "", "meta": d["meta"], "body": d["body"]})
				f.mem.do("DELETE", f.path("/pages/"+id+"/draft?version="+d["version"].(string)), nil).want(t, 204, "")
				if r := f.mem.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found"); strings.Contains(r.raw, "draft") {
					t.Fatal(r.raw)
				}
			}
		}
		// One's own goes with the page.
		id := typed(f.otto, "Away")
		f.otto.do("DELETE", f.path("/pages/"+id), nil).want(t, 204, "")
		if r := f.otto.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found"); strings.Contains(r.raw, "draft") {
			t.Fatal(r.raw)
		}
		// And who has the space no more gets nothing, their own text included.
		a.clock.Advance(61 * time.Minute)
		id = typed(f.otto, "Away")
		f.mem.do("DELETE", f.path("/pages/"+id), nil).want(t, 204, "")
		if r := f.otto.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found"); !strings.Contains(r.raw, "only here") {
			t.Fatal(r.raw)
		}
		f.openByLink(t, "read")
		f.open(t, "none")
		if r := f.otto.do("GET", f.path("/pages/"+id), nil).want(t, 404, "not_found"); strings.Contains(r.raw, "draft") {
			t.Fatal(r.raw)
		}
	})
}

// Whoever reads the space by its link is not told what of it is public, and the largest file of who edits one page of it
// is the organisation's.
func TestAReaderOfTheSpaceByItsLinkWhoEditsOnePage(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), pubOpts())
	a.setSetting(t, "attachments.types", []string{"*"})
	f := newSharedFx(t, a)
	nina := f.editors(t)
	link, key := f.openByLink(t, "read")
	nina.openLink(link, key).want(t, 200, "")
	setFileLimit(t, f.root, f.id0(), 3000).want(t, 200, "")
	// A larger one of their own is for their own spaces.
	f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "nina"), map[string]any{"quota": map[string]any{"fileBytes": 6000}}).want(t, 200, "")
	up := f.path("/pages/" + f.id + "/assets?name=")
	if r := nina.do("POST", up+"a.bin", strings.Repeat("x", 3001), "Content-Type", "application/octet-stream").want(t, 413, "file_too_large"); r.body["limit"] != float64(3000) {
		t.Fatal(r.raw)
	}
	nina.do("POST", up+"b.bin", strings.Repeat("x", 3000), "Content-Type", "application/octet-stream").want(t, 201, "")

	f.mem.do("PUT", f.path("/publishing"), map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 200, "")
	f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": true}).want(t, 200, "")
	a.h.WaitPublic()
	if p := f.mem.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, ""); p.body["public"] == nil {
		t.Fatalf("not published: %s", p.raw)
	}
	for _, tail := range []string{"/pages/" + f.id, "/pages?folder=Personnel/Layoffs"} {
		if r := nina.do("GET", f.path(tail), nil).want(t, 200, ""); strings.Contains(r.raw, "/p/handbook") {
			t.Errorf("%s says what is public: %s", tail, r.raw)
		}
	}
}

// The data of an account counts no link: what it says of a space is what the person has without it.
func TestTheDataOfAnAccountCountsNoLink(t *testing.T) {
	t.Parallel()
	a := newAcc(t, storetest.Open(t, "sqlite"), accOpts{})
	// Of the personal home: a space of an organisation is left out for another reason already.
	root := a.setup("root", pw)
	otto := a.addUser("otto", pw, "member")
	sid := root.do("POST", "/api/spaces", map[string]any{"name": "Reorganisation"}).want(t, 201, "").body["id"].(string)
	page := newPage(t, root, sid, "Whom")["id"].(string)
	link, key := linkOf(t, root.do("PUT", spacePath(sid)+"/sharing", byLinkPair("edit")).want(t, 200, ""))
	otto.openLink(link, key).want(t, 200, "")
	otto.do("PUT", spacePath(sid)+"/added", nil).want(t, 204, "")
	otto.do("PUT", spacePath(sid)+"/pages/"+page+"/todo", map[string]any{"remindAt": nil}).want(t, 200, "")
	otto.reverify(t)
	id := jobIDOf(otto.do("POST", "/api/account/export", nil).want(t, 202, ""))
	if done := waitMine(t, otto, id); done["state"] != "ready" {
		t.Fatalf("%v", done)
	}
	files := unzipped(t, []byte(otto.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "").raw))
	if !strings.Contains(files["todos.json"], `"lost"`) {
		t.Errorf("the to-do: %s", files["todos.json"])
	}
	for name, text := range files {
		if strings.Contains(text, "Reorganisation") || strings.Contains(text, sid) {
			t.Errorf("%s names the space: %s", name, text)
		}
	}
}
