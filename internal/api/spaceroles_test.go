package api_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Space roles (docs/design/custom-roles.md, 3): made with the organisation's roles, chosen for a space's members
// and groups, resolved into permissions at the next request, and never giving more than the one who gives holds.

// A space's members are those the moderator manages: read, write and members.
var moderatorKeys = []string{"space.read", "space.write", "space.members.manage"}

func spaceMembers(f *tenFx, more ...string) string {
	p := "/api/spaces/" + f.spaceB + "/members"
	for _, m := range more {
		p += "/" + m
	}
	return p
}

func mkSpaceRole(t *testing.T, c *client, tenant, name string, keys ...string) string {
	t.Helper()
	r := c.do("POST", rolesPath(tenant), map[string]any{"scope": "space", "name": name, "keys": keys}).want(t, 201, "")
	return r.body["role"].(map[string]any)["id"].(string)
}

// permsOfSpace is what the session of c may do in the space, from the list of its spaces.
func permsOfSpace(t *testing.T, c *client, space string) (role string, perms []string) {
	t.Helper()
	for _, x := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
		s := x.(map[string]any)
		if s["id"] == space {
			return s["role"].(string), toStrings(s["permissions"])
		}
	}
	t.Fatalf("%s is not in the list", space)
	return "", nil
}

// Made with the roles of the organisation (the level is the scope): the keys are some of the four with read, the
// list says both levels with their holders, the holders routes refuse it, and a space offers it by its own list.
func TestSpaceRolesAreMadeListedAndChosen(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		r := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": " Moderator ", "description": "Edits and adds people", "keys": moderatorKeys}).want(t, 201, "")
		role := r.body["role"].(map[string]any)
		id := role["id"].(string)
		if role["scope"] != "space" || role["name"] != "Moderator" || !slices.Equal(toStrings(role["permissions"]), []string{"read", "write", "members"}) || !slices.Equal(toStrings(role["keys"]), moderatorKeys) {
			t.Fatal(r.raw)
		}
		// The keys: only the space's, with read; an organisation's key and a made-up one are refused.
		for _, keys := range [][]string{nil, {"space.write"}, {"tenant.users.read"}, {"space.read", "tenant.audit.read"}, {"space.read", "space.nope"}} {
			f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "Bad", "keys": keys}).want(t, 400, "invalid_role")
		}
		// The name rules are the organisation level's, and one name serves both levels.
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "moderator", "keys": []string{"space.read"}}).want(t, 409, "role_exists")
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "Owner", "keys": []string{"space.read"}}).want(t, 400, "invalid_role")
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "auditors-b", "keys": []string{"space.read"}}).want(t, 409, "role_exists")
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "site", "name": "Site", "keys": []string{"space.read"}}).want(t, 400, "invalid_role")
		// Managing them is tenant.roles.manage, which a member does not hold.
		f.memB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "Mine", "keys": []string{"space.read"}}).want(t, 403, "forbidden")
		// The list: both levels by default, one with level; the space level's roles say how they are held.
		l := f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "")
		scopes := map[string]string{}
		for _, x := range l.body["roles"].([]any) {
			scopes[x.(map[string]any)["id"].(string)] = x.(map[string]any)["scope"].(string)
		}
		if scopes[id] != "space" || scopes[f.roleB] != "tenant" || len(scopes) != 2 {
			t.Fatal(l.raw)
		}
		if built := l.body["spaceBuiltIn"].([]any); len(built) != 3 || built[0].(map[string]any)["name"] != "owner" || len(built[0].(map[string]any)["permissions"].([]any)) != 4 {
			t.Fatalf("the built-in roles of a space: %v", built)
		}
		if n := len(f.admB.do("GET", rolesPath(f.tenB)+"?level=space", nil).want(t, 200, "").body["roles"].([]any)); n != 1 {
			t.Fatalf("%d space roles", n)
		}
		if n := len(f.admB.do("GET", rolesPath(f.tenB)+"?level=tenant", nil).want(t, 200, "").body["roles"].([]any)); n != 1 {
			t.Fatalf("%d organisation roles", n)
		}
		f.admB.do("GET", rolesPath(f.tenB)+"?level=nope", nil).want(t, 400, "invalid_role")
		// It is held through a space's members, not through the holders routes.
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 400, "invalid_role")
		f.admB.do("PUT", holderPath(f.tenB, id, "group", f.groupB), nil).want(t, 400, "invalid_role")
		f.admB.do("DELETE", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 400, "invalid_role")
		// A space offers the built-in roles and the organisation's: to who manages its members.
		o := f.admB.do("GET", "/api/spaces/"+f.spaceB+"/roles", nil).want(t, 200, "")
		var ids []string
		for _, x := range o.body["roles"].([]any) {
			ids = append(ids, x.(map[string]any)["id"].(string))
		}
		if !slices.Equal(ids, []string{"owner", "editor", "viewer", id}) {
			t.Fatalf("offered: %v", ids)
		}
		f.memB.do("GET", "/api/spaces/"+f.spaceB+"/roles", nil).want(t, 403, "no_permission")
		// Another organisation's roles are not offered here, and are not found by id.
		idA := mkSpaceRole(t, f.admA, f.tenA, "Moderator", moderatorKeys...)
		if o := f.admB.do("GET", "/api/spaces/"+f.spaceB+"/roles", nil).want(t, 200, ""); len(o.body["roles"].([]any)) != 4 {
			t.Fatal(o.raw)
		}
		f.admB.do("GET", rolesPath(f.tenB, "/", idA), nil).want(t, 404, "not_found")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", idA), map[string]any{"name": "x"}).want(t, 404, "not_found")
		f.admB.do("DELETE", rolesPath(f.tenB, "/", idA), nil).want(t, 404, "not_found")
		// The limit: 50 of each level (the organisation level has its own count).
		for i := 0; i < 49; i++ {
			f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "r" + strconv.Itoa(i), "keys": []string{"space.read"}}).want(t, 201, "")
		}
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"scope": "space", "name": "one too many", "keys": []string{"space.read"}}).want(t, 409, "role_limit")
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "an organisation role", "keys": []string{}}).want(t, 201, "")
		// The audit says what was made.
		if rows := roleAuditRows(t, f, "role_created"); len(rows) == 0 {
			t.Fatal("role_created was not audited")
		}
	})
}

