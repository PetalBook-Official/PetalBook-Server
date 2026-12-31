package api_test

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// What the managers of a space say of third-party apps in it (Core's docs/api.md, "Third-party
// apps and tokens: who limits them, who disconnects them").

type spaceThirdPartyFx struct {
	*thirdPartyFx
	// Grants of mem-a, a member of Space A who does not manage it: one that
	// names Space A and their own spaces, one that names Space A alone.
	both, only granted
	bothID     string
	path       string
}

func newSpaceThirdPartyFx(t *testing.T, a *acc) *spaceThirdPartyFx {
	t.Helper()
	f := &spaceThirdPartyFx{thirdPartyFx: newThirdPartyFx(t, a)}
	f.both = grantAt(t, a, f.memA, "one.example", "write", f.spaceA, f.own, f.other)
	f.only = grantAt(t, a, f.memA, "two.example", "read", f.spaceA)
	f.bothID = grantOf(t, f.memA, "one.example")["id"].(string)
	f.path = spacePath(f.spaceA) + "/third-party"
	return f
}

func (f *spaceThirdPartyFx) spaceGrants(t *testing.T, query string) (result, []map[string]any) {
	t.Helper()
	r := f.admA.do("GET", f.path+"/grants"+query, nil).want(t, 200, "")
	return r, objects(t, r.body["items"])
}

// clean: the answer says nothing of the grant's other spaces.
func (f *spaceThirdPartyFx) clean(t *testing.T, r result) {
	t.Helper()
	for _, s := range []string{f.own, f.other, f.spaceB, f.tenB, "bee.example"} {
		if strings.Contains(r.raw, s) {
			t.Fatalf("an answer names %q: %s", s, r.raw)
		}
	}
}

func TestWhoReachesTheThirdPartyAppsOfASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newSpaceThirdPartyFx(t, a)
		grantAt(t, a, f.memB, "bee.example", "write", f.spaceB)
		_, mine := mkToken(t, f.admA, "write", nil, f.spaceA)
		phone := a.signInApp(t, "adm-a")
		for _, r := range []struct {
			method, path string
			body         any
		}{
			{"GET", f.path, nil},
			{"PUT", f.path + "/access", map[string]any{"value": "off"}},
			{"GET", f.path + "/grants", nil},
			{"DELETE", f.path + "/grants/" + f.bothID, map[string]any{}},
			{"DELETE", f.path + "/grants?all=true", map[string]any{}},
		} {
			a.newClient("").do(r.method, r.path, r.body).want(t, 401, "unauthenticated")
			f.memA.do(r.method, r.path, r.body).want(t, 403, "no_permission")
			for _, c := range []*client{f.memB, f.admB} {
				c.do(r.method, r.path, r.body).want(t, 404, "not_found")
			}
			a.bearer(mine, "").do(r.method, r.path, r.body).want(t, 403, "token_scope")
			if got := f.oauth().do(r.method, r.path, r.body); got.code != 403 {
				t.Fatal(r.method, r.path, got.code, got.raw)
			}
			var body io.Reader
			if r.body != nil {
				body = strings.NewReader(`{"value":"off"}`)
			}
			if got := phone.send(r.method, r.path, "application/json", body); got.code != 403 {
				t.Fatal(r.method, r.path, got.code, string(got.raw))
			}
		}
		f.live(t, f.only, true)
	})
}

func (f *spaceThirdPartyFx) live(t *testing.T, g granted, want bool) {
	t.Helper()
	r := f.a.bearer(g.access, "").rpc("tools/list", nil)
	if (r.code == 200) != want {
		t.Fatalf("live %v: %d %s", want, r.code, r.raw)
	}
}

func TestTheLevelOfASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newSpaceThirdPartyFx(t, a)
		grantAt(t, a, f.admA, "one.example", "read", f.spaceA)
		is := func(r result, value any, effective, max, by string) {
			t.Helper()
			x := r.body["access"].(map[string]any)
			if x["value"] != value || x["effective"] != effective || x["max"] != max || x["by"] != by {
				t.Fatal(r.raw)
			}
		}
		r := f.admA.do("GET", f.path, nil).want(t, 200, "")
		is(r, nil, "write", "write", "site")
		// mem-a's two here and their fixture's, and adm-a's.
		if r.body["people"] != float64(2) || r.body["grants"] != float64(4) {
			t.Fatal(r.raw)
		}
		is(f.admA.do("PUT", f.path+"/access", map[string]any{"value": "read"}).want(t, 200, ""), "read", "read", "write", "site")
		isGrant(t, grantOf(t, f.memA, "two.example"), "read", "read", "")
		if byID(t, grantOf(t, f.memA, "one.example")["spaces"], f.spaceA)["effective"] != "read" {
			t.Fatal("the space's level")
		}
		f.org(t, "thirdParty.access", "read")
		is(f.admA.do("GET", f.path, nil).want(t, 200, ""), "read", "read", "read", "tenant")
		f.admA.do("PUT", f.path+"/access", map[string]any{"value": "write"}).want(t, 409, "setting_restricted")
		is(f.admA.do("PUT", f.path+"/access", map[string]any{"value": nil}).want(t, 200, ""), nil, "read", "read", "tenant")
		for _, bad := range []map[string]any{{}, {"value": "all"}, {"value": "off", "x": 1}} {
			f.admA.do("PUT", f.path+"/access", bad).want(t, 400, "invalid")
		}
		// A lock above leaves a space nothing to set, which the answer says.
		if r.body["access"].(map[string]any)["locked"] != false {
			t.Fatal(r.raw)
		}
		f.root.do("PUT", "/api/admin/settings/thirdParty.access", map[string]any{"lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		if got := f.admA.do("GET", f.path, nil).want(t, 200, ""); got.body["access"].(map[string]any)["locked"] != true {
			t.Fatal(got.raw)
		}
		f.admA.do("PUT", f.path+"/access", map[string]any{"value": "off"}).want(t, 409, "setting_locked")
		rows := f.admA.do("GET", "/api/admin/audit?kind=setting_changed", nil).want(t, 200, "").raw
		for _, want := range []string{`"layer":"space"`, `"space":"` + f.spaceA + `"`, `"key":"thirdParty.access"`} {
			if !strings.Contains(rows, want) {
				t.Fatalf("no %s in %s", want, rows)
			}
		}
	})
}

