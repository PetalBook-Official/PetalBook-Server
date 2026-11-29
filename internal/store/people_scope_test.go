package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The people a scope sees are its members (3.7): an account has no tenant of its
// own, the personal home (the default tenant) holds everyone, and an
// organisation holds the people with a membership there, a suspended one included.
func TestAScopeSeesThePeopleOfItsMemberships(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		twoTenants(t, st) // Ua in A, Ub in B, both of the personal home
		q := st.Q()
		inA, inB, home, all := store.InTenant(tenA), store.InTenant(tenB), store.InTenant(store.DefaultTenantID), store.AllTenants()
		ids := func(sc store.Scope) string {
			l, err := store.ListUsers(ctx, q, sc)
			if err != nil {
				t.Fatal(err)
			}
			s := ""
			for _, u := range l {
				s += u.ID
			}
			return s
		}
		// The personal home reaches the accounts of no organisation: those of an organisation are seen through it.
		if ids(inA) != "Ua" || ids(inB) != "Ub" || ids(home) != "" || ids(all) != "UaUb" || ids(store.Scope{}) != "" {
			t.Fatalf("%q %q %q %q", ids(inA), ids(inB), ids(home), ids(all))
		}
		// A person of both is in both lists, by one account.
		if _, err := store.AddMembership(ctx, q, store.NewMembership{Tenant: tenB, User: "Ua", Role: "member", Via: store.ViaAdmin, Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if ids(inA) != "Ua" || ids(inB) != "UaUb" {
			t.Fatalf("%q %q", ids(inA), ids(inB))
		}
		if n, _ := store.CountUsers(ctx, q, inB); n != 2 {
			t.Fatalf("%d", n)
		}
		if n, _ := store.CountUsers(ctx, q, inA); n != 1 {
			t.Fatalf("%d", n)
		}
		found, err := store.SearchUsers(ctx, q, st.Dialect(), inA, "user", false, 10)
		if err != nil || len(found) != 1 || found[0].ID != "Ua" {
			t.Fatalf("%v %v", found, err)
		}
		if rows, _, err := store.ListUserRows(ctx, q, inB, store.UserFilter{}); err != nil || len(rows) != 2 {
			t.Fatalf("%v %v", rows, err)
		}
		if _, err := store.GetUser(ctx, q, inA, "Ub"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a person only of B is not found in A: %v", err)
		}
		// A suspended member is still the organisation's person, whom its administrators see to lift it.
		if err := store.SetMembershipState(ctx, q, tenB, "Ub", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if ids(inB) != "UaUb" {
			t.Fatalf("%q", ids(inB))
		}
		// The members list says each one's state and role, not an empty role for the suspended.
		rows, _, err := store.ListTenantMemberRows(ctx, q, tenB, store.MemberQuery{})
		if err != nil || len(rows) != 2 {
			t.Fatalf("%v %v", rows, err)
		}
		for _, r := range rows {
			if r.UserID == "Ub" && (r.State != store.MemberSuspended || r.Role != "member" || r.Name == "") {
				t.Fatalf("%+v", r)
			}
		}
		// The personal home has no memberships to lose.
		if err := store.RemoveMembership(ctx, q, store.DefaultTenantID, "Ua"); !errors.Is(err, store.ErrDefaultTenantMembership) {
			t.Fatalf("%v", err)
		}
		// Removing one takes the person out of the list and nothing else.
		if err := store.RemoveMembership(ctx, q, tenB, "Ua"); err != nil {
			t.Fatal(err)
		}
		if ids(inB) != "Ub" || ids(inA) != "Ua" {
			t.Fatalf("%q %q", ids(inB), ids(inA))
		}
		if _, err := store.GetUser(ctx, q, all, "Ua"); err != nil {
			t.Fatalf("the account stays: %v", err)
		}
	})
}
