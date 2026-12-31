package api_test

import (
	"testing"
)

// A connection is seen and ended at four levels: by its person, by their
// organization's administrator, by a manager of a space it names and by the
// site's administrator. Ended by any of them, the app's credentials stop.
func TestEveryLevelSeesAndDisconnectsAThirdPartyApp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		// A manager of Space A who is no administrator of anything else.
		inv := f.admA.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		manager := a.newClient("")
		manager.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "mgr-a", "name": "Manager A", "password": pw}).want(t, 201, "")
		f.admA.adds(t, f.spaceA, "mgr-a", "owner")
		manager.do("GET", "/api/admin/grants", nil).want(t, 403, "forbidden")

		inSpace := spacePath(f.spaceA) + "/third-party/grants"
		// Each level's list, and how it ends the connection of that id.
		levels := []struct {
			name, list, key string
			who             *client
			end             func(id string)
		}{
			{"the person", "/api/account/grants", "grants", f.memA, func(id string) {
				f.memA.do("DELETE", "/api/account/grants/"+id, nil).want(t, 204, "")
			}},
			{"the organization's administrator", "/api/admin/grants", "items", f.admA, func(id string) {
				f.admA.do("DELETE", "/api/admin/grants/"+id, nil).want(t, 204, "")
			}},
			{"a manager of the space", inSpace, "items", manager, func(id string) {
				if r := manager.do("DELETE", inSpace+"/"+id, nil).want(t, 200, ""); r.body["removed"] != float64(1) {
					t.Fatal(r.raw)
				}
			}},
			{"the site's administrator", "/api/admin/grants", "items", f.root, func(id string) {
				f.root.do("DELETE", "/api/admin/grants/"+id, nil).want(t, 204, "")
			}},
		}
		// The ids a level lists of the app.
		listed := func(list, key string, who *client) []string {
			var ids []string
			for _, g := range objects(t, who.do("GET", list, nil).want(t, 200, "").body[key]) {
				if g["app"] == "one.example" {
					ids = append(ids, g["id"].(string))
				}
			}
			return ids
		}
		for _, l := range levels {
			g := grantAt(t, a, f.memA, "one.example", "write", f.spaceA)
			id := grantOf(t, f.memA, "one.example")["id"].(string)
			for _, x := range levels {
				if got := listed(x.list, x.key, x.who); len(got) != 1 || got[0] != id {
					t.Fatalf("%s sees %v, want %s", x.name, got, id)
				}
			}
			app := a.bearer(g.access, "")
			app.rpc("tools/list", nil).want(t, 200, "")

			l.end(id)

			app.rpc("tools/list", nil).want(t, 401, "token_revoked")
			form(t, a, "grant_type", "refresh_token", "client_id", g.cid, "refresh_token", g.refresh, "resource", mcpRes).want(t, 400, "invalid_grant")
			for _, x := range levels {
				if got := listed(x.list, x.key, x.who); len(got) != 0 {
					t.Fatalf("after %s ended it, %s sees %v", l.name, x.name, got)
				}
			}
		}
	})
}

// What an organization's administrator with no rights over the site, the
// manager of a space and a person are told of what stands above them; and an
// app the site does not allow is not one an organization can allow.
func TestWhatStandsAboveAnOrganizationsThirdPartyApps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		org := "/api/admin/tenants/" + f.tenA + "/settings/thirdParty.apps"
		list := func(mode string, allow ...any) map[string]any {
			return map[string]any{"mode": mode, "allow": append([]any{}, allow...), "block": []any{}}
		}
		site := map[string]any{"mode": "any", "allow": []any{}, "block": []any{"bad.example"}}
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"value": site, "base": list("any")}).want(t, 200, "")

		r := f.admA.do("PUT", org, map[string]any{"value": list("listed", "bad.example"), "base": nil}).want(t, 409, "app_not_allowed")
		if r.body["entry"] != "bad.example" || r.body["message"] != "This app is not allowed." {
			t.Fatal(r.raw)
		}
		mine := list("listed", "good.example")
		f.admA.do("PUT", org, map[string]any{"value": mine, "base": nil}).want(t, 200, "")
		// What the site refuses after the list named it stays there, and does not hold the list up.
		f.root.do("PUT", "/api/admin/settings/thirdParty.apps", map[string]any{"value": list("listed", "other.example"), "base": site}).want(t, 200, "")
		both := list("listed", "good.example", "other.example")
		f.admA.do("PUT", org, map[string]any{"value": both, "base": mine}).want(t, 200, "")
		f.admA.do("PUT", org, map[string]any{"value": list("listed", "good.example", "third.example"), "base": both}).want(t, 409, "app_not_allowed")
		// A list made from one that is no longer there is told that, not that an app it did not add is refused.
		f.admA.do("PUT", org, map[string]any{"value": list("listed", "other.example"), "base": both}).want(t, 200, "")
		f.admA.do("PUT", org, map[string]any{"value": list("listed", "good.example"), "base": both}).want(t, 409, "conflict")

		// Off for everybody, by the site.
		for _, key := range []string{"thirdParty.access", "tokens.access"} {
			f.root.do("PUT", "/api/admin/settings/"+key, map[string]any{"value": "off", "lower": map[string]any{"mode": "lock"}}).want(t, 200, "")
		}
		got := map[string]map[string]any{}
		for _, m := range objects(t, f.admA.do("GET", "/api/admin/third-party/policy", nil).want(t, 200, "").body["settings"]) {
			got[m["key"].(string)] = m
		}
		for _, key := range []string{"thirdParty.access", "tokens.access"} {
			reason, _ := got[key]["reason"].(map[string]any)
			if got[key]["effective"] != "off" || got[key]["editable"] != false || reason["mode"] != "lock" {
				t.Fatal(key, got[key])
			}
		}
		features := f.memA.do("GET", "/api/settings", nil).want(t, 200, "").body["features"].(map[string]any)
		if features["thirdParty.access"] != false || features["tokens.access"] != false {
			t.Fatal(features)
		}
		access := f.admA.do("GET", spacePath(f.spaceA)+"/third-party", nil).want(t, 200, "").body["access"].(map[string]any)
		if access["max"] != "off" || access["locked"] != true || access["by"] != "site" {
			t.Fatal(access)
		}
		// The person still has their connection, is told why it does nothing, and can end it.
		mineNow := myGrants(t, f.memA)
		if len(mineNow) != 1 {
			t.Fatal(mineNow)
		}
		isGrant(t, mineNow[0], "write", "off", "third_party_off")
		f.memA.do("DELETE", "/api/account/grants/"+mineNow[0]["id"].(string), nil).want(t, 204, "")
	})
}
