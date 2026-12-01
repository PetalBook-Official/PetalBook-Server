package api_test

import (
	"context"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

func countRows(t *testing.T, a *acc, query string, args ...any) int {
	t.Helper()
	var n int
	if err := a.st.Q().QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A member leaves an organisation: their places, groups, tokens, grants and
// proofs there go; their account and the other organisation stay.
func TestAMemberLeavesAnOrganisationWithWhatTheyHeldThere(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// The plan first: it changes nothing.
		plan := f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		if plan.body["revoke"].(map[string]any)["tokens"] != float64(1) || plan.body["revoke"].(map[string]any)["grants"] != float64(1) || plan.body["revoke"].(map[string]any)["groups"] != float64(1) {
			t.Fatalf("the plan: %s", plan.raw)
		}
		if countRows(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, f.tenB, f.userB) != 1 {
			t.Fatal("the plan changed the membership")
		}
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
		if countRows(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, f.tenB, f.userB) != 0 {
			t.Fatal("still a member")
		}
		for _, q := range []string{
			`SELECT COUNT(*) FROM space_members m JOIN spaces s ON s.id = m.space_id WHERE m.user_id = ? AND s.tenant_id = ?`,
			`SELECT COUNT(*) FROM group_members m JOIN groups g ON g.id = m.group_id WHERE m.user_id = ? AND g.tenant_id = ?`,
			`SELECT COUNT(*) FROM api_tokens WHERE user_id = ? AND tenant_id = ? AND revoked = 0`,
			`SELECT COUNT(*) FROM oauth_grants WHERE user_id = ? AND tenant_id = ?`,
			`SELECT COUNT(*) FROM api_token_spaces ts JOIN api_tokens t ON t.id = ts.token_id WHERE t.user_id = ? AND t.tenant_id = ?`,
			`SELECT COUNT(*) FROM oauth_grant_spaces`,
		} {
			args := []any{f.userB, f.tenB}
			if q == `SELECT COUNT(*) FROM oauth_grant_spaces` {
				args = nil
			}
			if n := countRows(t, a, q, args...); n != 0 {
				t.Errorf("%d left by %s", n, q)
			}
		}
		// The token answers as a revoked one, at once, and the account lives on.
		tok := a.newClient("")
		tok.headers["Authorization"] = "Bearer " + f.secretB
		tok.do("GET", "/api/spaces/"+f.spaceB+"/pages", nil).want(t, 401, "token_revoked")
		f.memB.do("GET", "/api/account", nil).want(t, 200, "")
		// Not in it any more: as for an organisation that does not exist.
		f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 404, "not_found")
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 404, "not_found")
	})
}

