package api_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// 3.7 PR 4: an organisation's administrators manage MEMBERSHIPS only (role,
// suspend, remove). The account is the person's own, whatever its address, and
// only a site administrator acts on it. The people an organisation's
// administrator sees are its members, by membership.

// accountRoutes are the acts on a person's account that an organisation's
// administrator reaches by a route: each answers 403 account_not_held for their
// own member and 404 for a person who is not in their organisation.
func accountRoutes(id string) []struct {
	method, path string
	body         any
} {
	return []struct {
		method, path string
		body         any
	}{
		{"PATCH", "/api/users/" + id, map[string]any{"name": "x"}},
		{"PATCH", "/api/users/" + id, map[string]any{"email": "x@example.test"}},
		{"PATCH", "/api/users/" + id, map[string]any{"disabled": true}},
		{"PATCH", "/api/users/" + id, map[string]any{"role": "viewer"}},
		{"POST", "/api/users/" + id + "/password", map[string]any{"password": "Another-pass-1"}},
		{"POST", "/api/users/" + id + "/password-reset", map[string]any{}},
		{"GET", "/api/users/" + id + "/passkeys", nil},
		{"DELETE", "/api/users/" + id + "/passkeys/PKX0000001", nil},
		{"GET", "/api/users/" + id + "/sessions", nil},
		{"DELETE", "/api/users/" + id + "/sessions", nil},
		{"GET", "/api/users/" + id + "/links", nil},
		{"DELETE", "/api/users/" + id + "/links/LNKX000001", nil},
		{"DELETE", "/api/users/" + id, nil},
		{"GET", "/api/admin/users/" + id + "/deletion", nil},
		{"POST", "/api/admin/users/" + id + "/view-as", map[string]any{"reason": "x"}},
	}
}

func TestAnOrganisationAdministratorNeverActsOnAMembersAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for _, r := range accountRoutes(f.userA) {
			f.admA.do(r.method, r.path, r.body).want(t, 403, "account_not_held")
		}
		// The people's tokens and grants too (the account's).
		for _, p := range []string{"/api/admin/tokens", "/api/admin/grants"} {
			f.admA.do("GET", p, nil).want(t, 403, "account_not_held")
		}
		// A person who is only in B is not there at all: the same answer as for one that does not exist.
		for _, r := range accountRoutes(f.userB) {
			if got, fake := f.admA.do(r.method, r.path, r.body), f.admA.do(r.method, strings.ReplaceAll(r.path, f.userB, fakeID), r.body); shape(got) != shape(fake) || got.code != 404 {
				t.Errorf("%s %s: B's person answered %s, a made-up id %s", r.method, r.path, shape(got), shape(fake))
			}
		}
		// Nothing changed.
		if u := userTenant(t, a, "mem-a"); u.Name != "Member A" || u.Disabled {
			t.Fatalf("an account was changed: %+v", u)
		}
		// The site's administrator does every one of them.
		f.root.do("PATCH", "/api/users/"+f.userA, map[string]any{"name": "By root"}).want(t, 200, "")
		f.root.do("GET", "/api/users/"+f.userA+"/sessions", nil).want(t, 200, "")
		// What an organisation's administrator reads of a member is the name and address.
		got := f.admA.do("GET", "/api/users/"+f.userA, nil).want(t, 200, "").body["user"].(map[string]any)
		for _, k := range []string{"passkeys", "sso", "quota", "lastActive"} {
			if _, has := got[k]; has && got[k] != nil && got[k] != float64(0) {
				t.Errorf("an organisation's administrator reads %s of an account: %v", k, got)
			}
		}
	})
}

