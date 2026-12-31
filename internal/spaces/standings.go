package spaces

import (
	"context"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Standing is what a person holds in a space one of their grants names.
type Standing struct {
	Name, TenantID string
	// Perms is what they may do there now: nothing where they have no access.
	Perms    perm.Set
	Disabled bool
	// Member: the owner is an active member of the space's tenant and no
	// administrator of the site.
	Member bool
}

// GrantStandings is how the owners of these grants hold the spaces the grants
// name, by grant and space: a fixed number of statements, however many the
// people. It asks what the cache of a person's access asks (cache.go,
// sharing.go). Access by a space's link is not counted.
func (m *Manager) GrantStandings(ctx context.Context, grantIDs []string, owner map[string]string) (map[string]map[string]Standing, error) {
	rows, err := store.GrantStandings(ctx, m.opt.Store.Q(), grantIDs)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]Standing{}
	roles := map[string]bool{} // by tenant: custom roles count there
	type open struct{ grant, space string }
	// The memberships of an organisation that opens a space to the people in it.
	member := map[open]string{}
	for _, r := range rows {
		in := out[r.GrantID]
		if in == nil {
			in = map[string]Standing{}
			out[r.GrantID] = in
		}
		st, ok := in[r.SpaceID]
		if !ok {
			st = Standing{Name: r.Name, TenantID: r.TenantID, Disabled: r.Disabled, Member: r.State == store.MemberActive && !r.SiteAdmin}
			if r.State == store.MemberActive && r.TenantID != store.DefaultTenantID {
				member[open{r.GrantID, r.SpaceID}] = r.UserRole
			}
		}
		mine := r.PersonalOf != "" && r.PersonalOf == owner[r.GrantID]
		stands := r.State == store.MemberActive || r.TenantID == store.DefaultTenantID || r.SiteAdmin
		if r.Role != "" && (stands || mine) {
			ps := r.Perms
			if r.Custom {
				on, seen := roles[r.TenantID]
				if !seen {
					on = m.opt.Store.RolesOn(ctx, r.TenantID)
					roles[r.TenantID] = on
				}
				if !on {
					ps = 0
				}
			}
			if !mine {
				ps &= authz.SpaceCeiling(r.UserRole)
			}
			st.Perms |= ps
		}
		in[r.SpaceID] = st
	}
	for k, role := range member {
		st := out[k.grant][k.space]
		org, err := m.orgAccess(ctx, k.space, st.TenantID)
		if err != nil {
			return nil, err
		}
		st.Perms |= org & authz.SpaceCeiling(role)
		out[k.grant][k.space] = st
	}
	return out, nil
}

// orgAccess is what a shared space of a tenant gives everyone in its
// organisation now, as effective (sharing.go) has it.
func (m *Manager) orgAccess(ctx context.Context, spaceID, tenant string) (perm.Set, error) {
	e, listed, err := m.openEntry(ctx, spaceID)
	if err != nil || listed && e.tenant != tenant {
		return 0, err
	}
	rule, err := m.sharingRule(ctx, tenant)
	if err != nil {
		return 0, err
	}
	switch {
	case listed:
		return accessPerms(e.now(rule).WithoutLink()), nil
	case rule.Forced:
		return accessPerms(rule.InEffect(settings.AccessNone)), nil
	}
	return 0, nil
}

// OpenToOrg says whether a space of a tenant is open to the people of its organisation now.
func (m *Manager) OpenToOrg(ctx context.Context, spaceID, tenant string) (bool, error) {
	ps, err := m.orgAccess(ctx, spaceID, tenant)
	return ps != 0, err
}
