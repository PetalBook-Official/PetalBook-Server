package api_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// The session's subject is made from the person's memberships (3.7): a role
// per organisation, a standing that a suspension ends, and a ceiling on their
// spaces per membership.

func TestAPersonHoldsOneRoleInEachOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		_, sub, err := a.auth.CachedAccess(ctx, f.userDual)
		if err != nil {
			t.Fatal(err)
		}
		// Administrator of A, member of B.
		if !sub.Can(authz.TenantUsersManage, f.tenA) || !sub.Active(f.tenA) {
			t.Fatalf("an administrator of A holds A's keys: %+v", sub.Members)
		}
		if sub.Can(authz.TenantUsersManage, f.tenB) || sub.Can(authz.TenantUsersRead, f.tenB) {
			t.Fatal("being an administrator of A gives nothing in B")
		}
		if !sub.Can(authz.TenantSpacesCreate, f.tenB) || !sub.Active(f.tenB) || sub.Members[f.tenB].Role != "member" {
			t.Fatalf("a member of B holds a member's keys there: %+v", sub.Members)
		}
		// B's administrator holds nothing in A.
		_, bsub, err := a.auth.CachedAccess(ctx, mustUserID(t, a, "adm-b"))
		if err != nil {
			t.Fatal(err)
		}
		if !bsub.Can(authz.TenantUsersManage, f.tenB) || bsub.Can(authz.TenantUsersRead, f.tenA) || bsub.Active(f.tenA) {
			t.Fatalf("B's administrator is B's only: %+v", bsub.Members)
		}
		// The routes judge by the role of the tenant they act in: in A the person
		// administers (lists A's people), and the answer holds nothing of B.
		r := f.dual.do("GET", "/api/users", nil).want(t, 200, "")
		for _, id := range f.bIDs() {
			if id != "" && containsStr(r.raw, id) {
				t.Errorf("A's list of people names %q of B: %s", id, r.raw)
			}
		}
		// A's administrator cannot enter B by saying so.
		rb := f.dual.do("GET", "/api/users?tenant="+f.tenB, nil)
		rf := f.dual.do("GET", "/api/users?tenant="+fakeID, nil)
		if shape(rb) != shape(rf) {
			t.Errorf("?tenant=B answers %s, a made-up one %s", shape(rb), shape(rf))
		}
	})
}

func TestTheCeilingOfASpaceIsThatOfTheMembershipOfItsTenant(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		// B's administrator shares B's space with the person, who is a member of
		// B: an editor there. A viewer of B reads only, and is a viewer in B alone.
		f.admB.do("POST", "/api/spaces/"+f.spaceB+"/members", map[string]any{"username": "dual", "role": "editor"}).want(t, 201, "")
		role := func(space string) string {
			// The lists follow the current organisation: B's, and the personal home's.
			for _, tenant := range []string{f.tenB, store.DefaultTenantID} {
				r := f.dual.do("GET", "/api/spaces", nil, tenantHeader, tenant)
				if r.code == 404 {
					continue // an organisation they are suspended in is not one they act in
				}
				for _, x := range r.want(t, 200, "").body["spaces"].([]any) {
					if m := x.(map[string]any); m["id"] == space {
						return m["role"].(string)
					}
				}
			}
			return ""
		}
		if got := role(f.spaceB); got != "editor" {
			t.Fatalf("a member of B edits in B: %q", got)
		}
		ctx := context.Background()
		if err := a.auth.SetMemberRole(ctx, f.tenB, f.userDual, "viewer"); err != nil {
			t.Fatal(err)
		}
		if got := role(f.spaceB); got != "viewer" {
			t.Fatalf("a viewer of B reads in B: %q", got)
		}
		// Their own space, in A, is not capped by what they are in B, and they
		// still administer A.
		own := f.dual.personalSpace()
		if got := role(own); got != "owner" {
			t.Fatalf("their own space: %q", got)
		}
		f.dual.do("GET", "/api/users", nil).want(t, 200, "")
		// A suspension in B shuts them out of B's spaces and leaves A alone.
		if err := a.auth.SetMemberState(ctx, f.tenB, f.userDual, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if got := role(f.spaceB); got != "" {
			t.Fatalf("a suspended member is outside B's spaces: %q", got)
		}
		f.dual.do("GET", "/api/spaces/"+f.spaceB+"/pages", nil).want(t, 404, "not_found")
		if got := role(own); got != "owner" {
			t.Fatalf("their own space: %q", got)
		}
	})
}

