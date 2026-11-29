package auth

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Administrators named by the groups of an organisation's identity provider
// (3.6 d6, docs/api.md "Groups from sign-in"). A tenant's own provider may list
// groups (groups.adminGroups) whose people are the tenant's administrators:
// at every sign-in through it the person is made one while the identity
// provider says they are in one of the groups, and made a member again when
// they are not, if the provider is who gave them the role (users.role_source).
// An administrator made by a person is never taken back by a sign-in.
//
// Never the site's: only a tenant's own provider does it (a site provider
// has no list), only while the tenant has features.idpAdmins, and never to a
// site administrator (mayUse refuses one at a tenant's provider before this).

// idpAdminsOn says whether the tenant has features.idpAdmins; a read that
// fails is off: no one is made an administrator on a guess.
func (s *Service) idpAdminsOn(ctx context.Context, tenant string) bool {
	st := s.settings.Load()
	if st == nil {
		return false
	}
	on, err := st.Feature(ctx, tenant, settings.FeatureIdPAdmins)
	return on && err == nil
}

// syncAdminRole brings the person's administrator role up to date after a
// sign-in through rt. It never refuses the sign-in: a failure is returned to
// be logged and the person keeps what they had. user is updated when the role
// changes.
func (s *Service) syncAdminRole(ctx context.Context, rt *providerRT, user *store.User, ip string, gc groupClaim) error {
	if rt.row.Owner == store.ProviderSite || user.TenantID != rt.row.Owner || user.IsSiteAdmin() {
		return nil
	}
	cfg := rt.cfg.Groups
	mapped := cfg != nil && len(cfg.AdminGroups) > 0 && s.idpAdminsOn(ctx, rt.row.Owner)
	in := false
	if mapped {
		if !gc.present {
			// As for the groups themselves: with the claim missing, keep what
			// the person has unless the provider says to clear.
			if orKeep(cfg.Missing) == missingKeep {
				return nil
			}
		} else {
			in = slices.ContainsFunc(gc.values, func(v string) bool { return slices.Contains(cfg.AdminGroups, v) })
		}
	}
	switch {
	case in && !user.IsAdmin():
		return s.changeRoleFromIdP(ctx, rt, user, ip, "admin")
	case !in && user.IsAdmin():
		// Only a role the provider gave is taken back: the check is made on the
		// row under the lock, below.
		return s.changeRoleFromIdP(ctx, rt, user, ip, "member")
	}
	return nil
}

// changeRoleFromIdP makes user an administrator (to "admin") or takes the role
// back (to "member"), audited. A promotion changes nothing for an account
// that was changed meanwhile; a demotion touches only a role the provider gave,
// and keeps its tenant's last administrator with a password while the tenant
// requires single sign-on (last_local_admin: the row says skipped).
func (s *Service) changeRoleFromIdP(ctx context.Context, rt *providerRT, user *store.User, ip, to string) error {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	from := user.Role
	skipped := ""
	changed := false
	err := s.st.Tx(ctx, func(q store.Q) error {
		skipped, changed = "", false
		u, err := store.GetUser(ctx, q, store.InTenant(rt.row.Owner), user.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // deleted, or moved, meanwhile
		}
		if err != nil {
			return err
		}
		from = u.Role
		if u.IsSiteAdmin() || u.Disabled || u.IsAdmin() == (to == "admin") {
			return nil
		}
		if to != "admin" {
			src, err := store.RoleSource(ctx, q, u.ID)
			if err != nil {
				return err
			}
			if src != store.RoleSourceIdP {
				return nil // made an administrator by a person: never taken back here
			}
			if last, err := s.LastLocalAdmin(ctx, q, *u); err != nil {
				return err
			} else if last {
				skipped = "last_local_admin"
				return nil
			}
		}
		if err := store.SetRoleFromIdP(ctx, q, u.ID, u.Role, to); errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return err
	}
	if !changed && skipped == "" {
		return nil
	}
	detail := map[string]any{"provider": rt.row.Slug, "from": from, "to": to}
	if skipped != "" {
		detail["skipped"] = skipped
	}
	s.Audit(AuditEvent{Kind: "role_from_idp", User: user.ID, Username: user.Username, IP: ip, Tenant: user.TenantID, Detail: detail})
	if changed {
		user.Role = to
		s.evictUser(user.ID, "")
		// What the person holds in their spaces follows their role.
		s.cfg.Spaces.MembershipChanged(user.ID)
	}
	return nil
}
