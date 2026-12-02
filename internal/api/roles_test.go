package api_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// An organisation's custom roles (docs/design/custom-roles.md, 2 and 4): made, changed, given and deleted by its
// administrators, with the answers of the contract.

func rolesPath(tenant string, more ...string) string {
	return "/api/admin/tenants/" + tenant + "/roles" + strings.Join(more, "")
}

func holderPath(tenant, role, kind, subject string) string {
	return rolesPath(tenant, "/", role, "/holders/", kind, "/", subject)
}

// can says whether the session of c holds the key in its current organisation.
func can(t *testing.T, c *client, key string) bool {
	t.Helper()
	return slices.Contains(permissionsOfSession(t, c), key)
}

func roleAuditRows(t *testing.T, f *tenFx, kind string) []any {
	t.Helper()
	f.a.auth.FlushAudit(context.Background())
	r := f.root.do("GET", "/api/admin/audit?kind="+kind, nil).want(t, 200, "")
	items, _ := r.body["items"].([]any)
	return items
}

func TestOrganisationRolesAreMadeChangedGivenAndDeleted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		r := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": " Auditors ", "description": "Read the audit", "keys": []string{"tenant.audit.read", "tenant.users.read"}}).want(t, 201, "")
		role := r.body["role"].(map[string]any)
		id := role["id"].(string)
		if role["name"] != "Auditors" || role["scope"] != "tenant" || role["description"] != "Read the audit" || len(role["keys"].([]any)) != 2 {
			t.Fatal(r.raw)
		}
		if r.resp.Header.Get("Location") != rolesPath(f.tenB, "/", id) {
			t.Fatalf("Location: %q", r.resp.Header.Get("Location"))
		}
		// A role held by nobody gives nothing.
		if can(t, f.memB, "tenant.audit.read") {
			t.Fatal("a role nobody holds gives its keys")
		}
		// Giving it reaches the person at their very next request (their cached subject is dropped), and a second
		// giving changes nothing and is not audited again.
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		if !can(t, f.memB, "tenant.audit.read") || !can(t, f.memB, "tenant.users.read") || can(t, f.memB, "tenant.users.manage") {
			t.Fatalf("what a holder holds: %v", permissionsOfSession(t, f.memB))
		}
		f.memB.do("GET", "/api/admin/audit", nil).want(t, 200, "")
		// The list and the one role, with who holds it.
		l := f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "")
		var mine map[string]any
		for _, x := range l.body["roles"].([]any) {
			if x.(map[string]any)["id"] == id {
				mine = x.(map[string]any)
			}
		}
		if mine == nil || mine["people"] != float64(1) || mine["groups"] != float64(0) {
			t.Fatal(l.raw)
		}
		built := l.body["builtIn"].([]any)
		if len(built) != 3 || built[0].(map[string]any)["name"] != "admin" || len(built[0].(map[string]any)["keys"].([]any)) != len(authz.AccountRoleKeys("admin").Keys()) {
			t.Fatalf("the built-in roles come first, read only: %v", built)
		}
		g := f.admB.do("GET", rolesPath(f.tenB, "/", id), nil).want(t, 200, "")
		people := g.body["holders"].(map[string]any)["people"].([]any)
		if len(people) != 1 || people[0].(map[string]any)["id"] != f.userB || people[0].(map[string]any)["username"] != "mem-b" {
			t.Fatal(g.raw)
		}
		// A group holds it too: its people hold it.
		f.admB.do("PUT", holderPath(f.tenB, id, "group", f.groupB), nil).want(t, 204, "")
		if g := f.admB.do("GET", rolesPath(f.tenB, "/", id), nil).want(t, 200, ""); len(g.body["holders"].(map[string]any)["groups"].([]any)) != 1 {
			t.Fatal(g.raw)
		}
		f.admB.do("DELETE", holderPath(f.tenB, id, "group", f.groupB), nil).want(t, 204, "")
		// Narrowing its keys takes them from every holder at once; the name and the description change on their own.
		r = f.admB.do("PATCH", rolesPath(f.tenB, "/", id), map[string]any{"keys": []string{"tenant.audit.read"}}).want(t, 200, "")
		if len(r.body["role"].(map[string]any)["keys"].([]any)) != 1 || r.body["role"].(map[string]any)["people"] != float64(1) {
			t.Fatal(r.raw)
		}
		if can(t, f.memB, "tenant.users.read") || !can(t, f.memB, "tenant.audit.read") {
			t.Fatalf("a narrowed role: %v", permissionsOfSession(t, f.memB))
		}
		r = f.admB.do("PATCH", rolesPath(f.tenB, "/", id), map[string]any{"name": "Readers", "description": ""}).want(t, 200, "")
		if r.body["role"].(map[string]any)["name"] != "Readers" || r.body["role"].(map[string]any)["description"] != "" {
			t.Fatal(r.raw)
		}
		f.admB.do("PATCH", rolesPath(f.tenB, "/", id), map[string]any{}).want(t, 400, "invalid")
		// Taking it back, at once; then it is given again and the role is deleted with its grant.
		f.admB.do("DELETE", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		if can(t, f.memB, "tenant.audit.read") {
			t.Fatal("a role taken back still gives its keys")
		}
		f.admB.do("DELETE", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 404, "not_found")
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		f.admB.do("DELETE", rolesPath(f.tenB, "/", id), nil).want(t, 204, "")
		if can(t, f.memB, "tenant.audit.read") {
			t.Fatal("a deleted role still gives its keys")
		}
		f.admB.do("GET", rolesPath(f.tenB, "/", id), nil).want(t, 404, "not_found")
		if n := len(f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "").body["roles"].([]any)); n != 1 { // B's own, of the fixture
			t.Fatalf("%d roles left", n)
		}
		if n := countRows(t, a, `SELECT COUNT(*) FROM role_grants WHERE role_id = ?`, id); n != 0 {
			t.Fatalf("a deleted role left %d grants", n)
		}
		// Every change is audited, with the role's id and name and, for a grant, the subject.
		for kind, want := range map[string]int{"role_created": 1, "role_changed": 2, "role_granted": 3, "role_revoked": 2, "role_deleted": 1} {
			rows := roleAuditRows(t, f, kind)
			if len(rows) != want {
				t.Errorf("%s: %d audit rows, want %d", kind, len(rows), want)
				continue
			}
			raw := fmt.Sprint(rows)
			if !strings.Contains(raw, id) || !strings.Contains(raw, "Auditors") && !strings.Contains(raw, "Readers") {
				t.Errorf("%s does not name the role: %s", kind, raw)
			}
		}
		if !strings.Contains(fmt.Sprint(roleAuditRows(t, f, "role_changed")), "tenant.users.read") {
			t.Error("role_changed does not say which keys were taken away")
		}
		if !strings.Contains(fmt.Sprint(roleAuditRows(t, f, "role_granted")), f.userB) {
			t.Error("role_granted does not name the person")
		}
	})
}

