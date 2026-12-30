package api_test

import (
	"fmt"
	"testing"

	"petalbook.app/server/internal/store"
)

// A session for one organization has the notices of that organization, and those of no other place: listed, counted
// and marked.
func TestASessionOfOneOrganizationHasOnlyItsNotices(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("features.tenancy", true).want(t, 200, "")
		c := a.addUser("edith", pw, "member")
		id := mustUserID(t, a, "edith")
		acme, _ := auditTenant(t, a, root, "acme")
		beta, _ := auditTenant(t, a, root, "beta")
		for _, tenant := range []string{acme, beta} {
			if _, err := store.AddMembership(ctxBG, a.st.Q(), store.NewMembership{Tenant: tenant, User: id, Role: "member", Via: store.ViaAdmin, Now: a.clock.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		a.auth.Forget(id)
		tell := func(tenant string, n int) (ids []string) {
			for range n {
				made, err := store.InsertNotification(ctxBG, a.st.Q(), store.Notification{UserID: id, Tenant: tenant, Kind: store.NotifyPasswordSet, Payload: `{"by":"` + tenant + `"}`, Created: a.clock.Now()})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, made)
			}
			return ids
		}
		// What making the account told them is not looked at here.
		if _, err := a.st.Q().Exec(ctxBG, `DELETE FROM notifications WHERE user_id = ?`, id); err != nil {
			t.Fatal(err)
		}
		home, own := tell(store.DefaultTenantID, 3), tell(acme, 2)
		tell(beta, 1)

		// The whole account's session has its own beside those of the organization it acts in.
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": store.DefaultTenantID}).want(t, 200, "")
		if items, _, unread := noteItems(t, c, ""); len(items) != 3 || unread != 3 {
			t.Fatalf("at home: %d listed, %d unread", len(items), unread)
		}
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": acme}).want(t, 200, "")
		if items, _, unread := noteItems(t, c, ""); len(items) != 5 || unread != 5 || unreadOf(t, c) != 5 {
			t.Fatalf("in the organization: %d listed, %d unread", len(items), unread)
		}

		only := a.newClient("")
		only.do("POST", "/api/login", good("edith")).want(t, 200, "")
		if _, err := store.ChangeSessionProofs(ctxBG, a.st.Q(), sessionID(a, only), func(p map[string]store.Proof) {
			sign := p[store.DefaultTenantID]
			sign.Only = acme
			p[store.DefaultTenantID] = sign
		}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(id)
		for _, query := range []string{"", "?unread=1", "?kind=" + store.NotifyPasswordSet, "?limit=100"} {
			items, next, unread := noteItems(t, only, query)
			if len(items) != 2 || next != "" || unread != 2 {
				t.Errorf("%q: %d listed, next %q, %d unread", query, len(items), next, unread)
			}
			for _, it := range items {
				if by := it["payload"].(map[string]any)["by"]; by != acme {
					t.Errorf("%q: one of %v", query, by)
				}
			}
		}
		if n := unreadOf(t, only); n != 2 {
			t.Errorf("%d unread", n)
		}
		for _, h := range []string{store.DefaultTenantID, beta} {
			if r := only.do("GET", "/api/notifications", nil, tenantHeader, h); r.code == 200 {
				t.Errorf("acting in %s: %s", h, r.raw)
			}
		}

		// Marking names ids: those of another place change nothing.
		r := only.do("POST", "/api/notifications/read", map[string]any{"ids": append(append([]string{}, home...), own[0])}).want(t, 200, "")
		if fmt.Sprint(r.body["unread"]) != "1" || unreadOf(t, only) != 1 {
			t.Errorf("after marking: %s", r.raw)
		}
		if n := unreadOf(t, c); n != 4 {
			t.Errorf("the whole account has %d unread, want 4", n)
		}
	})
}
