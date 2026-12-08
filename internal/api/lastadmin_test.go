package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The server keeps an enabled site administrator who can sign in with a
// password, the way in that needs no identity provider and no passkey of this
// host: disabling, demoting or deleting the last one is 409 last_admin, with
// or without ssoOnly. One who signs in only through single sign-on does not
// count.
func TestLastPasswordSiteAdminIsKept(t *testing.T) {
	t.Parallel()
	f := newFakeIDP(t)
	eachAccounts(t, f.opts(false), func(t *testing.T, a *acc) {
		sso := a.newClient("")
		at := f.begin(t, sso, "alice", map[string]any{"intent": "setup", "token": a.auth.SetupToken()})
		finish(t, sso, at.cb)
		boss := a.addUser("boss", pw, "admin")
		bossID := mustUserID(t, a, "boss")
		_ = boss

		sso.do("PATCH", "/api/users/"+bossID, map[string]any{"disabled": true}).want(t, 409, "last_admin")
		sso.do("PATCH", "/api/users/"+bossID, map[string]any{"role": "member"}).want(t, 409, "last_admin")
		sso.do("PATCH", "/api/users/"+bossID, map[string]any{"siteAdmin": false}).want(t, 409, "last_admin")
		plan := sso.do("GET", "/api/admin/users/"+bossID+"/deletion", nil).want(t, 200, "")
		found := false
		for _, b := range plan.body["blockers"].([]any) {
			found = found || b.(map[string]any)["reason"] == "last_admin"
		}
		if !found {
			t.Fatalf("the deletion plan does not name the last password administrator: %s", plan.raw)
		}
		sso.do("DELETE", "/api/users/"+bossID, map[string]any{}).want(t, 409, "last_admin")

		// A second administrator with a password lets the first go.
		a.addUser("carol", pw, "admin")
		sso.do("PATCH", "/api/users/"+bossID, map[string]any{"disabled": true}).want(t, 200, "")
	})
}

// The last enabled site administrator is refused with the same code.
func TestLastEnabledSiteAdminIsLastAdmin(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		other := a.addUser("other", pw, "admin")
		rootID := mustUserID(t, a, "root")
		other.do("PATCH", "/api/users/"+mustUserID(t, a, "other"), map[string]any{"role": "member"}).want(t, 200, "")
		root.do("PATCH", "/api/users/"+rootID, map[string]any{"role": "member"}).want(t, 409, "last_admin")
		root.do("PATCH", "/api/users/"+rootID, map[string]any{"disabled": true}).want(t, 409, "conflict") // oneself: not this rule
	})
}

// Disabling an organisation never touches the accounts of its members: a site
// administrator who is one keeps signing in to the server and administering it.
func TestDisablingAnOrganizationKeepsItsSiteAdminMembersIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		a.addUser("other", pw, "admin")
		otherID := mustUserID(t, a, "other")
		root.putSetting("features.tenancy", true).want(t, 200, "")
		tid, _ := auditTenant(t, a, root, "acme")
		if _, err := store.AddMembership(ctxBG, a.st.Q(), store.NewMembership{Tenant: tid, User: otherID, Role: "admin", Via: "invite", Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		root.do("PATCH", "/api/admin/tenants/"+tid, map[string]any{"disabled": true}).want(t, 200, "")
		fresh := a.newClient("203.0.113.9")
		fresh.do("POST", "/api/login", good("other")).want(t, 200, "")
		fresh.do("GET", "/api/admin/tenants", nil).want(t, 200, "")
	})
}
