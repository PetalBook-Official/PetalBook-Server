package api_test

import (
	"context"
	"testing"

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
		// Administrator of A (the default tenant), member of B.
		if !sub.Can(authz.TenantUsersManage, store.DefaultTenantID) || !sub.Active(store.DefaultTenantID) {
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
		if !bsub.Can(authz.TenantUsersManage, f.tenB) || bsub.Can(authz.TenantUsersRead, store.DefaultTenantID) || bsub.Active(store.DefaultTenantID) {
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
			for _, x := range f.dual.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if m := x.(map[string]any); m["id"] == space {
					return m["role"].(string)
				}
			}
			return ""
		}
		if got := role(f.spaceB); got != "editor" {
			t.Fatalf("a member of B edits in B: %q", got)
		}
		ctx := context.Background()
		if err := store.SetMembershipRole(ctx, a.st.Q(), f.tenB, f.userDual, "viewer", ""); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.userDual)
		a.dropMembershipCache(t, "dual")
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
		if err := store.SetMembershipState(ctx, a.st.Q(), f.tenB, f.userDual, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.userDual)
		a.dropMembershipCache(t, "dual")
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
		if err := store.SetMembershipState(ctx, a.st.Q(), f.tenB, f.userB, store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.userB)
		f.memB.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		if err := store.SetMembershipState(ctx, a.st.Q(), f.tenB, f.userB, store.MemberActive); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.userB)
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