func TestARoleIsHeldToTheRulesOfNamesKeysScopesAndLimits(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		post := func(body map[string]any) result { return f.admB.do("POST", rolesPath(f.tenB), body) }
		for _, name := range []string{"admin", "Member", " VIEWER ", "owner", "editor", "", strings.Repeat("x", 65)} {
			post(map[string]any{"name": name}).want(t, 400, "invalid_role")
		}
		post(map[string]any{"name": "ok", "description": strings.Repeat("d", 201)}).want(t, 400, "invalid_role")
		// The keys: they exist, are of the organisation, and are none that only the built-in roles hold.
		post(map[string]any{"name": "ok", "keys": []string{"tenant.nothing.here"}}).want(t, 400, "invalid_role")
		post(map[string]any{"name": "ok", "keys": []string{"site.status.read"}}).want(t, 400, "invalid_role")
		post(map[string]any{"name": "ok", "keys": []string{"space.read"}}).want(t, 400, "invalid_role")
		post(map[string]any{"name": "ok", "keys": []string{"tenant.roles.manage"}}).want(t, 400, "invalid_role")
		// The spaces' level has its own keys (spaceroles_test.go); an organisation's key is none of them.
		post(map[string]any{"name": "ok", "scope": "space", "keys": []string{"tenant.users.read"}}).want(t, 400, "invalid_role")
		post(map[string]any{"name": "ok", "scope": "planet"}).want(t, 400, "invalid_role")
		f.admB.do("GET", rolesPath(f.tenB)+"?level=space", nil).want(t, 200, "")
		f.admB.do("GET", rolesPath(f.tenB)+"?level=planet", nil).want(t, 400, "invalid_role")
		// An empty list of keys is a role being prepared; the name is unique without regard to case.
		first := post(map[string]any{"name": "Prepared"}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		post(map[string]any{"name": "prepared"}).want(t, 409, "role_exists")
		other := post(map[string]any{"name": "Other"}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		f.admB.do("PATCH", rolesPath(f.tenB, "/", other), map[string]any{"name": "PREPARED"}).want(t, 409, "role_exists")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", first), map[string]any{"name": "admin"}).want(t, 400, "invalid_role")
		f.admB.do("PATCH", rolesPath(f.tenB, "/", first), map[string]any{"name": "prepared"}).want(t, 200, "")
		// The name is free in another organisation.
		f.admA.do("POST", rolesPath(f.tenA), map[string]any{"name": "Prepared"}).want(t, 201, "")
		// 50 roles of the level (the fixture's own, these two, and the rest); the 51st is refused.
		for i := 4; i <= 50; i++ {
			post(map[string]any{"name": fmt.Sprintf("role %d", i)}).want(t, 201, "")
		}
		post(map[string]any{"name": "one too many"}).want(t, 409, "role_limit")
		// A person holds 20 directly; the 21st is refused, and a role held already does not count again.
		l := f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "").body["roles"].([]any)
		for i := 0; i < 20; i++ {
			f.admB.do("PUT", holderPath(f.tenB, l[i].(map[string]any)["id"].(string), "user", f.userB), nil).want(t, 204, "")
		}
		f.admB.do("PUT", holderPath(f.tenB, l[0].(map[string]any)["id"].(string), "user", f.userB), nil).want(t, 204, "")
		f.admB.do("PUT", holderPath(f.tenB, l[20].(map[string]any)["id"].(string), "user", f.userB), nil).want(t, 409, "role_limit")
		// Someone who is not a member, a group of another organisation and a role of another one are not found.
		f.admB.do("PUT", holderPath(f.tenB, first, "user", f.userA), nil).want(t, 404, "not_found")
		f.admB.do("PUT", holderPath(f.tenB, first, "group", f.groupA), nil).want(t, 404, "not_found")
		f.admB.do("PUT", holderPath(f.tenB, first, "robot", f.userB), nil).want(t, 400, "invalid")
		f.admA.do("GET", rolesPath(f.tenA, "/", first), nil).want(t, 404, "not_found")
	})
}

