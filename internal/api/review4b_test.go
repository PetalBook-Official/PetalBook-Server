package api_test

import (
	"strings"
	"testing"
)

// The personal home admits only the accounts of no organisation (and the site's administrators), as an account's
// tenant did before 3.7: a space of the home is not shared with a person of an organisation, whether by one add
// or by a batch, and a dry run names nobody of an organisation.
func TestTheHomeDoesNotAdmitPeopleOfOrganisations(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		hp := a.addUser("hp", pw, "member")
		a.addUser("hq", pw, "member")
		sid := hp.do("POST", "/api/spaces", map[string]any{"name": "Home team"}).want(t, 201, "").body["id"].(string)
		// A person of A only is not a person of the home.
		hp.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "mem-a", "role": "editor"}).want(t, 404, "")
		r := hp.do("POST", "/api/spaces/"+sid+"/members/batch", map[string]any{"dryRun": true, "rows": batchRows("hq", "mem-a", "mem-b")}).want(t, 200, "")
		if got := statuses(r); got != "ok,not_found,not_found" {
			t.Fatal(got, r.raw)
		}
		for _, id := range []string{f.userA, f.userB} {
			if strings.Contains(r.raw, id) {
				t.Fatalf("the dry run names %s: %s", id, r.raw)
			}
		}
		hp.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "hq", "role": "editor"}).want(t, 201, "")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM space_members m WHERE m.space_id = ? AND m.user_id IN (SELECT user_id FROM tenant_members WHERE tenant_id <> '0000000000')`, sid); n != 0 {
			t.Fatalf("%d people of an organisation joined a space of the home", n)
		}
	})
}