func TestAnOrganisationAdministratorChangesRoleStateAndRemovesAMember(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/admin/tenants/" + f.tenA + "/members/"
		list := func(c *client, q string) map[string]map[string]any {
			t.Helper()
			out := map[string]map[string]any{}
			for _, it := range c.do("GET", "/api/admin/tenants/"+f.tenA+"/members"+q, nil).want(t, 200, "").body["members"].([]any) {
				m := it.(map[string]any)
				out[m["username"].(string)] = m
			}
			return out
		}
		// The list: the organisation's people, each with role, state and way in, and the name and address only.
		l := list(f.admA, "")
		if len(l) != 3 || l["mem-a"]["role"] != "member" || l["mem-a"]["state"] != "active" || l["adm-a"]["role"] != "admin" || l["dual"]["role"] != "admin" {
			t.Fatalf("%v", l)
		}
		if l["mem-a"]["via"] != "invite" || l["mem-a"]["joined"] == "" || l["mem-a"]["userId"] != f.userA {
			t.Fatalf("%v", l["mem-a"])
		}
		for _, k := range []string{"passkeys", "sso", "sessions", "quota"} {
			if _, has := l["mem-a"][k]; has {
				t.Fatalf("the members list carries %s of the account", k)
			}
		}
		// Role and state, one request each or both.
		f.admA.do("PATCH", base+f.userA, map[string]any{"role": "viewer"}).want(t, 200, "")
		got := f.admA.do("PATCH", base+f.userA, map[string]any{"state": "suspended"}).want(t, 200, "").body["member"].(map[string]any)
		if got["role"] != "viewer" || got["state"] != "suspended" {
			t.Fatalf("%v", got)
		}
		if l = list(f.admA, ""); l["mem-a"]["role"] != "viewer" || l["mem-a"]["state"] != "suspended" {
			t.Fatalf("a suspended person's role is listed with their state, not as nothing: %v", l["mem-a"])
		}
		if l = list(f.admA, "?state=suspended"); len(l) != 1 {
			t.Fatalf("%v", l)
		}
		// A suspended membership reaches nothing; the account is untouched (they still sign in).
		f.memA.do("GET", "/api/spaces/"+f.spaceA+"/pages", nil).want(t, 404, "")
		f.memA.do("GET", "/api/account", nil).want(t, 200, "")
		f.admA.do("PATCH", base+f.userA, map[string]any{"state": "active", "role": "member"}).want(t, 200, "")
		f.memA.do("GET", "/api/spaces/"+f.spaceA+"/pages", nil).want(t, 200, "")
		f.admA.do("PATCH", base+f.userA, map[string]any{}).want(t, 400, "invalid")
		f.admA.do("PATCH", base+f.userA, map[string]any{"role": "owner"}).want(t, 400, "invalid")
		f.admA.do("PATCH", base+f.userA, map[string]any{"state": "gone"}).want(t, 400, "invalid")
		// Audited with the tenant.
		a.auth.FlushAudit(t.Context())
		if rows := f.admA.audit(t, "member_changed"); len(rows) < 3 {
			t.Fatalf("%v", rows)
		}
		// Remove: the person leaves the organisation and nothing else.
		f.admA.do("DELETE", base+f.userA, nil).want(t, 204, "")
		if l = list(f.admA, ""); len(l) != 2 || l["mem-a"] != nil {
			t.Fatalf("%v", l)
		}
		f.memA.do("GET", "/api/account", nil).want(t, 200, "")
		f.memA.do("GET", "/api/spaces/"+f.spaceA+"/pages", nil).want(t, 404, "")
		f.admA.do("DELETE", base+f.userA, nil).want(t, 404, "not_found")
		// A member is not an administrator of anything, and B's person is not here.
		f.memB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userB, map[string]any{"state": "suspended"}).want(t, 403, "forbidden")
		f.admA.do("PATCH", base+f.userB, map[string]any{"state": "suspended"}).want(t, 404, "not_found")
		f.admA.do("GET", "/api/admin/tenants/"+f.tenB+"/members", nil).want(t, 404, "not_found")
		// The personal home has no memberships.
		f.root.do("GET", "/api/admin/tenants/"+store.DefaultTenantID+"/members", nil).want(t, 404, "not_found")
		if err := store.RemoveMembership(t.Context(), a.st.Q(), store.DefaultTenantID, f.userA); err != store.ErrDefaultTenantMembership {
			t.Fatalf("the personal home was left: %v", err)
		}
	})
}

