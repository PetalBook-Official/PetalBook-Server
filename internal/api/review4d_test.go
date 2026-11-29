package api_test

import "testing"

// Every account lives in the personal home, so the home's quota.people counts the accounts an organisation makes
// too: an administrator of an organisation cannot take the home past its cap.
func TestAnAccountAnOrganisationMakesCountsAgainstTheHomesCap(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		var people int64
		if err := a.st.Q().QueryRow(t.Context(), `SELECT people FROM usage WHERE kind = 'tenant' AND id = '0000000000'`).Scan(&people); err != nil {
			t.Fatal(err)
		}
		f.root.do("PUT", "/api/admin/tenants/0000000000/settings/quota.people", map[string]any{"value": people}).want(t, 200, "")
		f.admB.do("POST", "/api/admin/users", map[string]any{"username": "b-extra", "email": "b-extra@elsewhere.test"}).want(t, 409, "people_limit")
		f.root.do("PUT", "/api/admin/tenants/0000000000/settings/quota.people", map[string]any{"value": people + 5}).want(t, 200, "")
		f.admB.do("POST", "/api/admin/users", map[string]any{"username": "b-extra", "email": "b-extra@elsewhere.test"}).want(t, 201, "")
	})
}
