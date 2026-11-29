package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
)

// Accounts made in a tenant are given a membership that says how they came in
// (every account is also checked at the end of each accounts-mode test: see
// assertMembershipsMatchAccounts). The personal home has none.
func TestAccountsMadeInATenantHoldAMembershipWithTheirWay(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		f.admB.do("POST", "/api/admin/users", map[string]any{"username": "made-b", "name": "Made", "role": "viewer"}).want(t, 201, "")
		for _, c := range []struct{ user, role, via string }{
			{"adm-b", "admin", store.ViaInvite},
			{"mem-b", "member", store.ViaInvite},
			{"made-b", "viewer", store.ViaAdmin},
		} {
			m, err := store.GetMembership(ctx, a.st.Q(), f.tenB, mustUserID(t, a, c.user))
			if err != nil || m.Role != c.role || m.Via != c.via || m.State != store.MemberActive || m.Emergency {
				t.Errorf("%s: %+v %v", c.user, m, err)
			}
		}
		// The people of the default tenant have no rows for the roles they have without
		// one (a member, a site administrator): only the administrator of the
		// default tenant the fixture makes has one.
		var n int
		if err := a.st.Q().QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND role <> 'admin'`, store.DefaultTenantID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d memberships in the personal home that it implies: %v", n, err)
		}
	})
}
