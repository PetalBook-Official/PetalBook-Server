package auth

import (
	"context"
	"errors"
	"slices"
	"strings"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Administrators named by the groups of an organisation's identity provider
// (3.6 d6, docs/api.md "Groups from sign-in"). A tenant's own provider may list
// groups (groups.adminGroups) whose people are the tenant's administrators:
// at every sign-in through it the person is made one while the identity
// provider says they are in one of the groups, and given back the role they
// held before when they are not. The role records who gave it and what it
// replaced (the membership's role_source, store.IdPRoleSource): only a sign-in through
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
		// out, when the list is empty (nobody is in an administrator group) or
		// when the organisation no longer has the feature: each a definite
		// answer, through the same provider (the row says which gave the role,
		// and another provider's is never taken back). Not on an answer it could
		// not read, or a claim that is missing and kept.
		if !on || cfg == nil || len(cfg.AdminGroups) == 0 || definite && !in {
			if src, err := store.RoleSource(ctx, s.st.Q(), user.ID); err != nil || !strings.HasPrefix(src, "idp:"+rt.row.ID+":") {
				return nil // nothing of this provider's to take back
			}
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
			to, skipped, changed, err = s.giveBackRole(ctx, q, u, src, prior, false)
			return err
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

// giveBackRole takes an administrator role the provider gave from u and gives
// back prior (a member when it was anything else, or a viewer who owns spaces
// themselves: a space a group owns for a viewer is capped, not a reason).
// While the tenant requires single sign-on its last administrator with a
// password is kept (skipped "last_local_admin"): with keepManual the role then
// stays theirs, no longer the provider's. q is the transaction of the change.
func (s *Service) giveBackRole(ctx context.Context, q store.Q, u *store.User, src, prior string, keepManual bool) (to, skipped string, changed bool, err error) {
	if last, err := s.LastLocalAdmin(ctx, q, *u); err != nil {
		return "", "", false, err
	} else if last {
		if keepManual {
			if err := store.SetRoleFromIdP(ctx, q, u.ID, u.Role, src, u.Role, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", "", false, err
			}
		}
		return prior, "last_local_admin", false, nil
	}
	to = prior
	if to != "viewer" && to != "member" {
		to = "member"
	}
	if to == "viewer" {
		if owned, err := store.OwnedSpacesDirect(ctx, q, u.ID, u.TenantID); err != nil {
			return "", "", false, err
		} else if len(owned) > 0 {
			to = "member"
		}
	}
	err = store.SetRoleFromIdP(ctx, q, u.ID, u.Role, src, to, "")
	if errors.Is(err, store.ErrNotFound) {
		return to, "", false, nil
	}
	return to, "", err == nil, err
}

// roleChange is a role a provider's deletion gave back (or kept).
type roleChange struct {
	user     store.User
	from, to string
	skipped  string
	changed  bool
}

// giveBackProviderRoles, in the transaction that deletes the tenant provider
// id, gives every person whose administrator role it gave the role they held
// before. The last administrator with a password of a tenant that requires
// single sign-on stays one, no longer the provider's. The caller audits and
// drops the caches (afterProviderRoles).
func (s *Service) giveBackProviderRoles(ctx context.Context, q store.Q, owner, id string) ([]roleChange, error) {
	ids, err := store.UsersWithRoleSource(ctx, q, "idp:"+id+":")
	if err != nil {
		return nil, err
	}
	var out []roleChange
	for _, uid := range ids {
		u, err := store.GetUser(ctx, q, store.InTenant(owner), uid)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		src, err := store.RoleSource(ctx, q, uid)
		if err != nil {
			return nil, err
		}
		_, prior, ok := store.ParseIdPRoleSource(src)
		if !ok {
			continue
		}
		if !u.IsAdmin() {
			// Not an administrator now (a person changed it, and cleared the source: nothing to do).
			continue
		}
		c := roleChange{user: *u, from: u.Role}
		c.to, c.skipped, c.changed, err = s.giveBackRole(ctx, q, u, src, prior, true)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// afterProviderRoles audits what giveBackProviderRoles did, one row each, and
// drops what is cached about those people.
func (s *Service) afterProviderRoles(slug string, ip string, changes []roleChange) {
	for _, c := range changes {
		detail := map[string]any{"provider": slug, "from": c.from, "to": c.to, "providerDeleted": true}
		if c.skipped != "" {
			detail["skipped"] = c.skipped
		}
		s.Audit(AuditEvent{Kind: "role_from_idp", User: c.user.ID, Username: c.user.Username, IP: ip, Tenant: c.user.TenantID, Detail: detail})
		s.evictUser(c.user.ID, "")
		s.cfg.Spaces.MembershipChanged(c.user.ID)
	}
}