func TestOnlyAnAdministratorMakesRolesAndASiteRoleCannotHoldTheKey(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.memB.do("GET", rolesPath(f.tenB), nil).want(t, 403, "forbidden")
		f.memB.do("POST", rolesPath(f.tenB), map[string]any{"name": "mine"}).want(t, 403, "forbidden")
		// A role that holds every key a role may hold: it reads the roles (tenant.users.read), and makes none.
		var keys []string
		for _, k := range authz.GrantableKeys().Intersect(authz.OfScope(authz.ScopeTenant)).Keys() {
			keys = append(keys, k.Name())
		}
		grantRole(t, a, "RALLKEYS", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, keys...)
		f.memB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "")
		f.memB.do("POST", rolesPath(f.tenB), map[string]any{"name": "mine"}).want(t, 403, "forbidden")
		f.memB.do("PUT", holderPath(f.tenB, "RALLKEYS", "user", f.userB), nil).want(t, 403, "forbidden")
		if can(t, f.memB, "tenant.roles.manage") {
			t.Fatal("a custom role holds tenant.roles.manage")
		}
		// Another organisation's administrator is not found.
		f.admA.do("GET", rolesPath(f.tenB), nil).want(t, 404, "not_found")
		// The personal home has no custom roles.
		f.root.do("GET", rolesPath(store.DefaultTenantID), nil).want(t, 404, "not_found")
	})
}

// Making, changing, deleting and giving a role asks for a fresh session; reading does not.
func TestRoleChangesAskForAFreshSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Prepared"}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		stale(a)
		wantReverify(t, f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Another"}))
		wantReverify(t, f.admB.do("PATCH", rolesPath(f.tenB, "/", id), map[string]any{"name": "Renamed"}))
		wantReverify(t, f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil))
		wantReverify(t, f.admB.do("DELETE", holderPath(f.tenB, id, "user", f.userB), nil))
		wantReverify(t, f.admB.do("DELETE", rolesPath(f.tenB, "/", id), nil))
		f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "")
		f.admB.do("GET", rolesPath(f.tenB, "/", id), nil).want(t, 200, "")
		f.admB.reverify(t)
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
	})
}

