package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
)

// homeAdminNoSiteKey is an administrator of the personal home who holds no site key (the one case of 3.7 where an
// account is an administrator of the default tenant without being one of the server).
func homeAdminNoSiteKey(t *testing.T, a *acc, username string) *client {
	t.Helper()
	c := a.addUser(username, pw, "admin")
	id := mustUserID(t, a, username)
	if err := store.SetSiteAdmin(context.Background(), a.st.Q(), id, false); err != nil {
		t.Fatal(err)
	}
	a.auth.Forget(id)
	return c
}

// Restoring a deleted person is an act on an account: an administrator of the personal home who holds no site
// key neither lists nor restores people's recycle items (3.7).
func TestAHomeAdministratorWithoutASiteKeyDoesNotRestorePeople(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		hadm := homeAdminNoSiteKey(t, a, "hadm")
		a.addUser("tang", pw, "member")
		tang := mustUserID(t, a, "tang")
		item := root.do("DELETE", "/api/users/"+tang, map[string]any{}).want(t, 200, "").body["id"].(string)
		// The site's administrator lists it.
		if l := root.do("GET", "/api/admin/recycle?kind=user", nil).want(t, 200, "").body["items"].([]any); len(l) != 1 {
			t.Fatalf("root sees %d", len(l))
		}
		// The home's administrator without the site key sees no person in the bin, filtered or not.
		for _, q := range []string{"?kind=user", ""} {
			for _, it := range hadm.do("GET", "/api/admin/recycle"+q, nil).want(t, 200, "").body["items"].([]any) {
				if it.(map[string]any)["kind"] == "user" {
					t.Fatalf("a person's item is listed to a home administrator: %v", it)
				}
			}
		}
		if r := hadm.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}); r.code != 403 && r.code != 404 {
			t.Fatalf("restore: %d %s", r.code, r.raw)
		}
		// Nor through a confirmed bulk restore.
		if r := hadm.do("POST", "/api/admin/confirm", map[string]any{"action": "restore", "items": []string{item}}); r.code != 403 && r.code != 404 {
			t.Fatalf("confirm: %d %s", r.code, r.raw)
		}
		// Still in the bin, and the site key restores it.
		root.do("POST", "/api/admin/recycle/"+item+"/restore", map[string]any{}).want(t, 200, "")
	})
}