func TestAManagerTakesASpaceOutOfGrants(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newSpaceThirdPartyFx(t, a)
		grantAt(t, a, f.admA, "one.example", "read", f.spaceA)
		r, rows := f.spaceGrants(t, "")
		f.clean(t, r)
		if len(rows) != 4 || r.body["total"] != float64(4) {
			t.Fatal(r.raw)
		}
		row := byID(t, r.body["items"], f.bothID)
		if row["app"] != "one.example" || row["access"] != "write" || row["effective"] != "write" || row["owner"].(map[string]any)["name"] != "Member A" || row["spaces"] != nil {
			t.Fatal(row)
		}
		if _, rows := f.spaceGrants(t, "?app=one.example"); len(rows) != 2 {
			t.Fatal(rows)
		}
		if _, rows := f.spaceGrants(t, "?q=member"); len(rows) != 3 {
			t.Fatal(rows)
		}
		var seen []string
		cursor := ""
		for range 6 {
			r, rows := f.spaceGrants(t, "?limit=1&cursor="+cursor)
			for _, m := range rows {
				seen = append(seen, m["id"].(string))
			}
			if cursor, _ = r.body["next"].(string); cursor == "" {
				break
			}
		}
		slices.Sort(seen)
		if len(slices.Compact(seen)) != 4 {
			t.Fatal(seen)
		}
		for _, bad := range []string{"", "?all=false", "?all=true&app=one.example"} {
			f.admA.do("DELETE", f.path+"/grants"+bad, nil).want(t, 400, "invalid")
		}
		f.admA.do("DELETE", f.path+"/grants/nothing", nil).want(t, 404, "not_found")

		use := a.bearer(f.both.access, "")
		use.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).ok(t)
		r = f.admA.do("DELETE", f.path+"/grants/"+f.bothID, nil).want(t, 200, "")
		f.clean(t, r)
		if r.body["removed"] != float64(1) {
			t.Fatal(r.raw)
		}
		// The grant keeps its other spaces, and reaches this one no more.
		use.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).refused(t, "token_scope")
		f.write(use, f.own).ok(t)
		f.admA.do("DELETE", f.path+"/grants/"+f.bothID, nil).want(t, 404, "not_found")
		n := toldOf(t, f.memA)
		if len(n) != 1 {
			t.Fatal(n)
		}
		p := n[0]["payload"].(map[string]any)
		if n[0]["ref"] != f.spaceA || p["by"] != "space" || p["space"] != "Space A" || fmt.Sprint(p["apps"]) != "[one.example]" || p["blocked"] != false {
			t.Fatal(n[0])
		}

		// A grant left with no space ends.
		if r := f.admA.do("DELETE", f.path+"/grants?app=two.example", nil).want(t, 200, ""); r.body["removed"] != float64(1) {
			t.Fatal(r.raw)
		}
		f.live(t, f.only, false)
		if r := f.admA.do("DELETE", f.path+"/grants?all=true", nil).want(t, 200, ""); r.body["removed"] != float64(2) {
			t.Fatal(r.raw)
		}
		if r := f.admA.do("DELETE", f.path+"/grants?all=true", nil).want(t, 200, ""); r.body["removed"] != float64(0) {
			t.Fatal(r.raw)
		}
		if _, rows := f.spaceGrants(t, ""); len(rows) != 0 {
			t.Fatal(rows)
		}
		if n := toldOf(t, f.memA); len(n) != 3 {
			t.Fatal(n)
		}
		all := f.root.do("GET", "/api/admin/audit?kind=grant_reduced", nil).want(t, 200, "").raw
		if !strings.Contains(all, `"by":"space"`) {
			t.Fatal(all)
		}
	})
}

func TestSomebodyWithoutTheSpaceIsLeftOutOfItsList(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newSpaceThirdPartyFx(t, a)
		f.admA.do("DELETE", spacePath(f.spaceA)+"/members/"+f.userA, nil).want(t, 204, "")
		// Still there through a group, which only reads.
		if _, rows := f.spaceGrants(t, "?app=one.example"); len(rows) != 1 || rows[0]["effective"] != "read" {
			t.Fatal(rows)
		}
		f.admA.do("DELETE", "/api/admin/groups/"+f.groupA+"/members/"+f.userA, nil).want(t, 204, "")
		r, rows := f.spaceGrants(t, "")
		if len(rows) != 0 || r.body["total"] != float64(0) || strings.Contains(r.raw, "Member A") {
			t.Fatal(r.raw)
		}
		got := f.admA.do("GET", f.path, nil).want(t, 200, "")
		if got.body["people"] != float64(0) || got.body["grants"] != float64(0) {
			t.Fatal(got.raw)
		}
		f.admA.do("DELETE", f.path+"/grants/"+f.bothID, nil).want(t, 404, "not_found")
		// Taking the space out of all of them reaches theirs too, so that nothing
		// of it comes back with them, and counts as the list does.
		if r := f.admA.do("DELETE", f.path+"/grants?all=true", nil).want(t, 200, ""); r.body["removed"] != float64(0) {
			t.Fatal(r.raw)
		}
	})
}