// §7 items 4 and 5, and 3.4: a member who holds a role of members and no more does not make, change or end an
// owner or an editor of what they lack; they add, change and remove what they hold. On every route that writes who
// holds which role in a space: the single and the batch routes of members, and the routes of the groups of a space.
func TestAModeratorNeverGivesChangesOrTakesAwayMoreThanTheyHold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mod := mkSpaceRole(t, f.admB, f.tenB, "Moderator", moderatorKeys...)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "plain-b", Role: "member", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		plain := mustUserID(t, a, "plain-b")
		admB := mustUserID(t, a, "adm-b")
		// The moderator: members of the space with the role by name; the answer says the stored id and what it gives.
		r := f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": mod}).want(t, 200, "")
		if r.body["role"] != mod || !slices.Equal(toStrings(r.body["permissions"]), []string{"read", "write", "members"}) {
			t.Fatal(r.raw)
		}
		role, perms := permsOfSpace(t, f.memB, f.spaceB)
		if role != mod || !slices.Equal(perms, []string{"read", "write", "members"}) {
			t.Fatalf("the moderator's own view: %q %v", role, perms)
		}
		// Single routes: adding.
		wantOutranked(t, f.memB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "owner"}))
		f.memB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "viewer"}).want(t, 201, "")
		// Changing someone: to what they lack, and from what they lack.
		wantOutranked(t, f.memB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "owner"}))
		f.memB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "editor"}).want(t, 200, "")
		f.memB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": mod}).want(t, 200, "")
		f.memB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "viewer"}).want(t, 200, "")
		wantOutranked(t, f.memB.do("PATCH", spaceMembers(f, admB), map[string]any{"role": "viewer"}))
		wantOutranked(t, f.memB.do("PATCH", spaceMembers(f, admB), map[string]any{"role": mod}))
		// An owner is not removed by someone who does not hold what they hold; one who holds as much is.
		wantOutranked(t, f.memB.do("DELETE", spaceMembers(f, admB), nil))
		if got, err := store.MemberRole(context.Background(), a.st.Q(), f.spaceB, admB); err != nil || got != "owner" {
			t.Fatalf("the owner was changed: %q %v", got, err)
		}
		f.admB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "owner"}).want(t, 200, "")
		wantOutranked(t, f.memB.do("DELETE", spaceMembers(f, plain), nil))
		wantOutranked(t, f.memB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "viewer"}))
		f.admB.do("PATCH", spaceMembers(f, plain), map[string]any{"role": "editor"}).want(t, 200, "")
		f.memB.do("DELETE", spaceMembers(f, plain), nil).want(t, 204, "")
		// Leaving needs no more than being a member.
		f.memB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "viewer"}).want(t, 201, "")
		// The batch routes: a row of a role the caller lacks is forbidden, the others go on.
		f.memB.do("DELETE", spaceMembers(f, plain), nil).want(t, 204, "")
		b := f.memB.do("POST", spaceMembers(f, "batch"), map[string]any{"rows": []any{
			map[string]any{"user": "plain-b", "role": "owner"}, map[string]any{"user": "adm-b", "role": "viewer"}}}).want(t, 200, "")
		rows := b.body["results"].([]any)
		if rows[0].(map[string]any)["status"] != "forbidden" {
			t.Fatalf("a batch row that gives an owner: %s", b.raw)
		}
		if _, err := store.MemberRole(context.Background(), a.st.Q(), f.spaceB, plain); err == nil {
			t.Fatal("a forbidden batch row was added")
		}
		dry := f.memB.do("POST", spaceMembers(f, "batch"), map[string]any{"dryRun": true, "rows": []any{
			map[string]any{"user": "plain-b", "role": "owner"}, map[string]any{"user": "plain-b", "role": "viewer"}}}).want(t, 200, "")
		if dry.body["results"].([]any)[0].(map[string]any)["status"] != "forbidden" {
			t.Fatalf("a dry run says the same: %s", dry.raw)
		}
		ok := f.memB.do("POST", spaceMembers(f, "batch"), map[string]any{"rows": []any{map[string]any{"user": "plain-b", "role": mod}}}).want(t, 200, "")
		if ok.body["results"].([]any)[0].(map[string]any)["status"] != "ok" {
			t.Fatalf("a batch row of a role the caller holds: %s", ok.raw)
		}
		f.admB.do("DELETE", spaceMembers(f, plain), nil).want(t, 204, "")
		// The groups of a space: the same, adding, changing and taking away.
		ops := f.admB.mkGroup(t, "Ops", "local")
		own := f.admB.mkGroup(t, "Owners", "local")
		gp := func(more ...string) string {
			p := "/api/spaces/" + f.spaceB + "/groups"
			for _, m := range more {
				p += "/" + m
			}
			return p
		}
		wantOutranked(t, f.memB.do("POST", gp(), map[string]any{"groupId": ops, "role": "owner"}))
		f.memB.do("POST", gp(), map[string]any{"groupId": ops, "role": "viewer"}).want(t, 201, "")
		wantOutranked(t, f.memB.do("PATCH", gp(ops), map[string]any{"role": "owner"}))
		f.memB.do("PATCH", gp(ops), map[string]any{"role": mod}).want(t, 200, "")
		f.admB.do("POST", gp(), map[string]any{"groupId": own, "role": "owner"}).want(t, 201, "")
		wantOutranked(t, f.memB.do("PATCH", gp(own), map[string]any{"role": "viewer"}))
		wantOutranked(t, f.memB.do("DELETE", gp(own), nil))
		f.memB.do("DELETE", gp(ops), nil).want(t, 204, "")
		if role, err := store.SpaceGroupRole(context.Background(), a.st.Q(), f.spaceB, own); err != nil || role != "owner" {
			t.Fatalf("the owners' group was changed: %q %v", role, err)
		}
		// An administrator of the organisation who is no member of the space acts through tenant.spaces.manage: not
		// bound by the rule, as before (and never gives the owner role: that is a takeover).
		f.dualB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "viewer"}).want(t, 404, "not_found") // a plain member of B
	})
}