// The sole owner of a space of the organisation is not removed with it, and
// the organisation's last administrator is not taken away.
func TestRemovingTheSoleOwnerOrTheLastAdministratorIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		base := "/api/admin/tenants/" + f.tenB + "/members/"
		admB := mustUserID(t, a, "adm-b")
		// adm-b alone owns Space B, which only a group of viewers is in besides: they cannot be removed from B
		// without an heir (an editor would inherit it by the plan, so mem-b leaves the space first).
		f.admB.do("DELETE", "/api/spaces/"+f.spaceB+"/members/"+f.userB, nil).want(t, 204, "")
		f.root.do("DELETE", base+admB, nil).want(t, 409, "heir_required")
		// An administrator does not demote or remove themself.
		f.admB.do("PATCH", base+admB, map[string]any{"role": "member"}).want(t, 409, "conflict")
		f.admB.do("DELETE", base+admB, nil).want(t, 409, "conflict")
		// Another who holds the key by a role of their own does not change an administrator.
		grantRole(t, a, "RM", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, "tenant.settings.read", "tenant.users.read", "tenant.users.manage")
		// A person who holds the key by a role alone holds less than an administrator does, so is outranked by one
		// (docs/design/custom-roles.md, 2.4): that refusal comes before the last administrator is counted.
		f.memB.do("PATCH", base+admB, map[string]any{"role": "member"}).want(t, 403, "forbidden")
		f.memB.do("PATCH", base+admB, map[string]any{"state": "suspended"}).want(t, 403, "forbidden")
		// With a second administrator, one may be demoted.
		f.admB.do("PATCH", base+f.userB, map[string]any{"role": "admin"}).want(t, 200, "")
		f.memB.do("PATCH", base+admB, map[string]any{"role": "member"}).want(t, 200, "")
	})
}

// The person of two organisations (and a personal space) is, to the
// administrator of one of them, a member of it and nothing more.
func TestTheDualPersonIsOnlyAMemberToEachOrganisationsAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		personal := f.dual.personalSpace()
		in := func(c *client, q string) string {
			return c.do("GET", "/api/admin/tenants/"+f.tenA+"/members"+q, nil).want(t, 200, "").raw
		}
		// A's administrator sees their membership in A: role there, and nothing of B or of the personal home.
		ownA := []string{f.tenA, f.userA, f.userDual, f.spaceA, f.groupA, f.inviteA}
		for _, c := range []*client{f.admA, f.memA} {
			var me struct {
				User struct {
					ID string `json:"id"`
				} `json:"user"`
			}
			if err := json.Unmarshal([]byte(c.do("GET", "/api/session", nil).want(t, 200, "").raw), &me); err != nil || me.User.ID == "" {
				t.Fatalf("session: %v", err)
			}
			ownA = append(ownA, me.User.ID)
		}
		for _, raw := range []string{
			in(f.admA, ""),
			f.admA.do("GET", "/api/users", nil).want(t, 200, "").raw,
			f.admA.do("GET", "/api/users/"+f.userDual, nil).want(t, 200, "").raw,
			f.admA.do("GET", "/api/users/"+f.userDual+"/memberships", nil).want(t, 200, "").raw,
			f.admA.do("GET", "/api/admin/spaces?owner="+f.userDual, nil).want(t, 200, "").raw,
		} {
			// (Ids of different kinds may be the same string, the fixture's clock being frozen: one of B's that
			// is also the id of one of A's own people or things says nothing of B.)
			for _, id := range append(f.bIDs(), personal) {
				if id != "" && !slices.Contains(ownA, id) && strings.Contains(raw, id) {
					t.Errorf("A's administrator reads %q: %s", id, raw)
				}
			}
		}
		if got := in(f.admA, ""); !strings.Contains(got, `"username":"dual"`) || !strings.Contains(got, `"role":"admin"`) {
			t.Fatalf("A's administrator does not see their member: %s", got)
		}
		// Likewise for B's: a plain member, with no word of A.
		raw := f.admB.do("GET", "/api/admin/tenants/"+f.tenB+"/members", nil).want(t, 200, "").raw
		if !strings.Contains(raw, `"username":"dual"`) || strings.Contains(raw, f.tenA) || strings.Contains(raw, "Space A") {
			t.Fatalf("%s", raw)
		}
		// The dual person's role in A is not changed by B's administrator, and the other way round.
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenA+"/members/"+f.userDual, map[string]any{"role": "member"}).want(t, 404, "not_found")
		f.admA.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userDual, map[string]any{"role": "admin"}).want(t, 404, "not_found")
		if m, err := store.GetMembership(t.Context(), a.st.Q(), f.tenA, f.userDual); err != nil || m.Role != "admin" {
			t.Fatalf("A's membership: %+v %v", m, err)
		}
		// Removing them from A leaves B (and their personal space) as they were.
		f.admA.do("DELETE", "/api/admin/tenants/"+f.tenA+"/members/"+f.userDual, nil).want(t, 204, "")
		if m, err := store.GetMembership(t.Context(), a.st.Q(), f.tenB, f.userDual); err != nil || m.Role != "member" || m.State != store.MemberActive {
			t.Fatalf("B's membership: %+v %v", m, err)
		}
		if f.dual.personalSpace() != personal {
			t.Fatal("their personal space went with the membership")
		}
		f.dual.do("GET", "/api/account", nil).want(t, 200, "")
	})
}

