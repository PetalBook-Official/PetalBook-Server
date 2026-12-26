package api_test

import "testing"

func spaceRows(rows []map[string]any, space string) []map[string]any {
	var out []map[string]any
	for _, r := range rows {
		if r["detail"].(map[string]any)["space"] == space {
			out = append(out, r)
		}
	}
	return out
}

func TestDirectChangesOfASpacesPeopleAreAudited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		tm := newTeam(t, a)
		oscarID := mustUserID(t, a, "oscar")
		base := "/api/spaces/" + tm.sid + "/members"

		// A member with the right adds, changes and removes.
		tm.owner.adds(t, tm.sid, "oscar", "viewer")
		tm.owner.do("PATCH", base+"/"+oscarID, map[string]any{"role": "viewer"}).want(t, 200, "") // no change, no row
		tm.owner.do("PATCH", base+"/"+oscarID, map[string]any{"role": "editor"}).want(t, 200, "")
		tm.owner.do("DELETE", base+"/"+oscarID, nil).want(t, 204, "")
		// A refused change writes nothing.
		tm.owner.do("POST", base, map[string]any{"username": "nobody", "role": "viewer"}).want(t, 404, "user_not_found")
		tm.owner.do("POST", base, map[string]any{"username": "edith", "role": "viewer"}).want(t, 409, "already_member")
		// Leaving is one's own.
		tm.viewer.do("DELETE", base+"/"+tm.viewerID, nil).want(t, 204, "")
		// An administrator who is not a member adds, without being one.
		admin.do("POST", base, map[string]any{"username": "oscar", "role": "editor"}).want(t, 201, "")

		add := spaceRows(admin.audit(t, "space_member_added"), tm.sid)
		// Oldest first.
		var vias []string
		for i := len(add) - 1; i >= 0; i-- {
			vias = append(vias, add[i]["detail"].(map[string]any)["via"].(string))
		}
		if len(add) != 1 || vias[0] != "admin" { // the others were invited
			t.Fatalf("%d added rows, vias %v", len(add), vias)
		}
		if inv := spaceRows(admin.audit(t, "space_member_invited"), tm.sid); len(inv) != 3 || inv[0]["user"] != oscarID || inv[0]["detail"].(map[string]any)["role"] != "viewer" {
			t.Fatalf("%v", inv)
		}
		last := add[0]
		d := last["detail"].(map[string]any)
		if last["user"] != oscarID || d["role"] != "editor" || last["actor"] == nil {
			t.Fatalf("%v", last)
		}
		ch := spaceRows(admin.audit(t, "space_member_role_changed"), tm.sid)
		if len(ch) != 1 {
			t.Fatalf("%v", ch)
		}
		if r := ch[0]["detail"].(map[string]any)["role"].(map[string]any); r["old"] != "viewer" || r["new"] != "editor" || ch[0]["user"] != oscarID || ch[0]["detail"].(map[string]any)["via"] != "member" {
			t.Fatalf("%v", ch[0])
		}
		rm := spaceRows(admin.audit(t, "space_member_removed"), tm.sid)
		if len(rm) != 2 {
			t.Fatalf("%v", rm)
		}
		if rm[0]["detail"].(map[string]any)["via"] != "self" || rm[0]["user"] != tm.viewerID || rm[1]["detail"].(map[string]any)["via"] != "member" || rm[1]["user"] != oscarID {
			t.Fatalf("%v", rm)
		}
	})
}

func TestSpaceMemberRowsAreTheSpacesOrganisations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.adds(t, f.spaceB, "dual", "viewer")
		f.root.do("PATCH", "/api/spaces/"+f.spaceB+"/members/"+f.userB, map[string]any{"role": "viewer"}).want(t, 200, "")
		a.auth.FlushAudit(t.Context())
		var gotB int
		for _, r := range f.admB.audit(t, "") {
			if k := r["kind"].(string); k == "space_member_added" || k == "space_member_role_changed" {
				gotB++
			}
		}
		if gotB < 3 { // mem-b when the space was set up, dual, and the role change
			t.Fatalf("B's administrator sees %d rows of the changes of B's space", gotB)
		}
		for _, r := range f.admA.audit(t, "") {
			if k := r["kind"].(string); k == "space_member_added" || k == "space_member_role_changed" || k == "space_member_removed" {
				if r["detail"].(map[string]any)["space"] == f.spaceB {
					t.Fatalf("A sees a row of B's space: %v", r)
				}
			}
		}
	})
}