// Leaving the personal home or an organisation that does not exist is not found.
func TestLeavingWhatIsNotAnOrganisationOfTheirsIsNotFound(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		for _, id := range []string{store.DefaultTenantID, fakeID, f.tenA} {
			f.memB.do("GET", "/api/account/tenants/"+id+"/leave", nil).want(t, 404, "not_found")
			f.memB.do("DELETE", "/api/account/tenants/"+id, nil).want(t, 404, "not_found")
		}
		// A person is never taken out of another one by it.
		if countRows(t, a, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ?`, f.userA) != 1 {
			t.Fatal("A's member changed")
		}
	})
}

// The only administrator stays; once there is another, the first may leave.
func TestTheLastAdministratorCannotLeave(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 409, "last_admin")
		plan := f.admB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		if b := plan.body["blockers"].([]any); len(b) != 1 || b[0].(map[string]any)["reason"] != "last_admin" {
			t.Fatalf("the plan says %s", plan.raw)
		}
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userB, map[string]any{"role": "admin"}).want(t, 200, "")
		// Their space with mem-b in it is handed on only to an heir they name.
		f.admB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 409, "heir_required")
		f.admB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{"heir": f.userB}).want(t, 204, "")
	})
}

// A suspended member may leave.
func TestASuspendedMemberMayLeave(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userB, map[string]any{"state": "suspended"}).want(t, 200, "")
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
	})
}

// A person who owns a space alone, that others are in, hands it on to leave:
// 409 heir_required names it, the plan says so, and an heir takes it.
func TestASoleOwnerOfASharedSpaceNeedsAnHeirToLeave(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// mem-b owns a space that only a group is in (no editor to inherit it).
		sp := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		f.memB.do("POST", "/api/spaces/"+sp+"/groups", map[string]any{"groupId": f.groupB, "role": "viewer"}).want(t, 201, "")
		r := f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 409, "heir_required")
		if l := r.body["spaces"].([]any); len(l) != 1 || l[0].(map[string]any)["id"] != sp {
			t.Fatalf("%s", r.raw)
		}
		plan := f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		if l := plan.body["needsHeir"].([]any); len(l) != 1 {
			t.Fatalf("%s", plan.raw)
		}
		// Nothing was done by the refusal.
		if countRows(t, a, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, f.tenB, f.userB) != 1 {
			t.Fatal("left anyway")
		}
		// An heir who is not in the organisation is no heir; one who is takes the space.
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{"heir": f.userA}).want(t, 409, "heir_required")
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{"heir": mustUserID(t, a, "adm-b")}).want(t, 204, "")
		if countRows(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ? AND role = 'owner'`, sp, mustUserID(t, a, "adm-b")) != 1 {
			t.Fatal("the heir does not own it")
		}
		if countRows(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ?`, sp, f.userB) != 0 {
			t.Fatal("the leaver is still in it")
		}
	})
}

// Owners count through groups: a space owned by a group the person is in with
// another is not theirs alone, one owned by a group that only they are in is.
func TestOwnersAreCountedThroughGroupsWhenLeaving(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		sp := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Group owned"}).want(t, 201, "").body["id"].(string)
		g := f.admB.mkGroup(t, "Owners", "local")
		f.groupAdd(t, f.admB, g, f.userB, admB)
		f.memB.do("POST", "/api/spaces/"+sp+"/groups", map[string]any{"groupId": g, "role": "owner"}).want(t, 201, "")
		// Another person owns it through the group: they may leave.
		plan := f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		if l := plan.body["needsHeir"].([]any); len(l) != 0 {
			t.Fatalf("the plan wants an heir: %s", plan.raw)
		}
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
		// The space stays owned: adm-b is an owner through the group.
		if countRows(t, a, `SELECT COUNT(*) FROM space_groups WHERE space_id = ? AND role = 'owner'`, sp) != 1 {
			t.Fatal("the space lost its owning group")
		}
	})
}

// A space nobody else is in goes to the organisation's recycle bin when its
// only owner leaves.
func TestASoloSpaceIsRecycledWhenItsOwnerLeaves(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sp := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Solo"}).want(t, 201, "").body["id"].(string)
		plan := f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		if l := plan.body["recycle"].([]any); len(l) != 1 || l[0].(map[string]any)["space"].(map[string]any)["id"] != sp {
			t.Fatalf("%s", plan.raw)
		}
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 204, "")
		items := f.admB.do("GET", "/api/admin/recycle", nil).want(t, 200, "").raw
		if !strings.Contains(items, sp) {
			t.Fatalf("the space is not in B's recycle bin: %s", items)
		}
	})
}

// An administrator removes a member with the same plan and the same steps; the
// account is not touched and the person's other organisation stays.
func TestAnAdministratorRemovesAMemberWithThePlan(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sp := f.dualB.do("POST", "/api/spaces", map[string]any{"name": "Dual's in B"}).want(t, 201, "").body["id"].(string)
		f.dualB.do("POST", "/api/spaces/"+sp+"/groups", map[string]any{"groupId": f.groupB, "role": "viewer"}).want(t, 201, "")
		url := "/api/admin/tenants/" + f.tenB + "/members/" + f.userDual
		f.admB.do("DELETE", url, nil).want(t, 409, "heir_required")
		plan := f.admB.do("GET", url+"/removal", nil).want(t, 200, "")
		if l := plan.body["needsHeir"].([]any); len(l) != 1 {
			t.Fatalf("%s", plan.raw)
		}
		f.admB.do("DELETE", url, map[string]any{"heir": mustUserID(t, a, "adm-b")}).want(t, 204, "")
		f.dual.do("GET", "/api/account", nil).want(t, 200, "")
		if countRows(t, a, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ?`, f.userDual) != 1 {
			t.Fatal("not left with the one membership of A")
		}
		// An administrator of A cannot do it to B's.
		f.admA.do("GET", url+"/removal", nil).want(t, 404, "not_found")
		f.admA.do("DELETE", url, nil).want(t, 404, "not_found")
	})
}

// Nothing is handed on without the person leaving (or the administrator
// removing them) choosing: a sole owner whose space has an editor is still 409
// heir_required with no heir named; the plan suggests the earliest active
// editor, and a suspended member is never taken as the heir.
func TestLeavingHandsNothingOnUnchosen(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		sp := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Shared"}).want(t, 201, "").body["id"].(string)
		f.memB.do("POST", "/api/spaces/"+sp+"/members", map[string]any{"username": "dual", "role": "editor"}).want(t, 201, "")
		f.memB.do("POST", "/api/spaces/"+sp+"/members", map[string]any{"username": "adm-b", "role": "editor"}).want(t, 201, "")
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userDual, map[string]any{"state": "suspended"}).want(t, 200, "")

		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, nil).want(t, 409, "heir_required")
		plan := f.memB.do("GET", "/api/account/tenants/"+f.tenB+"/leave", nil).want(t, 200, "")
		l := plan.body["needsHeir"].([]any)
		if len(l) != 1 || len(plan.body["transfer"].([]any)) != 0 {
			t.Fatalf("%s", plan.raw)
		}
		if s, _ := l[0].(map[string]any)["suggested"].(map[string]any); s == nil || s["id"] != admB || s["username"] != "adm-b" {
			t.Fatalf("the suggestion: %s", plan.raw)
		}
		// The suspended editor, named, is refused; the one chosen takes it.
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{"transfers": map[string]string{sp: f.userDual}}).want(t, 409, "heir_required")
		f.memB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{"transfers": map[string]string{sp: admB}}).want(t, 204, "")
		if countRows(t, a, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND user_id = ? AND role = 'owner'`, sp, admB) != 1 {
			t.Fatal("the heir does not own it")
		}
	})
}
