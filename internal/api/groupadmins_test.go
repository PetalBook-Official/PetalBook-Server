package api_test

import (
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// syncMember puts a person in a synced group the way a sign-in does.
func (a *acc) syncMember(t *testing.T, group, user string) {
	t.Helper()
	err := a.st.Tx(t.Context(), func(q store.Q) error {
		return store.ApplySynced(t.Context(), q, user, "p", nil, []store.SyncedMembership{{GroupID: group, Value: "v-" + group}}, time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
}

// markAdmin marks (or unmarks) a person of a group as its administrator, as an
// organisation's administrator.
func (c *client) markAdmin(g, user string, admin bool) result {
	return c.do("PATCH", "/api/admin/groups/"+g+"/members/"+user, map[string]any{"admin": admin})
}

func memberItem(t *testing.T, r result, user string) map[string]any {
	t.Helper()
	for _, it := range r.body["items"].([]any) {
		if m := it.(map[string]any); m["userId"] == user {
			return m
		}
	}
	t.Fatalf("%s is not in %s", user, r.raw)
	return nil
}

func rowsVia(rows []map[string]any, via string) []map[string]any {
	var out []map[string]any
	for _, r := range rows {
		if r["detail"].(map[string]any)["via"] == via {
			out = append(out, r)
		}
	}
	return out
}

func TestGroupAdministratorsManageTheirGroupsPeopleOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		ann := a.addUser("ann", pw, "member")
		bob := a.addUser("bob", pw, "member")
		cy := a.addUser("cy", pw, "member")
		a.addUser("dee", pw, "member")
		a.addUser("vic", pw, "viewer")
		annID, bobID, cyID, deeID, vicID := mustUserID(t, a, "ann"), mustUserID(t, a, "bob"), mustUserID(t, a, "cy"), mustUserID(t, a, "dee"), mustUserID(t, a, "vic")
		eng := admin.mkGroup(t, "Engineering", "local")
		syn := admin.mkGroup(t, "Staff", "synced")
		admin.groupAdd(t, eng, annID, cyID).want(t, 200, "")

		// Nobody is an administrator of a group until the organisation says so.
		if g := ann.do("GET", "/api/account", nil).want(t, 200, "").body["groups"].([]any)[0].(map[string]any); g["admin"] != false {
			t.Fatal(g)
		}
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 403, "forbidden")
		bob.do("GET", "/api/groups/"+eng, nil).want(t, 404, "not_found")
		a.newClient("").do("GET", "/api/groups/"+eng, nil).want(t, 401, "unauthenticated")

		// Marking: the organisation's administrators, members only, never a viewer.
		ann.markAdmin(eng, annID, true).want(t, 403, "forbidden")
		admin.markAdmin(eng, bobID, true).want(t, 404, "not_found")
		admin.markAdmin("0000000000", annID, true).want(t, 404, "not_found")
		admin.do("PATCH", "/api/admin/groups/"+eng+"/members/"+annID, map[string]any{"admin": "yes"}).want(t, 400, "invalid")
		admin.groupAdd(t, eng, vicID).want(t, 200, "")
		admin.markAdmin(eng, vicID, true).want(t, 409, "group_admin_viewer")
		admin.do("DELETE", "/api/admin/groups/"+eng+"/members/"+vicID, nil).want(t, 204, "")
		r := admin.markAdmin(eng, annID, true).want(t, 200, "")
		if r.body["admin"] != true || r.body["userId"] != annID || r.body["username"] != "ann" {
			t.Fatal(r.raw)
		}
		// The state again writes nothing.
		admin.markAdmin(eng, annID, true).want(t, 200, "")
		if n := len(admin.audit(t, "group_admin_changed")); n != 1 {
			t.Fatalf("%d group_admin_changed rows", n)
		}
		list := admin.do("GET", "/api/admin/groups/"+eng+"/members", nil).want(t, 200, "")
		if memberItem(t, list, annID)["admin"] != true || memberItem(t, list, cyID)["admin"] != false {
			t.Fatal(list.raw)
		}
		if g := admin.do("GET", "/api/admin/groups/"+eng, nil).body; g["admins"] != float64(1) || g["people"] != float64(2) {
			t.Fatal(g)
		}
		acct := ann.do("GET", "/api/account", nil).want(t, 200, "").body["groups"].([]any)[0].(map[string]any)
		if acct["admin"] != true || len(acct) != 4 {
			t.Fatal(acct)
		}

		// What an administrator of a group sees: that group, its people, its spaces; nothing else.
		g := ann.do("GET", "/api/groups/"+eng, nil).want(t, 200, "").body
		if g["name"] != "Engineering" || g["people"] != float64(2) || g["admins"] != float64(1) || g["appoint"] != false || g["source"] != "local" {
			t.Fatal(g)
		}
		ann.do("GET", "/api/groups/"+eng+"/members?limit=1", nil).want(t, 200, "")
		ann.do("GET", "/api/groups/"+eng+"/spaces", nil).want(t, 200, "")
		cy.do("GET", "/api/groups/"+eng+"/members", nil).want(t, 403, "forbidden")
		bob.do("GET", "/api/groups/"+eng+"/members", nil).want(t, 404, "not_found")
		ann.do("GET", "/api/admin/groups", nil).want(t, 403, "forbidden")
		ann.do("POST", "/api/admin/groups/"+eng+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 403, "forbidden")
		ann.do("PATCH", "/api/admin/groups/"+eng, map[string]any{"name": "x"}).want(t, 403, "forbidden")
		ann.do("DELETE", "/api/admin/groups/"+eng, nil).want(t, 403, "forbidden")
		ann.do("GET", "/api/people?q=de&group="+eng, nil).want(t, 200, "")
		cy.do("GET", "/api/people?q=de&group="+eng, nil).want(t, 404, "not_found")

		// Adding and removing: all or nothing, like the organisation's own.
		ann.do("POST", "/api/groups/"+eng+"/members", map[string]any{"userIds": []string{}}).want(t, 400, "invalid")
		ann.do("POST", "/api/groups/"+eng+"/members", map[string]any{"userIds": []string{bobID, "ghost-1"}}).want(t, 404, "user_not_found")
		if g := admin.do("GET", "/api/admin/groups/"+eng, nil).body; g["people"] != float64(2) {
			t.Fatalf("a refused request added people: %v", g)
		}
		r = ann.do("POST", "/api/groups/"+eng+"/members", map[string]any{"userIds": []string{bobID, deeID, bobID}}).want(t, 200, "")
		if r.body["added"] != float64(2) || r.body["already"] != float64(0) {
			t.Fatal(r.raw)
		}
		// A reason is not a way to a takeover here: the field is not read, and bob is in already.
		if r := ann.do("POST", "/api/groups/"+eng+"/members", map[string]any{"userIds": []string{bobID}, "reason": "x"}).want(t, 200, ""); r.body["already"] != float64(1) {
			t.Fatal(r.raw)
		}
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+deeID, nil).want(t, 204, "")
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+deeID, nil).want(t, 404, "not_found")
		if got := groupNames(t, bob); got != "Engineering" {
			t.Fatal(got)
		}

		// A person's own standing: nothing for an administrator that is suspended into a viewer.
		// (Checked below with the organisation's viewer role.)

		// A synced group's people come from its source: seen, never changed.
		admin.markAdmin(syn, annID, true).want(t, 404, "not_found") // not in it yet
		a.syncMember(t, syn, annID)
		admin.markAdmin(syn, annID, true).want(t, 200, "")
		ann.do("GET", "/api/groups/"+syn+"/members", nil).want(t, 200, "")
		ann.do("POST", "/api/groups/"+syn+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 409, "group_synced")
		ann.do("DELETE", "/api/groups/"+syn+"/members/"+annID, nil).want(t, 409, "group_synced")

		// An API token is not a person at a keyboard.
		_, secret := mkToken(t, ann, "write", nil, ann.personalSpace())
		tok := a.bearer(secret, "")
		tok.do("GET", "/api/groups/"+eng, nil).want(t, 403, "token_scope")

		// Leaving ends the standing, and coming back does not restore it.
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+annID, nil).want(t, 204, "")
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 404, "not_found")
		admin.groupAdd(t, eng, annID).want(t, 200, "")
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 403, "forbidden")
		admin.markAdmin(eng, annID, true).want(t, 200, "")

		// A viewer of the organisation holds nothing here, whatever the group says.
		admin.do("PATCH", "/api/users/"+annID, map[string]any{"role": "viewer"}).want(t, 200, "")
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 403, "forbidden")
		if g := ann.do("GET", "/api/account", nil).body["groups"].([]any)[0].(map[string]any); g["admin"] != false {
			t.Fatal(g)
		}
		admin.do("PATCH", "/api/users/"+annID, map[string]any{"role": "member"}).want(t, 200, "")
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 200, "")

		// The audit: who, which way.
		add := admin.audit(t, "group_member_added")
		if n := len(rowsVia(add, "group_admin")); n != 1 {
			t.Fatalf("%d group_admin rows: %v", n, add)
		}
		ga := rowsVia(add, "group_admin")[0]
		d := ga["detail"].(map[string]any)
		if d["group"] != eng || len(d["users"].([]any)) != 2 || ga["actor"] != annID {
			t.Fatalf("%v", ga)
		}
		rem := admin.audit(t, "group_member_removed")
		if n := len(rowsVia(rem, "group_admin")); n != 2 { // dee, and ann leaving
			t.Fatalf("%d group_admin removals: %v", n, rem)
		}
		ch := admin.audit(t, "group_admin_changed")
		if len(ch) != 3 {
			t.Fatalf("%d group_admin_changed rows: %v", len(ch), ch)
		}
		c0 := ch[len(ch)-1]["detail"].(map[string]any)
		if c0["group"] != eng || c0["admin"] != true || c0["via"] != "admin" || ch[len(ch)-1]["user"] != annID {
			t.Fatalf("%v", ch)
		}
	})
}

