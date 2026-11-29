package api_test

import "testing"

// The site's own settings govern personal accounts only, and each organisation is bounded by its own quota.people
// rule (owner's ruling of 2026-11-27): the personal home's cap counts and checks only the accounts of no active
// organisation membership, and an account an organisation makes neither counts against it nor is checked by it.
func TestTheHomesPeopleCapCountsOnlyPersonalAccounts(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		var all, personal int64
		if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`).Scan(&all); err != nil {
			t.Fatal(err)
		}
		if err := a.st.Q().QueryRow(t.Context(), `SELECT COUNT(*) FROM users u WHERE deleted_at IS NULL AND NOT EXISTS
			(SELECT 1 FROM tenant_members m WHERE m.user_id = u.id AND m.tenant_id <> '0000000000' AND m.state = 'active')`).Scan(&personal); err != nil {
			t.Fatal(err)
		}
		if personal >= all {
			t.Fatalf("the fixture has no account of an organisation: %d of %d", personal, all)
		}
		home := func(n int64) {
			f.root.do("PUT", "/api/admin/tenants/0000000000/settings/quota.people", map[string]any{"value": n}).want(t, 200, "")
		}
		// The home's cap is the number of its own accounts: the organisations' accounts are not counted, so more
		// accounts than that exist and an organisation still makes its own, under its own cap.
		home(personal)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/quota.people", map[string]any{"value": all + 20}).want(t, 200, "")
		f.admB.do("POST", "/api/admin/users", map[string]any{"username": "b-extra", "email": "b-extra@elsewhere.test"}).want(t, 201, "")
		f.admB.do("POST", "/api/admin/users", map[string]any{"username": "b-extra2", "email": "b-extra2@elsewhere.test"}).want(t, 201, "")
		// A personal account is checked against the home's cap, which it has reached.
		f.root.do("POST", "/api/admin/users", map[string]any{"username": "p-extra", "email": "p-extra@elsewhere.test"}).want(t, 409, "people_limit")
		home(personal + 1)
		f.root.do("POST", "/api/admin/users", map[string]any{"username": "p-extra", "email": "p-extra@elsewhere.test"}).want(t, 201, "")
		f.root.do("POST", "/api/admin/users", map[string]any{"username": "p-extra2", "email": "p-extra2@elsewhere.test"}).want(t, 409, "people_limit")
	})
}