// The roles of space are told apart by organisation and by space: another organisation's id, an id nothing has and
// an id given where roles are not offered (a space of the personal home) are refused, and an id nothing resolves
// gives nothing.
func TestOnlyThisOrganisationsSpaceRolesAreGivenInItsSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		idA := mkSpaceRole(t, f.admA, f.tenA, "Moderator", moderatorKeys...)
		mkSpaceRole(t, f.admB, f.tenB, "Moderator", moderatorKeys...)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "plain-b", Role: "member", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		f.admB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": idA}).want(t, 400, "invalid")
		f.admB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "0000000ZZZ"}).want(t, 400, "invalid")
		f.admB.do("POST", spaceMembers(f), map[string]any{"username": "plain-b", "role": "moderator"}).want(t, 400, "invalid")
		f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": idA}).want(t, 400, "invalid")
		f.admB.do("POST", "/api/spaces/"+f.spaceB+"/groups", map[string]any{"groupId": f.groupB, "role": idA}).want(t, 400, "invalid")
		// A space of the default tenant takes the built-in roles only.
		shared := f.root.do("POST", "/api/spaces", map[string]any{"name": "Home shared"}).want(t, 201, "").body["id"].(string)
		a.addUser("homer", pw, "member")
		f.root.do("POST", "/api/spaces/"+shared+"/members", map[string]any{"username": "homer", "role": idA}).want(t, 400, "invalid")
		f.root.do("POST", "/api/spaces/"+shared+"/members", map[string]any{"username": "homer", "role": "viewer"}).want(t, 201, "")
		// A stored id that resolves to nothing (the role of another organisation written behind the API) gives
		// nothing, and the space is still listed.
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE space_members SET role = ? WHERE space_id = ? AND user_id = ?`, idA, f.spaceB, f.userB); err != nil {
			t.Fatal(err)
		}
		a.mgr.MembershipChanged(f.userB)
		// (What is left is the viewer role the member's group holds in the space.)
		role, perms := permsOfSpace(t, f.memB, f.spaceB)
		if role != "viewer" || !slices.Equal(perms, []string{"read"}) {
			t.Fatalf("a role of another organisation gives %q %v", role, perms)
		}
		f.memB.do("POST", spaceMembers(f), map[string]any{"username": "adm-b", "role": "viewer"}).want(t, 403, "no_permission")
	})
}

// §7 item 3 for spaces, and 3.5: changing a role applies at once to everyone it reaches, directly and through a
// group; deleting a held role needs replaceWith, applied in the same transaction.
func TestChangingAndDeletingASpaceRoleReachesItsHolders(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mod := mkSpaceRole(t, f.admB, f.tenB, "Moderator", moderatorKeys...)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "via-group", Role: "member", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		viaGroup := mustUserID(t, a, "via-group")
		vg := a.newClient("")
		vg.do("POST", "/api/login", map[string]any{"identifier": "via-group", "password": pw}).want(t, 200, "")
		crew := f.admB.mkGroup(t, "Crew", "local")
		f.groupAdd(t, f.admB, crew, viaGroup)
		f.admB.do("POST", "/api/spaces/"+f.spaceB+"/groups", map[string]any{"groupId": crew, "role": mod}).want(t, 201, "")
		f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": mod}).want(t, 200, "")
		for _, c := range []*client{f.memB, vg} {
			if _, perms := permsOfSpace(t, c, f.spaceB); !slices.Equal(perms, []string{"read", "write", "members"}) {
				t.Fatalf("what the role gives: %v", perms)
			}
		}
		// The list says how it is held.
		g := f.admB.do("GET", rolesPath(f.tenB, "/", mod), nil).want(t, 200, "")
		if g.body["role"].(map[string]any)["people"] != float64(1) || g.body["role"].(map[string]any)["groups"] != float64(1) || g.body["role"].(map[string]any)["spaces"] != float64(1) {
			t.Fatal(g.raw)
		}
		if h := g.body["holders"].(map[string]any); len(h["people"].([]any)) != 1 || len(h["groups"].([]any)) != 1 || h["people"].([]any)[0].(map[string]any)["space"] != f.spaceB {
			t.Fatal(g.raw)
		}
		// Narrowing it: both are read again at their next request, with no other change.
		f.admB.do("PATCH", rolesPath(f.tenB, "/", mod), map[string]any{"keys": []string{"space.read", "space.write"}}).want(t, 200, "")
		for _, c := range []*client{f.memB, vg} {
			role, perms := permsOfSpace(t, c, f.spaceB)
			if !slices.Equal(perms, []string{"read", "write"}) || role != "editor" { // a set a built-in role holds exactly is named so
				t.Fatalf("after narrowing: %q %v", role, perms)
			}
		}
		f.memB.do("POST", spaceMembers(f), map[string]any{"username": "adm-b", "role": "viewer"}).want(t, 403, "no_permission")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", mod), map[string]any{"keys": moderatorKeys}).want(t, 200, "")
		// Widening it again reaches them the same way.
		for _, c := range []*client{f.memB, vg} {
			if _, perms := permsOfSpace(t, c, f.spaceB); !slices.Equal(perms, []string{"read", "write", "members"}) {
				t.Fatalf("after widening: %v", perms)
			}
		}
		// Deleting a held role: not without a role in its place, nor with one that is not offered.
		r := f.admB.do("DELETE", rolesPath(f.tenB, "/", mod), nil).want(t, 409, "role_in_use")
		if r.body["members"] != float64(1) || r.body["groups"] != float64(1) || r.body["spaces"] != float64(1) {
			t.Fatalf("the counts: %s", r.raw)
		}
		f.admB.do("DELETE", rolesPath(f.tenB, "/", mod)+"?replaceWith=owner", nil).want(t, 400, "invalid_role")
		f.admB.do("DELETE", rolesPath(f.tenB, "/", mod)+"?replaceWith=nonsense", nil).want(t, 400, "invalid_role")
		f.admB.do("GET", rolesPath(f.tenB, "/", mod), nil).want(t, 200, "")
		f.admB.do("DELETE", rolesPath(f.tenB, "/", mod)+"?replaceWith=viewer", nil).want(t, 204, "")
		for _, c := range []*client{f.memB, vg} {
			if role, perms := permsOfSpace(t, c, f.spaceB); role != "viewer" || !slices.Equal(perms, []string{"read"}) {
				t.Fatalf("after the deletion: %q %v", role, perms)
			}
		}
		if got, _ := store.MemberRole(context.Background(), a.st.Q(), f.spaceB, f.userB); got != "viewer" {
			t.Fatalf("the member row: %q", got)
		}
		// The audit rows say what became of it.
		var seen bool
		for _, x := range roleAuditRows(t, f, "role_deleted") {
			d := x.(map[string]any)["detail"].(map[string]any)
			if d["scope"] == "space" && d["replacedWith"] == "viewer" && d["spaces"] == float64(1) {
				seen = true
			}
		}
		if !seen {
			t.Fatal("the deletion of a space role is not audited with what replaced it")
		}
		// One nobody holds goes without a replacement.
		free := mkSpaceRole(t, f.admB, f.tenB, "Free", "space.read")
		f.admB.do("DELETE", rolesPath(f.tenB, "/", free), nil).want(t, 204, "")
	})
}

// Owner stays a name: a custom role with all four permissions is not an owner (the effective role of its holder is
// its own id, not "owner"), the last owner rule counts the owner role only, and it is never the Git author.
func TestACustomRoleWithAllPermissionsIsNotAnOwner(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		all := mkSpaceRole(t, f.admB, f.tenB, "Everything", "space.read", "space.write", "space.members.manage", "space.manage")
		f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": all}).want(t, 200, "")
		role, perms := permsOfSpace(t, f.memB, f.spaceB)
		if role != all || len(perms) != 4 {
			t.Fatalf("named %q %v", role, perms)
		}
		admB := mustUserID(t, a, "adm-b")
		// The administrator is the only owner: they cannot be demoted or leave while the other holds a role of
		// all four permissions.
		f.admB.do("PATCH", spaceMembers(f, admB), map[string]any{"role": "viewer"}).want(t, 409, "last_owner")
		f.admB.do("DELETE", spaceMembers(f, admB), nil).want(t, 409, "last_owner")
		if first, _, err := store.SpaceOwner(context.Background(), a.st.Q(), f.spaceB); err != nil || first == nil || first.ID != admB {
			t.Fatalf("the Git author: %+v %v", first, err)
		}
		// The members list names the owner and the role of everything by what they are.
		l := f.admB.do("GET", spaceMembers(f), nil).want(t, 200, "")
		eff := map[string]string{}
		for _, x := range l.body["members"].([]any) {
			m := x.(map[string]any)
			eff[m["username"].(string)] = m["effectiveRole"].(string)
		}
		if eff["adm-b"] != "owner" || eff["mem-b"] != all {
			t.Fatalf("effective roles: %v", eff)
		}
	})
}

// §7 item 6 for spaces: with the capability off the roles give nothing (the cached lists are read again when the
// setting changes), and they are back when it is on.
func TestSpaceRolesGiveNothingWhileTheCapabilityIsOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		mod := mkSpaceRole(t, f.admB, f.tenB, "Moderator", moderatorKeys...)
		f.admB.do("PATCH", spaceMembers(f, f.userB), map[string]any{"role": mod}).want(t, 200, "")
		if _, perms := permsOfSpace(t, f.memB, f.spaceB); !slices.Equal(perms, []string{"read", "write", "members"}) {
			t.Fatalf("on: %v", perms)
		}
		rule := "/api/admin/tenants/" + f.tenB + "/settings/features.customRoles"
		f.root.do("PUT", rule, map[string]any{"siteRule": map[string]any{"value": false, "lower": map[string]any{"mode": "lock"}}}).want(t, 200, "")
		// (What is left is the viewer role the member's group holds in the space.)
		if _, perms := permsOfSpace(t, f.memB, f.spaceB); !slices.Equal(perms, []string{"read"}) {
			t.Fatalf("off: %v", perms)
		}
		f.memB.do("POST", spaceMembers(f), map[string]any{"username": "adm-b", "role": "viewer"}).want(t, 403, "no_permission")
		// The offered roles are the built-in ones while it is off.
		o := f.admB.do("GET", "/api/spaces/"+f.spaceB+"/roles", nil).want(t, 200, "")
		if n := len(o.body["roles"].([]any)); n != 3 {
			t.Fatalf("offered while off: %s", o.raw)
		}
		f.root.do("PUT", rule, map[string]any{"siteRule": nil}).want(t, 200, "")
		if _, perms := permsOfSpace(t, f.memB, f.spaceB); !slices.Equal(perms, []string{"read", "write", "members"}) {
			t.Fatalf("on again: %v", perms)
		}
	})
}

// The side door of the takeover rule: an administrator who is not a member of a space may not give a role that
// manages it, so they give a helper a role that does not and then add space.manage to the role. The edit is refused
// while anything holds the role; a role nobody holds takes it, and the role that manages is given as before (by
// whoever may give it).
func TestAHeldSpaceRoleIsNotEditedIntoTheManagementOfASpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// A space of a member of the organisation, where the administrator is no member, with a helper in it.
		sp := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Help desk"}).want(t, 201, "").body["id"].(string)
		helperPath := "/api/spaces/" + sp + "/members/" + mustUserID(t, a, "dual")
		f.memB.do("POST", "/api/spaces/"+sp+"/members", map[string]any{"username": "dual", "role": "viewer"}).want(t, 201, "")
		helper := mkSpaceRole(t, f.admB, f.tenB, "Helper", moderatorKeys...)
		f.admB.do("PATCH", helperPath, map[string]any{"role": helper}).want(t, 200, "")
		// The rule itself: this administrator may not give a role that manages the space.
		boss := mkSpaceRole(t, f.admB, f.tenB, "Boss", "space.read", "space.manage")
		f.admB.do("PATCH", helperPath, map[string]any{"role": boss}).want(t, 403, "takeover_required")
		// The side door is shut, with a message of its own, and nothing changes.
		r := f.admB.do("PATCH", rolesPath(f.tenB, "/", helper), map[string]any{"keys": append(slices.Clone(moderatorKeys), "space.manage")}).want(t, 409, "role_in_use")
		if m, _ := r.body["message"].(string); !strings.Contains(m, "cannot be given the management of a space") {
			t.Fatalf("the message: %s", r.raw)
		}
		g := f.admB.do("GET", rolesPath(f.tenB, "/", helper), nil).want(t, 200, "")
		if !slices.Equal(toStrings(g.body["role"].(map[string]any)["keys"]), moderatorKeys) {
			t.Fatalf("a refused edit changed the role: %s", g.raw)
		}
		if role, perms := permsOfSpace(t, f.dualB, sp); role != helper || !slices.Equal(perms, []string{"read", "write", "members"}) {
			t.Fatalf("the helper after the refusal: %q %v", role, perms)
		}
		// What stays allowed: another key, taking the management away, and a role nobody holds.
		f.admB.do("PATCH", rolesPath(f.tenB, "/", helper), map[string]any{"name": "Helpers"}).want(t, 200, "")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", helper), map[string]any{"keys": []string{"space.read", "space.write"}}).want(t, 200, "")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", boss), map[string]any{"keys": []string{"space.read", "space.write", "space.manage"}}).want(t, 200, "")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", boss), map[string]any{"keys": []string{"space.read"}}).want(t, 200, "")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", boss), map[string]any{"keys": []string{"space.read", "space.manage"}}).want(t, 200, "")
	})
}
