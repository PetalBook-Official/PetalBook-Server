package api_test

import (
	"strings"
	"testing"
)

// The pickers (the people search of a space's dialog, of a group's, of the sharing form) leave out people whose
// membership is suspended; the members list itself still shows them, with their state.
func TestPickersLeaveOutSuspendedMembers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		memA := mustUserID(t, a, "mem-a")
		found := func(c *client, path string) bool {
			return strings.Contains(c.do("GET", path, nil).want(t, 200, "").raw, `"mem-a"`)
		}
		if !found(f.admA, "/api/people?q=mem-a") {
			t.Fatal("an active member is not found")
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenA+"/members/"+memA, map[string]any{"state": "suspended"}).want(t, 200, "")
		if found(f.admA, "/api/people?q=mem-a") {
			t.Fatal("a suspended member is offered by the picker")
		}
		if !strings.Contains(f.admA.do("GET", "/api/admin/tenants/"+f.tenA+"/members?state=suspended", nil).want(t, 200, "").raw, `"mem-a"`) {
			t.Fatal("the members list lost the suspended member")
		}
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenA+"/members/"+memA, map[string]any{"state": "active"}).want(t, 200, "")
		if !found(f.admA, "/api/people?q=mem-a") {
			t.Fatal("lifting the suspension did not bring them back")
		}
	})
}