// A custom role is held in the tenant it is granted in; a suspended
// membership is not a standing there, so the key it gives is refused (the
// verify step of allow).
func TestAKeyOfACustomRoleNeedsAnActiveMembership(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		grantRole(t, a, "RV", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, "tenant.users.read")
		f.memB.do("GET", "/api/users", nil).want(t, 200, "")
		if err := a.auth.SetMemberState(ctx, f.tenB, f.userB, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		f.memB.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		if err := a.auth.SetMemberState(ctx, f.tenB, f.userB, store.MemberActive); err != nil {
			t.Fatal(err)
		}
		f.memB.do("GET", "/api/users", nil).want(t, 200, "")
	})
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// suspend ends a person's standing in a tenant the way a caller of 3.7 does.
func suspend(t *testing.T, a *acc, tenant, user string) {
	t.Helper()
	if err := a.auth.SetMemberState(context.Background(), tenant, user, store.MemberSuspended); err != nil {
		t.Fatal(err)
	}
}

// A custom role granted in a tenant the person is suspended in holds nothing,
// not in their own scope and not in the tenant's scope they enter by header
// (the narrowed subject never makes a standing up).
func TestASuspendedMemberHoldsNoCustomRoleInTheTenantsScope(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		grantRole(t, a, "RS", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userDual, "tenant.users.read", "tenant.settings.read", "tenant.signin.manage")
		scope := []string{"PetalBook-Scope", "tenant:" + f.tenB}
		f.dual.do("GET", "/api/users", nil, scope...).want(t, 200, "")
		suspend(t, a, f.tenB, f.userDual)
		// Refused, and told as a tenant that is not theirs: no standing, no say.
		if r := f.dual.do("GET", "/api/users", nil, scope...); r.code != 403 && r.code != 404 {
			t.Fatalf("a suspended member enters B's scope: %d %s", r.code, r.raw)
		}
		// A handler that asks the subject itself is refused too.
		r := f.dual.do("GET", "/api/admin/tenants/"+f.tenB+"/providers", nil)
		if r.code != 403 && r.code != 404 {
			t.Fatalf("a suspended member manages B's sign-in: %d %s", r.code, r.raw)
		}
	})
}

// A suspended administrator of a tenant has no role there and no say in its
// spaces: the account reads no role, and the space's settings are out of reach.
func TestASuspendedAdministratorHasNoRoleAndNoSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		suspend(t, a, f.tenB, admB)
		if m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, admB); err != nil || m.State != store.MemberSuspended {
			t.Fatalf("the membership is suspended: %+v %v", m, err)
		}
		r := f.admB.do("GET", "/api/settings?space="+f.spaceB, nil)
		if r.code != 403 && r.code != 404 {
			t.Fatalf("settings of B's space: %d %s", r.code, r.raw)
		}
		f.admB.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		// And the store's standing in the space is gone, so nothing syncs for them.
		if _, _, err := store.MemberStanding(context.Background(), a.st.Q(), f.spaceB, admB); err == nil {
			t.Fatal("a suspended owner still stands in the space")
		}
	})
}

// Every route that names a tenant in its path and asks a tenant key is refused
// to a person who holds that key through a custom role in a tenant they are
// suspended in, whether the route asks the decision of allow or reads the
// subject itself (the handlers that look at the {tenant} of their path).
func TestASuspendedMemberIsRefusedEveryTenantRouteOfThatTenant(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		var keys []string
		for _, rt := range api.Routes() {
			if k, ok := authz.Lookup(rt.Key); ok && !k.Grantable() {
				continue // held by the built-in administrator only: no custom role may list it
			}
			if rt.Admin && strings.Contains(rt.Pattern, "{tenant}") && !rt.SiteAdmin && !slices.Contains(keys, rt.Key) {
				keys = append(keys, rt.Key)
			}
		}
		grantRole(t, a, "RALL", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userDual, keys...)
		call := func(rt api.RouteInfo) result {
			path := strings.NewReplacer("{tenant}", f.tenB, "{id}", fakeID, "{key}", "legal.termsUrl", "{slug}", "x", "{user}", fakeID, "{space}", fakeID, "{group}", fakeID).Replace(rt.Pattern)
			return f.dual.do(rt.Method, path, map[string]any{})
		}
		var open int
		for _, rt := range api.Routes() {
			if rt.Admin && strings.Contains(rt.Pattern, "{tenant}") && !rt.SiteAdmin {
				if r := call(rt); r.code != 403 && r.code != 404 && r.code != 401 {
					open++
				}
			}
		}
		if open == 0 {
			t.Fatal("the custom role opens no route of B: the test proves nothing")
		}
		suspend(t, a, f.tenB, f.userDual)
		for _, rt := range api.Routes() {
			if rt.Admin && strings.Contains(rt.Pattern, "{tenant}") {
				if r := call(rt); r.code != 403 && r.code != 404 {
					t.Errorf("%s %s as a suspended member of B: %d %s", rt.Method, rt.Pattern, r.code, r.raw)
				}
			}
		}
	})
}
