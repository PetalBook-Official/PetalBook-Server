package store_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Where a person acts when nothing says which is the answer of the session's subject, custom roles included: a
// viewer of A who is a member of B lands in B, unless a custom role gives them the right to create spaces in A.
func TestThePrimaryTenantIsTheSessionSubjectsActingTenant(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st)
		now := time.Now()
		q := st.Q()
		if err := store.InsertUser(ctx, q, store.User{ID: "V", Username: "v", Name: "V", Role: "member", Created: now}); err != nil {
			t.Fatal(err)
		}
		for _, m := range []store.NewMembership{{Tenant: tenA, User: "V", Role: "viewer"}, {Tenant: tenB, User: "V", Role: "member"}} {
			m.Via, m.Now = store.ViaAdmin, now
			if _, err := store.AddMembership(ctx, q, m); err != nil {
				t.Fatal(err)
			}
		}
		check := func(want string) {
			t.Helper()
			got, err := st.PrimaryTenant(ctx, "V", authz.TenantSpacesCreate)
			if err != nil {
				t.Fatal(err)
			}
			u, err := store.GetUser(ctx, q, store.AllTenants(), "V")
			if err != nil {
				t.Fatal(err)
			}
			sub, err := st.SubjectOf(ctx, *u)
			if err != nil {
				t.Fatal(err)
			}
			if session := sub.ActingTenant(store.DefaultTenantID, authz.TenantSpacesCreate); got != want || session != want {
				t.Fatalf("primary %q, the session's subject %q, want %q", got, session, want)
			}
		}
		check(tenB)
		if err := st.InsertRole(ctx, q, store.Role{ID: "R1", TenantID: tenA, Scope: store.RoleScopeTenant, Name: "creator", Keys: []string{"tenant.spaces.create"}, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRoleGrant(ctx, q, store.RoleGrant{RoleID: "R1", SubjectKind: store.GrantToUser, SubjectID: "V", TenantID: tenA, Created: now}); err != nil {
			t.Fatal(err)
		}
		check(tenA)
	})
}