func TestGroupAdministratorsAppointOnlyWhenTheOrganisationLetsThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		ann := a.addUser("ann", pw, "member")
		a.addUser("bob", pw, "member")
		a.addUser("cy", pw, "member")
		annID, bobID, cyID := mustUserID(t, a, "ann"), mustUserID(t, a, "bob"), mustUserID(t, a, "cy")
		eng := admin.mkGroup(t, "Engineering", "local")
		admin.groupAdd(t, eng, annID, bobID, cyID).want(t, 200, "")
		admin.markAdmin(eng, annID, true).want(t, 200, "")
		admin.markAdmin(eng, bobID, true).want(t, 200, "")

		patch := func(c *client, user string, on bool) result {
			return c.do("PATCH", "/api/groups/"+eng+"/members/"+user, map[string]any{"admin": on})
		}
		// Off by default: no appointing, no removing another administrator; stepping down is fine.
		patch(ann, cyID, true).want(t, 403, "forbidden")
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+bobID, nil).want(t, 403, "forbidden")
		patch(ann, annID, true).want(t, 403, "forbidden")
		patch(ann, annID, false).want(t, 200, "")
		ann.do("GET", "/api/groups/"+eng, nil).want(t, 403, "forbidden") // no longer one
		admin.markAdmin(eng, annID, true).want(t, 200, "")

		// On: they appoint and unappoint, never themselves.
		a.setSetting(t, "groups.adminsAppoint", true)
		if g := ann.do("GET", "/api/groups/"+eng, nil).body; g["appoint"] != true {
			t.Fatal(g)
		}
		patch(ann, cyID, true).want(t, 200, "")
		patch(ann, annID, true).want(t, 403, "forbidden") // already one: still not for themselves
		patch(ann, "ghost-1", true).want(t, 404, "not_found")
		patch(ann, cyID, false).want(t, 200, "")
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+bobID, nil).want(t, 204, "")
		ch := admin.audit(t, "group_admin_changed")
		var viaGA int
		for _, r := range ch {
			if r["detail"].(map[string]any)["via"] == "group_admin" {
				viaGA++
			}
		}
		if viaGA != 3 { // ann steps down earlier, then cy marked, cy unmarked
			t.Fatalf("%d rows by a group administrator: %v", viaGA, ch)
		}
	})
}

