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
// provider says they are in one of the groups, and given back the role they
// held before when they are not. The role records who gave it and what it
// replaced (users.role_source, store.IdPRoleSource): only a sign-in through
// that same provider takes it back, and only on a definite answer. An
// administrator made by a person is never taken back by a sign-in.
//
// Never the site's: only a tenant's own provider does it (a site provider
// has no list), only while the tenant has features.idpAdmins, and never to a
// site administrator (mayUse refuses one at a tenant's provider before this).

// idpAdminsState says whether the tenant has features.idpAdmins, and whether
// that is known: a read that fails is unknown, and nothing is changed on it
// (no one is made an administrator on a guess, and none loses the role on one).
func (s *Service) idpAdminsState(ctx context.Context, tenant string) (on, known bool) {
	st := s.settings.Load()
	if st == nil {
		return false, false
	}
	on, err := st.Feature(ctx, tenant, settings.FeatureIdPAdmins)
	if err != nil {
		return false, false
	}
	return on, true
}

// idpAdminsOn is the feature as a yes or no, for what refuses to set a list
// while it is off: unknown is off.
func (s *Service) idpAdminsOn(ctx context.Context, tenant string) bool {
	on, known := s.idpAdminsState(ctx, tenant)
	return on && known
}

// syncAdminRole brings the person's administrator role up to date after a
// sign-in through rt. It never refuses the sign-in: a failure is returned to
// be logged and the person keeps what they had. user is updated when the role
// changes.
func (s *Service) syncAdminRole(ctx context.Context, rt *providerRT, user *store.User, ip string, gc groupClaim) error {
	if rt.row.Owner == store.ProviderSite || user.TenantID != rt.row.Owner || user.IsSiteAdmin() {
		return nil
	}
	on, known := s.idpAdminsState(ctx, rt.row.Owner)
	if !known {
		return nil
	}
	cfg := rt.cfg.Groups
	mapped := on && cfg != nil && len(cfg.AdminGroups) > 0
	// definite: the sign-in says whether the person is in a group (a missing
	// claim is an answer only when the provider says to clear).
	in, definite := false, false
	if mapped {
		switch {
		case gc.present:
			in, definite = slices.ContainsFunc(gc.values, func(v string) bool { return slices.Contains(cfg.AdminGroups, v) }), true
		case orKeep(cfg.Missing) == missingClear:
			definite = true
		}
	}
	switch {
	case !user.IsAdmin():
		if mapped && definite && in {
			return s.changeRoleFromIdP(ctx, rt, user, ip, true)
		}
	case user.IsAdmin():
		// Takes back a role this provider gave: when its list says the person is
		// out, or when the organisation no longer has the feature (a definite
		// answer, through the same provider). Not on a provider without a list
		// or an answer it could not read.
		if mapped && definite && !in || !on {
			return s.changeRoleFromIdP(ctx, rt, user, ip, false)
		}
	}
	return nil
}

// changeRoleFromIdP makes user an administrator (grant) or gives back the role
// they held (the provider's own grant only), audited. A promotion changes
// nothing for an account that was changed meanwhile; a demotion keeps its
// tenant's last administrator with a password while the tenant requires
// single sign-on (last_local_admin: the row says skipped), and never gives
// back the viewer role to someone who owns spaces (they become a member).
func (s *Service) changeRoleFromIdP(ctx context.Context, rt *providerRT, user *store.User, ip string, grant bool) error {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	from, to := user.Role, ""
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
		if u.IsSiteAdmin() || u.Disabled || u.IsAdmin() == grant {
			return nil
		}
		src, err := store.RoleSource(ctx, q, u.ID)
		if err != nil {
			return err
		}
		if grant {
			to = "admin"
			err = store.SetRoleFromIdP(ctx, q, u.ID, u.Role, src, to, store.IdPRoleSource(rt.row.ID, u.Role))
		} else {
			provider, prior, ok := store.ParseIdPRoleSource(src)
			if !ok || provider != rt.row.ID {
				return nil // made by a person, or by another provider: not taken back here
			}
			if last, err := s.LastLocalAdmin(ctx, q, *u); err != nil {
				return err
			} else if last {
				to, skipped = prior, "last_local_admin"
				return nil
			}
			to = prior
			if to != "viewer" && to != "member" {
				to = "member"
			}
			if to == "viewer" {
				if owned, err := store.OwnedSharedSpaces(ctx, q, u.ID); err != nil {
					return err
				} else if len(owned) > 0 {
					to = "member"
				}
			}
			err = store.SetRoleFromIdP(ctx, q, u.ID, u.Role, src, to, "")
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		changed = err == nil
		return err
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