// §7 item 6: with the capability off, the stored roles give nothing and the routes answer feature_off; they come
// back when it is on.
func TestRolesGiveNothingWhileTheCapabilityIsOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		id := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Auditors", "keys": []string{"tenant.audit.read"}}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		if !can(t, f.memB, "tenant.audit.read") {
			t.Fatal("the role gives nothing with the capability on")
		}
		rule := "/api/admin/tenants/" + f.tenB + "/settings/features.customRoles"
		f.root.do("PUT", rule, map[string]any{"siteRule": map[string]any{"value": false, "lower": map[string]any{"mode": "lock"}}}).want(t, 200, "")
		// At the next request, with no other change: the subject is built without the tenant's roles.
		if can(t, f.memB, "tenant.audit.read") {
			t.Fatal("a role gives its keys while the capability is off")
		}
		f.memB.do("GET", "/api/admin/audit", nil).want(t, 403, "forbidden")
		f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 403, "feature_off")
		f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "More"}).want(t, 403, "feature_off")
		// Another organisation's roles are its own.
		f.admA.do("POST", rolesPath(f.tenA), map[string]any{"name": "More"}).want(t, 201, "")
		// What was stored is there when it is on again.
		f.root.do("PUT", rule, map[string]any{"siteRule": nil}).want(t, 200, "")
		if !can(t, f.memB, "tenant.audit.read") {
			t.Fatal("the role does not come back with the capability")
		}
		f.admB.do("GET", rolesPath(f.tenB), nil).want(t, 200, "")
	})
}

// §7 item 3: a revoke or a narrowed role is seen at the next request, and the cache drops the people it reaches, not
// everyone.
func TestRoleChangesDropTheCachedSubjectsTheyReachOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		// Two people hold the role; a third is untouched. The grants are written behind the cache's back (the
		// store), so only what the API tells the cache about is read again.
		id := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Auditors", "keys": []string{"tenant.audit.read"}}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		f.admB.do("PUT", holderPath(f.tenB, id, "user", f.userB), nil).want(t, 204, "")
		if !can(t, f.memB, "tenant.audit.read") {
			t.Fatal("the grant is not seen")
		}
		// The member's subject is cached; a change of the database behind the cache is not seen...
		if err := store.DeleteRoleGrant(ctx, a.st.Q(), store.RoleGrant{RoleID: id, SubjectKind: store.GrantToUser, SubjectID: f.userB}); err != nil {
			t.Fatal(err)
		}
		other := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Others"}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		f.admB.do("PUT", holderPath(f.tenB, other, "user", f.userDual), nil).want(t, 204, "")
		if !can(t, f.memB, "tenant.audit.read") {
			t.Fatal("a change that reaches another person dropped the cached subject of everyone")
		}
		// ...and is, once the cache is told about the person.
		a.auth.RolesChangedFor(f.userB)
		if can(t, f.memB, "tenant.audit.read") {
			t.Fatal("the cache was told, and still holds the role")
		}
	})
}

// A person who holds any key of the organisation beyond a member's is held to the passkey rule of its
// administrators when it names admin (docs/design/custom-roles.md, 2.5).
func TestAHolderOfARoleIsHeldToThePasskeyRuleOfAdministrators(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.tset(f.admB, f.tenB, "signin.passkeyRoles", []string{"admin"}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		in(duo, f.tenB).want(t, 200, "") // a plain member is not held
		grantRole(t, a, "RPASS", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.duoID, "tenant.audit.read")
		r := in(f.signIn(t, "duo"), f.tenB).want(t, 403, "passkey_required")
		if r.body["tenant"] != f.tenB {
			t.Fatal(r.raw)
		}
		// Another organisation's rule is its own, and the home never asks.
		in(f.signIn(t, "duo"), f.tenC).want(t, 200, "")
		in(f.signIn(t, "duo"), store.DefaultTenantID).want(t, 200, "")
		// Without the role they are a plain member again.
		if err := store.DeleteRoleGrant(context.Background(), a.st.Q(), store.RoleGrant{RoleID: "RPASS", SubjectKind: store.GrantToUser, SubjectID: f.duoID}); err != nil {
			t.Fatal(err)
		}
		a.auth.RolesChangedFor(f.duoID)
		in(f.signIn(t, "duo"), f.tenB).want(t, 200, "")
	})
}