// A suspended administrator is refused every route that takes the tenant from
// the query or the body, as the ones that take it from the path (3.7).
func TestASuspendedAdministratorIsRefusedTheRoutesThatTakeTheTenantFromTheQueryOrBody(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		rows := []map[string]any{{"user": "new@example.test", "role": "member"}}
		calls := []struct {
			name, method, path string
			body               any
		}{
			{"admin-create in the body's tenant", "POST", "/api/admin/users", map[string]any{"tenant": f.tenB, "username": "nu", "email": "nu@example.test"}},
			{"an invite for the body's tenant", "POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "member"}},
			{"members batch for the body's tenant", "POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenB, "rows": rows}},
			{"members batch dry run", "POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenB, "dryRun": true, "rows": rows}},
			{"a confirmation for the body's tenant", "POST", "/api/admin/confirm", map[string]any{"action": "domain_join_off", "tenant": f.tenB, "domain": f.domainB}},
			{"the people of a group of the tenant", "GET", "/api/people?group=" + f.groupB, nil},
			{"the group's batch", "POST", "/api/admin/groups/" + f.groupB + "/members/batch", map[string]any{"rows": []map[string]any{{"user": "mem-b"}}}},
			{"the query's tenant", "GET", "/api/users?tenant=" + f.tenB, nil},
		}
		// Before: the administrator reaches what is theirs.
		f.admB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "member"}).want(t, 201, "")
		suspend(t, a, f.tenB, admB)
		for _, c := range calls {
			if r := f.admB.do(c.method, c.path, c.body); r.code != 403 && r.code != 404 {
				t.Errorf("%s as a suspended administrator of B: %d %s", c.name, r.code, r.raw)
			}
		}
		if n := f.countOf(`SELECT COUNT(*) FROM users WHERE username = 'nu'`); n != 0 {
			t.Fatal("a suspended administrator made an account")
		}
	})
}

// A personal account is as it was: its home is the default tenant, it has no
// organisation, and nobody but a site administrator acts on it.
func TestAPersonalAccountIsAsItWas(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		pat := a.addUser("pat", pw, "member")
		r := pat.do("GET", "/api/session", nil).want(t, 200, "")
		u := r.user()
		if u["tenant"].(map[string]any)["slug"] != "default" || u["role"] != "member" || len(u["tenants"].([]any)) != 0 || u["current"] != store.DefaultTenantID {
			t.Fatalf("%s", r.raw)
		}
		pat.do("PATCH", "/api/account", map[string]any{"name": "Pat Two"}).want(t, 200, "")
		sp := pat.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces WHERE id = ? AND tenant_id = ?`, sp, store.DefaultTenantID); n != 1 {
			t.Fatal("a personal account's space is not in the personal home")
		}
		pat.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		root.do("PATCH", "/api/users/"+mustUserID(t, a, "pat"), map[string]any{"name": "Pat Three"}).want(t, 200, "")
		// Every account is in the default tenant, with no row.
		if n := rowCount(t, a, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ?`, mustUserID(t, a, "pat")); n != 0 {
			t.Fatalf("%d memberships", n)
		}
	})
}

// The route table knows the new routes and the 403 they add.
func TestTheMembersRoutesAreRegistered(t *testing.T) {
	t.Parallel()
	want := map[string]bool{
		"GET /api/admin/tenants/{tenant}/members":         false,
		"PATCH /api/admin/tenants/{tenant}/members/{id}":  false,
		"DELETE /api/admin/tenants/{tenant}/members/{id}": false,
	}
	for _, rt := range api.Routes() {
		if _, ok := want[rt.Method+" "+rt.Pattern]; ok {
			want[rt.Method+" "+rt.Pattern] = true
		}
	}
	for k, ok := range want {
		if !ok {
			t.Errorf("%s is not a route", k)
		}
	}
}