func TestGroupAdministratorsCannotRaiseAnyone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		ann := a.addUser("ann", pw, "member")
		bob := a.addUser("bob", pw, "member")
		a.addUser("vic", pw, "viewer")
		annID, bobID, vicID := mustUserID(t, a, "ann"), mustUserID(t, a, "bob"), mustUserID(t, a, "vic")
		owner := a.addUser("olive", pw, "member")
		sid := owner.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)

		readers := admin.mkGroup(t, "Readers", "local")
		editors := admin.mkGroup(t, "Editors", "local")
		bosses := admin.mkGroup(t, "Bosses", "local")
		mods := admin.mkGroup(t, "Mods", "local")
		for _, g := range []string{readers, editors, bosses} {
			admin.groupAdd(t, g, annID).want(t, 200, "")
			admin.markAdmin(g, annID, true).want(t, 200, "")
		}
		owner.do("POST", "/api/spaces/"+sid+"/groups", map[string]any{"groupId": readers, "role": "viewer"}).want(t, 201, "")
		owner.do("POST", "/api/spaces/"+sid+"/groups", map[string]any{"groupId": editors, "role": "editor"}).want(t, 201, "")
		owner.do("POST", "/api/spaces/"+sid+"/groups", map[string]any{"groupId": bosses, "role": "owner"}).want(t, 201, "")
		_ = mods

		// Viewing and editing roles are what the group was given: adding people to it is the group's point.
		ann.do("POST", "/api/groups/"+readers+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 200, "")
		ann.do("POST", "/api/groups/"+editors+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 200, "")
		if tm := bob.do("GET", "/api/spaces/"+sid+"/members", nil).want(t, 200, ""); tm.code != 200 {
			t.Fatal(tm.raw)
		}
		// A group that manages a space is the organisation's to change; leaving it is not refused.
		r := ann.do("POST", "/api/groups/"+bosses+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 403, "group_restricted")
		if g := admin.do("GET", "/api/admin/groups/"+bosses, nil).body; g["people"] != float64(1) {
			t.Fatalf("%v %s", g, r.raw)
		}
		// The organisation's administrators still do it (and a group's administrator can see what it holds).
		admin.groupAdd(t, bosses, bobID).want(t, 200, "")
		ann.do("GET", "/api/groups/"+bosses+"/spaces", nil).want(t, 200, "")
		ann.do("DELETE", "/api/groups/"+bosses+"/members/"+bobID, nil).want(t, 204, "")

		// People of another organisation, or no one, are not in reach; a viewer never owns.
		ann.do("POST", "/api/groups/"+readers+"/members", map[string]any{"userIds": []string{"0000000ZZZ"}}).want(t, 404, "user_not_found")
		ann.do("POST", "/api/groups/"+readers+"/members", map[string]any{"userIds": []string{vicID}}).want(t, 200, "")
	})
}

func TestGroupAdministratorsStayInsideTheirOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// B's member becomes administrator of B's group by B's administrator.
		f.groupAdd(t, f.admB, f.groupB, mustUserID(t, a, "mem-b"))
		f.admB.markAdmin(f.groupB, mustUserID(t, a, "mem-b"), true).want(t, 200, "")
		f.memB.do("GET", "/api/groups/"+f.groupB, nil).want(t, 200, "")
		// A's people are not B's: not found, whoever asks.
		f.memB.do("POST", "/api/groups/"+f.groupB+"/members", map[string]any{"userIds": []string{f.userA}}).want(t, 404, "user_not_found")
		f.memA.do("GET", "/api/groups/"+f.groupB, nil).want(t, 404, "not_found")
		f.memA.do("GET", "/api/groups/"+f.groupB+"/members", nil).want(t, 404, "not_found")
		f.memA.do("DELETE", "/api/groups/"+f.groupB+"/members/"+f.userB, nil).want(t, 404, "not_found")
		// An administrator of A does not mark people of B.
		f.admA.markAdmin(f.groupB, f.userB, true).want(t, 404, "not_found")
		// The audit row of B's group is B's.
		f.memB.do("POST", "/api/groups/"+f.groupB+"/members", map[string]any{"userIds": []string{f.userB}}).want(t, 200, "")
		a.auth.FlushAudit(t.Context())
		found := false
		for _, r := range f.admB.audit(t, "group_admin_changed") {
			found = found || r["detail"].(map[string]any)["group"] == f.groupB
		}
		if !found {
			t.Fatal("tenant B's administrator does not see the marking")
		}
		for _, r := range f.admA.audit(t, "group_admin_changed") {
			t.Fatalf("tenant A sees B's row: %v", r)
		}
	})
}

