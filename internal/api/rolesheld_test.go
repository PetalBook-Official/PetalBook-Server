package api_test

import (
	"slices"
	"testing"
)

// The organisation roles a person or a group holds, in one read (GET …/roles?heldBy=user:{id}|group:{id}), and the
// name of a space role beside its id wherever the API says a member's or a group's role in a space.

func roleIDsOf(l []any) []string {
	var out []string
	for _, x := range l {
		out = append(out, x.(map[string]any)["id"].(string))
	}
	return out
}

func TestRolesAPersonOrAGroupHoldsAreReadInOneCall(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mk := func(name string) string {
			r := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": name, "keys": []string{"tenant.audit.read"}}).want(t, 201, "")
			return r.body["role"].(map[string]any)["id"].(string)
		}
		direct, viaGroup, both, nobody := mk("Direct"), mk("Through group"), mk("Both"), mk("Nobody")
		f.admB.do("PUT", holderPath(f.tenB, direct, "user", f.userB), nil).want(t, 204, "")
		f.admB.do("PUT", holderPath(f.tenB, both, "user", f.userB), nil).want(t, 204, "")
		f.admB.do("PUT", holderPath(f.tenB, both, "group", f.groupB), nil).want(t, 204, "")
		f.admB.do("PUT", holderPath(f.tenB, viaGroup, "group", f.groupB), nil).want(t, 204, "")
		// A space role is not an organisation role: it never shows here.
		sr := mkSpaceRole(t, f.admB, f.tenB, "A space role", "space.read")

		r := f.admB.do("GET", rolesPath(f.tenB)+"?heldBy=user:"+f.userB, nil).want(t, 200, "")
		roles := r.body["roles"].([]any)
		if got := roleIDsOf(roles); !slices.Equal(got, []string{both, direct, viaGroup}) {
			t.Fatalf("a person's roles (by name; %s %s %s): %v", both, direct, viaGroup, r.raw)
		}
		byID := map[string]map[string]any{}
		for _, x := range roles {
			byID[x.(map[string]any)["id"].(string)] = x.(map[string]any)
		}
		via := func(id string) []string {
			var out []string
			for _, g := range byID[id]["viaGroups"].([]any) {
				if g.(map[string]any)["name"] != "Group B" {
					t.Fatal(r.raw)
				}
				out = append(out, g.(map[string]any)["id"].(string))
			}
			return out
		}
		if byID[direct]["direct"] != true || len(via(direct)) != 0 ||
			byID[both]["direct"] != true || !slices.Equal(via(both), []string{f.groupB}) ||
			byID[viaGroup]["direct"] != false || !slices.Equal(via(viaGroup), []string{f.groupB}) {
			t.Fatal(r.raw)
		}
		if byID[direct]["name"] != "Direct" || len(byID[direct]["keys"].([]any)) != 1 || byID[direct]["scope"] != "tenant" {
			t.Fatal(r.raw)
		}
		// A group's own: what it holds, with no groups in it to name.
		g := f.admB.do("GET", rolesPath(f.tenB)+"?heldBy=group:"+f.groupB, nil).want(t, 200, "")
		if got := roleIDsOf(g.body["roles"].([]any)); !slices.Equal(got, []string{both, viaGroup}) || slices.Contains(got, sr) || slices.Contains(got, nobody) {
			t.Fatal(g.raw)
		}
		// Taking one back shows at once; a person with nothing has an empty list, not a missing one.
		f.admB.do("DELETE", holderPath(f.tenB, direct, "user", f.userB), nil).want(t, 204, "")
		if got := roleIDsOf(f.admB.do("GET", rolesPath(f.tenB)+"?heldBy=user:"+f.userB, nil).want(t, 200, "").body["roles"].([]any)); !slices.Equal(got, []string{both, viaGroup}) {
			t.Fatal(got)
		}
		// No oracle: a person of another organisation, a group of another organisation and a made-up id are all the
		// same empty list; and A's roles are not read through B.
		for _, who := range []string{"user:" + f.userA, "group:" + f.groupA, "user:" + fakeID, "group:" + fakeID} {
			r := f.admB.do("GET", rolesPath(f.tenB)+"?heldBy="+who, nil).want(t, 200, "")
			if l, ok := r.body["roles"].([]any); !ok || len(l) != 0 {
				t.Fatalf("%s: %s", who, r.raw)
			}
		}
		// The key is the list's: a member without it is refused, and so are the malformed asks.
		f.memB.do("GET", rolesPath(f.tenB)+"?heldBy=user:"+f.userB, nil).want(t, 403, "forbidden")
		for _, bad := range []string{"heldBy=" + f.userB, "heldBy=team:" + f.groupB, "heldBy=user:", "heldBy=user:" + f.userB + "&level=space"} {
			f.admB.do("GET", rolesPath(f.tenB)+"?"+bad, nil).want(t, 400, "invalid")
		}
	})
}

func TestASpaceRolesNameIsSaidBesideItsId(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := mkSpaceRole(t, f.admB, f.tenB, "Moderator", moderatorKeys...)
		// A member added with the role: the answer names it, a built-in role has no name.
		r := f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": id}).want(t, 200, "")
		if r.body["role"] != id || r.body["roleName"] != "Moderator" {
			t.Fatal(r.raw)
		}
		list := func() map[string]any {
			var me map[string]any
			for _, x := range f.admB.do("GET", spaceMembers(f), nil).want(t, 200, "").body["members"].([]any) {
				m := x.(map[string]any)
				if m["userId"] == f.userB {
					me = m
				} else if _, has := m["roleName"]; has {
					t.Fatalf("a built-in role has no name: %v", m)
				}
			}
			return me
		}
		if m := list(); m["roleName"] != "Moderator" || m["effectiveRole"] != id || m["effectiveRoleName"] != "Moderator" {
			t.Fatalf("the members list: %v", m)
		}
		// The member's own view of the space: the caller's effective role and their own.
		for _, x := range f.memB.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
			if s := x.(map[string]any); s["id"] == f.spaceB && (s["role"] != id || s["roleName"] != "Moderator" || s["directRole"] != id || s["directRoleName"] != "Moderator") {
				t.Fatalf("the caller's role: %v", s)
			}
		}
		// A group holds it too.
		g := f.admB.do("PATCH", "/api/spaces/"+f.spaceB+"/groups/"+f.groupB, map[string]any{"role": id}).want(t, 200, "")
		if g.body["role"] != id || g.body["roleName"] != "Moderator" {
			t.Fatal(g.raw)
		}
		groups := f.admB.do("GET", spaceMembers(f), nil).want(t, 200, "").body["groups"].([]any)
		if len(groups) != 1 || groups[0].(map[string]any)["roleName"] != "Moderator" {
			t.Fatalf("the groups of the space: %v", groups)
		}
		// Renamed, it is the new name everywhere at once, including the caller's cached list.
		f.admB.do("PATCH", rolesPath(f.tenB, "/", id), map[string]any{"name": "Helper"}).want(t, 200, "")
		if m := list(); m["roleName"] != "Helper" || m["effectiveRoleName"] != "Helper" {
			t.Fatalf("after a rename: %v", m)
		}
		for _, x := range f.memB.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
			if s := x.(map[string]any); s["id"] == f.spaceB && (s["roleName"] != "Helper" || s["directRoleName"] != "Helper") {
				t.Fatalf("the caller's role after a rename: %v", s)
			}
		}
		// Back to built-in roles: the name goes with the id.
		f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": "editor"}).want(t, 200, "")
		if m := list(); m["role"] != "editor" || m["roleName"] != nil {
			t.Fatalf("a built-in role: %v", m)
		}
	})
}
