package auth

import (
	"context"
	"slices"
	"strings"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The sign-in policy of a tenant: signin.mode, signin.passkeyRoles,
// sessions.* and captcha.contexts have a tenant layer, so the code that
// enforces them asks for the value of the tenant of the person concerned (or,
// for a form that is answered before the person is known, of the tenant the
// request is scoped to). Every read is one lookup in the settings' cache; none
// of them asks the database, and none may be made inside a transaction.

// tenantValue is the value of key for the people of tenant, from the settings'
// cache. ok is false for no tenant ("": the request is not scoped to one, the
// site's value is used) and for a value that cannot be read (the caller then
// uses the site's).
func (s *Service) tenantValue(ctx context.Context, tenant, key string) (any, bool) {
	if tenant == "" {
		return nil, false
	}
	set := s.settings.Load()
	if set == nil {
		return nil, false
	}
	e, err := set.Get(ctx, tenant, key)
	if err != nil || e == nil {
		return nil, false
	}
	return e.Value, true
}

// held is one organisation whose gate a person is held to, with the role they
// have there ("" tenant: the site's own rules, for a site administrator).
type held struct{ tenant, role string }

// heldTo lists the gates a person is held to when they sign in or use a
// session. INTERIM RULE until 3.7 PR 6 replaces it with per-organisation
// proofs: every organisation where the person has a membership holds them to
// its sign-in rules (ssoOnly, ssoOnlyAdmins, passkeyRoles, signin.social, the
// session lifetimes, a disabled organisation), the strictest answer winning. A
// SUSPENDED membership counts too, as the account's one tenant did before 3.7
// (a suspension never loosens a rule). A person of no organisation is held to
// the personal home's, and a site administrator to the site's. A person with
// one organisation is held exactly as the account's single tenant held them.
//
// It fails closed: when the memberships cannot be read the error is returned,
// and every gate built on it refuses (never the personal home's gates instead).
func (s *Service) heldTo(ctx context.Context, u *store.User) ([]held, error) {
	if u.IsSiteAdmin() {
		return []held{{"", u.Role}}, nil
	}
	entry := s.cachedEntry
	if s.entryHook != nil {
		entry = s.entryHook
	}
	_, acc, err := entry(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	var out []held
	for t, m := range acc.Members {
		if t != store.DefaultTenantID {
			out = append(out, held{t, m.Role})
		}
	}
	if len(out) == 0 {
		return []held{{store.DefaultTenantID, u.Role}}, nil
	}
	slices.SortFunc(out, func(a, b held) int { return strings.Compare(a.tenant, b.tenant) })
	return out, nil
}

// disabledFor says whether a person may not sign in or keep a session for want
// of an enabled account: the account is disabled, or an organisation they are
// a member of is (the interim rule of heldTo). It fails closed.
func (s *Service) disabledFor(ctx context.Context, u *store.User) bool {
	if u.Disabled {
		return true
	}
	if !s.st.AnyTenantDisabled() {
		return false
	}
	gates, err := s.heldTo(ctx, u)
	if err != nil {
		s.log.Warn("could not read a person's memberships: refusing", "error", err)
		return true
	}
	for _, h := range gates {
		if s.st.TenantDisabled(h.tenant) {
			return true
		}
	}
	return false
}

// lifetimesOfPerson is the shortest lifetimes of the organisations a person is
// held to (the interim rule of heldTo).
func (s *Service) lifetimesOfPerson(ctx context.Context, st *secState, u *store.User) (idle, max time.Duration) {
	gates, err := s.heldTo(ctx, u)
	if err != nil {
		return 0, 0 // fails closed: a session of no lifetime is ended
	}
	for i, h := range gates {
		i2, m2 := s.lifetimesOf(ctx, st, h.tenant)
		if i == 0 {
			idle, max = i2, m2
		} else {
			idle, max = min(idle, i2), min(max, m2)
		}
	}
	return idle, max
}

func days(n int64) time.Duration { return time.Duration(n) * 24 * time.Hour }

// lifetimesOf is how long a session of the tenant's people may sit idle and
// last in all: sessions.idleDays and sessions.maxDays as the tenant has them,
// the site's (st) for no tenant. The idle time never exceeds the lifetime.
func (s *Service) lifetimesOf(ctx context.Context, st *secState, tenant string) (idle, max time.Duration) {
	idle, max = st.idle, st.max
	if v, ok := s.tenantValue(ctx, tenant, settings.SessionsIdleDays); ok {
		if n, ok := v.(int64); ok && n > 0 {
			idle = days(n)
		}
	}
	if v, ok := s.tenantValue(ctx, tenant, settings.SessionsMaxDays); ok {
		if n, ok := v.(int64); ok && n > 0 {
			max = days(n)
		}
	}
	return min(idle, max), max
}

// passkeyRoleHeld says whether the tenant's signin.passkeyRoles holds the
// role: the site's (st) for no tenant.
func (s *Service) passkeyRoleHeld(ctx context.Context, st *secState, tenant, role string) bool {
	if v, ok := s.tenantValue(ctx, tenant, settings.SigninPasskeyRoles); ok {
		l, _ := v.([]string)
		// "member" in a list covers a viewer (see newSecState).
		return slices.Contains(l, role) || role == authz.RoleViewer && slices.Contains(l, "member")
	}
	return st.roles[role]
}

// passkeyRoleHeldBy says whether any organisation a person is held to requires
// a passkey of their role there (the interim rule of heldTo).
func (s *Service) passkeyRoleHeldBy(ctx context.Context, st *secState, u *store.User) bool {
	gates, err := s.heldTo(ctx, u)
	if err != nil {
		return true // fails closed
	}
	for _, h := range gates {
		if s.passkeyRoleHeld(ctx, st, h.tenant, h.role) {
			return true
		}
	}
	return false
}

// captchaCtxOf is the setting of one captcha form for a request scoped to the
// tenant: the stricter of the site's own and the tenant's, never less than the
// site's, whatever the site's rule says: the tenant a request names is not tied
// to the account it signs in, so naming one must not weaken the site's form.
// The invitation and the first-run setup are never a tenant's (the invite is
// found only after the captcha, and there is no tenant at setup): the site's.
// A tenant that is unknown (the request names none) gets the site's.
func (s *Service) captchaCtxOf(ctx context.Context, st *secState, tenant, ctxName string) (CaptchaCtx, bool) {
	site, found := st.Captcha.Contexts[ctxName]
	if !slices.Contains(settings.CaptchaTenantContexts, ctxName) {
		return site, found
	}
	v, ok := s.tenantValue(ctx, tenant, settings.CaptchaContexts)
	if !ok {
		return site, found
	}
	ctxs, err := contextsOf(v, st.Captcha.Contexts)
	if err != nil {
		return site, found
	}
	own, ok := ctxs[ctxName]
	if !ok {
		return site, found
	}
	return stricterCaptcha(site, own), true
}

// stricterCaptcha is the stricter of two settings of a form: on beats off,
// asking always beats asking after failures, and fewer failures beat more.
func stricterCaptcha(a, b CaptchaCtx) CaptchaCtx {
	switch {
	case !a.On:
		return b
	case !b.On:
		return a
	case a.When == "always":
		return a
	case b.When == "always":
		return b
	}
	if b.Failures < a.Failures {
		return b
	}
	return a
}

// storedModeOf is the signin.mode of the tenant's people, as stored: the
// site's (st) for no tenant. A tenant's local_only never lifts the site's
// ssoOnly for it (the page then follows the site's mode, which is what is
// enforced).
func (s *Service) storedModeOf(ctx context.Context, st *secState, tenant string) string {
	v, ok := s.tenantValue(ctx, tenant, settings.SigninMode)
	m, _ := v.(string)
	if !ok || m == "" {
		return st.Login.Mode
	}
	if m == ModeLocalOnly && s.ssoOnlyFor(ctx, st, tenant) {
		return st.Login.Mode
	}
	return m
}

// modeOf is the mode of the sign-in page for the tenant's people, as the
// server enforces it: local_only while no provider is enabled, the stored mode
// of the tenant otherwise.
func (s *Service) modeOf(ctx context.Context, st *secState, tenant string) string {
	if !s.provs.anyEnabled() {
		return ModeLocalOnly
	}
	return s.storedModeOf(ctx, st, tenant)
}

// sessionCutoffs lists the tenants whose session lifetimes differ from the
// site's, with their cutoffs at now, for the sweep of expired sessions. Only
// a tenant with a value or a rule of its own for the two keys, or a plan with
// one, can differ, so only those are looked at (a read from the cache each).
func (s *Service) sessionCutoffs(ctx context.Context, st *secState, now time.Time) []store.SessionCutoff {
	owners, err := store.LayeredOwners(ctx, s.st.Q(), settings.SessionsIdleDays, settings.SessionsMaxDays)
	if err != nil {
		s.log.Warn("could not list the tenants with their own session lifetimes", "error", err)
		return nil
	}
	set := s.settings.Load()
	var candidates []string
	for _, o := range owners {
		switch {
		case o[0] != store.LayeredPlan:
			candidates = append(candidates, o[1])
		case set != nil:
			candidates = append(candidates, set.TenantsOfPlan(o[1])...)
		}
	}
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	var out []store.SessionCutoff
	for _, id := range candidates {
		if id == store.DefaultTenantID {
			continue // the personal home's: homeCutoff
		}
		idle, max := s.lifetimesOf(ctx, st, id)
		if idle != st.idle || max != st.max {
			out = append(out, store.SessionCutoff{Tenant: id, IdleBefore: now.Add(-idle), CreatedBefore: now.Add(-max)})
		}
	}
	return out
}

// homeCutoff is when the sessions of the people of no organisation expire, for
// the sweep of expired sessions, when the personal home's session lifetimes
// differ from the site's (nil otherwise).
func (s *Service) homeCutoff(ctx context.Context, st *secState, now time.Time) *store.SessionCutoff {
	idle, max := s.lifetimesOf(ctx, st, store.DefaultTenantID)
	if idle == st.idle && max == st.max {
		return nil
	}
	return &store.SessionCutoff{IdleBefore: now.Add(-idle), CreatedBefore: now.Add(-max)}
}

// DisabledFor is disabledFor for a caller outside the package: the account is
// disabled, or an organisation the person is an active member of is (the
// interim rule of heldTo).
func (s *Service) DisabledFor(ctx context.Context, u *store.User) bool { return s.disabledFor(ctx, u) }