func TestEveryChangeOfAGroupsPeopleSaysHowItWasMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		a.addUser("ann", pw, "member")
		annID := mustUserID(t, a, "ann")
		eng := admin.mkGroup(t, "Engineering", "local")
		admin.groupAdd(t, eng, annID).want(t, 200, "")
		admin.do("DELETE", "/api/admin/groups/"+eng+"/members/"+annID, nil).want(t, 204, "")
		// A change that changed nothing writes nothing.
		admin.groupAdd(t, eng, annID).want(t, 200, "")
		admin.groupAdd(t, eng, annID).want(t, 200, "")
		add := admin.audit(t, "group_member_added")
		if len(add) != 2 || len(rowsVia(add, "admin")) != 2 {
			t.Fatalf("%v", add)
		}
		rem := admin.audit(t, "group_member_removed")
		if len(rem) != 1 || rem[0]["detail"].(map[string]any)["via"] != "admin" || rem[0]["user"] != annID {
			t.Fatalf("%v", rem)
		}
	})
}

func TestSCIMChangesOfAGroupsPeopleAreAudited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		x := f.b("POST", "/Users", entraUser("xan@acme.example", "X", "ex")).want(t, 201, "").body["id"].(string)
		y := f.b("POST", "/Users", entraUser("yan@acme.example", "Y", "ey")).want(t, 201, "").body["id"].(string)
		z := f.b("POST", "/Users", entraUser("zed@acme.example", "Z", "ez")).want(t, 201, "").body["id"].(string)
		r := f.b("POST", "/Groups", fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"displayName":"Engineering","members":[{"value":%q},{"value":%q}]}`, x, y)).want(t, 201, "")
		g := r.body["id"].(string)
		f.b("PATCH", "/Groups/"+g, entraPatch("Add", "members", fmt.Sprintf(`[{"value":%q}]`, z))).want(t, 200, "")
		f.b("PATCH", "/Groups/"+g, entraPatch("Add", "members", fmt.Sprintf(`[{"value":%q}]`, z))).want(t, 200, "") // nothing changed
		f.b("PATCH", "/Groups/"+g, entraPatch("Remove", "members", fmt.Sprintf(`[{"value":%q}]`, y))).want(t, 200, "")
		add := rowsVia(f.admB.audit(t, "group_member_added"), "scim")
		if len(add) != 2 {
			t.Fatalf("%d rows: %v", len(add), add)
		}
		d := add[1]["detail"].(map[string]any) // the first change, the creation with its two people
		if d["group"] != g || len(d["users"].([]any)) != 2 || d["token"] == nil || add[1]["actor"] != nil {
			t.Fatalf("%v", add[1])
		}
		rem := rowsVia(f.admB.audit(t, "group_member_removed"), "scim")
		if len(rem) != 1 || rem[0]["detail"].(map[string]any)["users"].([]any)[0] != y {
			t.Fatalf("%v", rem)
		}
	})
}

func TestAProvidersMappingOrDeletionTakingPeopleOutOfGroupsIsAudited(t *testing.T) {
	t.Parallel()
	one := newIDPFor(t, "one")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		a.setSetting(t, "registration.mode", "open")
		admin := a.setup("kazuha", pw)
		eng, staff := admin.mkGroup(t, "Engineering", "synced"), admin.mkGroup(t, "Staff", "synced")
		admin.do("POST", "/api/admin/providers", one.providerBody("one", map[string]any{"groups": map[string]any{"enabled": true,
			"map": gmap("e", eng, "s", staff)}})).want(t, 201, "")
		one.addUser("ann", testidp.Claims{"sub": "sub-ann", "preferred_username": "ann", "email": "ann@example.test", "groups": []string{"e", "s"}})
		one.signIn2(t, a.newClient(""), "one", "ann", nil)
		annID := mustUserID(t, a, "ann")
		rm := func() []map[string]any {
			a.auth.FlushAudit(t.Context())
			return rowsVia(admin.audit(t, "group_member_removed"), "signin_sync")
		}
		if len(rm()) != 0 {
			t.Fatal("a sign-in that joined groups wrote removals")
		}
		// The entry for Staff goes: the people it brought leave Staff, by the change of the provider.
		admin.do("PATCH", "/api/admin/providers/one", map[string]any{"groups": map[string]any{"map": gmap("e", eng)}}).want(t, 200, "")
		rows := rm()
		if len(rows) != 1 {
			t.Fatalf("%v", rows)
		}
		d := rows[0]["detail"].(map[string]any)
		if d["group"] != staff || d["provider"] != "one" || d["reason"] != "mapping_removed" || len(d["users"].([]any)) != 1 || d["users"].([]any)[0] != annID || rows[0]["actor"] == nil {
			t.Fatalf("%v", rows[0])
		}
		// The provider goes: the rest of what it brought.
		admin.do("DELETE", "/api/admin/providers/one?force=1", nil).want(t, 204, "")
		rows = rm()
		if len(rows) != 2 || rows[0]["detail"].(map[string]any)["group"] != eng || rows[0]["detail"].(map[string]any)["reason"] != "provider_deleted" {
			t.Fatalf("%v", rows)
		}
	})
}

// An administrator whom the organisation unmarks after the route let them through, and before the change opens its
// transaction, changes nothing: the standing is read again in the transaction.
func TestGroupAdministratorUnmarkedMidRequestChangesNothing(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		ann := a.addUser("ann", pw, "member")
		a.addUser("bob", pw, "member")
		a.addUser("cy", pw, "member")
		annID, bobID, cyID := mustUserID(t, a, "ann"), mustUserID(t, a, "bob"), mustUserID(t, a, "cy")
		eng := admin.mkGroup(t, "Engineering", "local")
		admin.groupAdd(t, eng, annID, cyID).want(t, 200, "")
		admin.markAdmin(eng, annID, true).want(t, 200, "")

		unmark := api.SetGroupAdminHook(annID, func() { admin.markAdmin(eng, annID, false).want(t, 200, "") })
		ann.do("POST", "/api/groups/"+eng+"/members", map[string]any{"userIds": []string{bobID}}).want(t, 403, "forbidden")
		unmark()
		if g := admin.do("GET", "/api/admin/groups/"+eng, nil).body; g["people"] != float64(2) {
			t.Fatalf("an unmarked administrator added someone: %v", g)
		}

		admin.markAdmin(eng, annID, true).want(t, 200, "")
		unmark = api.SetGroupAdminHook(annID, func() { admin.markAdmin(eng, annID, false).want(t, 200, "") })
		ann.do("DELETE", "/api/groups/"+eng+"/members/"+cyID, nil).want(t, 403, "forbidden")
		unmark()
		if g := admin.do("GET", "/api/admin/groups/"+eng, nil).body; g["people"] != float64(2) {
			t.Fatalf("an unmarked administrator removed someone: %v", g)
		}
	})
}

// Only an active member of the organisation is made a group's administrator:
// one whose membership is suspended holds no standing until it is lifted.
func TestASuspendedMemberIsNotMadeAGroupAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		if err := a.auth.SetMemberState(t.Context(), f.tenB, f.userB, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.admB.markAdmin(f.groupB, f.userB, true).want(t, 409, "group_admin_inactive")
		// Taking the standing away is never refused, and lifting the suspension allows it again.
		f.admB.markAdmin(f.groupB, f.userB, false).want(t, 200, "")
		if err := a.auth.SetMemberState(t.Context(), f.tenB, f.userB, store.MemberActive); err != nil {
			t.Fatal(err)
		}
		f.admB.markAdmin(f.groupB, f.userB, true).want(t, 200, "")
	})
}
