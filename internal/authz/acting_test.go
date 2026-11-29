package authz_test

import (
	"testing"

	"petalbook.app/server/internal/authz"
)

// One function says where a person acts when nothing says which (the session's default tenant, a new space, a
// new OAuth grant, the GitHub installations, MCP): never an organisation where they are suspended, and, for a
// new space, never one where they cannot create one (a viewer).
func TestTheActingTenantIsOneFunction(t *testing.T) {
	t.Parallel()
	const home = "0000000000"
	sub := func(ms ...authz.Membership) authz.Subject { return authz.SubjectOf(false, ms) }
	m := func(tenant, role, state string) authz.Membership {
		return authz.Membership{Tenant: tenant, Role: role, State: state}
	}
	for _, c := range []struct {
		name string
		s    authz.Subject
		need []authz.Key
		want string
	}{
		{"no organisation", sub(), nil, home},
		{"the one organisation", sub(m("B", "member", authz.MemberActive)), nil, "B"},
		{"the smallest of two", sub(m("C", "member", authz.MemberActive), m("B", "member", authz.MemberActive)), nil, "B"},
		{"the one they administer", sub(m("B", "member", authz.MemberActive), m("C", "admin", authz.MemberActive)), nil, "C"},
		{"never a suspended one", sub(m("B", "member", authz.MemberSuspended), m("C", "member", authz.MemberActive)), nil, "C"},
		{"only a suspended one", sub(m("B", "member", authz.MemberSuspended)), nil, home},
		{"a viewer cannot create a space", sub(m("B", "viewer", authz.MemberActive)), []authz.Key{authz.TenantSpacesCreate}, home},
		{"the one they can create in", sub(m("B", "viewer", authz.MemberActive), m("C", "member", authz.MemberActive)), []authz.Key{authz.TenantSpacesCreate}, "C"},
		{"a viewer still acts there otherwise", sub(m("B", "viewer", authz.MemberActive)), nil, "B"},
		{"a site administrator", authz.SubjectOf(true, []authz.Membership{m("B", "member", authz.MemberActive)}), nil, home},
	} {
		if got := c.s.ActingTenant(home, c.need...); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
