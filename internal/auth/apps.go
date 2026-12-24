package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The sign-in of an app (native sign-in; internal/oauth/app.go). It is the person's, not
// an organization's: what it proved is kept with it as a session keeps it, and GateOf
// judges both, so that an organization's rules hold for an app as they do for a browser.
// The lifetimes are its own (apps.idleDays, apps.maxDays). Those of sessions count for an
// app where somebody set them, and not by their defaults, which would end the daily use
// of an app every 90 days.

// GrantApp is the Kind of the Grant of an app's sign-in, whose ID is the device's.
const GrantApp = "app"

// ClientSignIn is the client of a session that an app's sign-in makes on its way: it
// reaches only what that still needs (WithSignInRoutes), and lasts SignInLifetime.
const (
	ClientSignIn   = "signin"
	SignInLifetime = 30 * time.Minute
)

// GateApp: the organization, or the site, does not let apps of the platform in.
const GateApp = "app_refused"

// AppGrant is what the sign-in of an app on a device may do: what the person may do as
// a member of the spaces, whichever organizations they are in.
func AppGrant(device, name, platform string) *Grant {
	return &Grant{Kind: GrantApp, ID: device, Name: name, Write: true, Platform: platform, all: true}
}

type signInRouteKey struct{}

// WithSignInRoutes lets the request under ctx be made with a session of ClientSignIn;
// any other request is refused it.
func WithSignInRoutes(ctx context.Context) context.Context {
	return context.WithValue(ctx, signInRouteKey{}, true)
}

// ErrSignInUnfinished is the refusal of what an app may do only once its sign-in is
// finished. needs is what is still to be done first ("" for nothing).
func ErrSignInUnfinished() *Error {
	return coded(409, "signin_unfinished", "Finish signing in first.")
}

// SessionID is the id of the session a cookie's value is of.
func (s *Service) SessionID(token string) string { return hashToken(token) }

// AppRefused says whether a tenant's rules ("" for the site's) keep out the apps of a platform.
func (s *Service) AppRefused(ctx context.Context, tenant, platform string) bool {
	set := s.settings.Load()
	if set == nil {
		return false
	}
	if e, err := set.Get(ctx, tenant, settings.AppsAccess); err != nil || e.Value == settings.AppsRefuse {
		return true
	}
	e, err := set.Get(ctx, tenant, settings.AppsPlatforms)
	if err != nil {
		return true
	}
	l, _ := e.Value.([]string)
	return !slices.Contains(l, "*") && !slices.Contains(l, platform)
}

// AppLifetimes is how long a sign-in may go unused and last in all (0: without end) by
// the tenant's rules ("" for the site's).
func (s *Service) AppLifetimes(ctx context.Context, tenant string) (idle, max time.Duration) {
	idle = days(90)
	set := s.settings.Load()
	if set == nil {
		return idle, 0
	}
	least := func(d *time.Duration, key string, chosen bool) {
		e, err := set.Get(ctx, tenant, key)
		if err != nil || e == nil || chosen && e.Source != settings.Tenant && !e.Site.Set && !e.ByRule {
			return
		}
		if n, ok := e.Value.(int64); ok && n > 0 && (*d == 0 || days(n) < *d) {
			*d = days(n)
		}
	}
	least(&idle, settings.AppsIdleDays, false)
	least(&idle, settings.SessionsIdleDays, true)
	least(&max, settings.AppsMaxDays, false)
	least(&max, settings.SessionsMaxDays, true)
	return idle, max
}

// proofAge is how old what the person proved to a tenant may be: 0 for any age.
func (s *Service) proofAge(ctx context.Context, st *secState, p *Principal, tenant string, ssoOnly bool) time.Duration {
	if p.Grant == nil {
		_, max := s.lifetimesOf(ctx, st, tenant)
		return max
	}
	_, max := s.AppLifetimes(ctx, tenant)
	if ssoOnly && (max == 0 || max > days(90)) {
		max = days(90) // its identity provider is asked again now and then
	}
	return max
}

// IdleAppProofs marks on what an app's sign-in proved the organizations whose idle time
// has passed in gap, as idleProofs does for a session; nil when there is none.
func (s *Service) IdleAppProofs(ctx context.Context, userID string, proofs map[string]store.Proof, gap time.Duration) (map[string]store.Proof, error) {
	if gap <= minProofIdle {
		return nil, nil
	}
	u, access, err := s.cachedEntry(ctx, userID)
	if err != nil || u.IsSiteAdmin() {
		return nil, err
	}
	var out map[string]store.Proof
	at := s.now().UnixMilli()
	for t, m := range access.Members {
		if t == store.DefaultTenantID || m.State != authz.MemberActive {
			continue
		}
		if idle, _ := s.AppLifetimes(ctx, t); gap <= idle {
			continue
		}
		if out == nil {
			out = make(map[string]store.Proof, len(proofs)+1)
			for k, v := range proofs {
				out[k] = v
			}
		}
		out[t] = store.Proof{Method: store.ProofExpired, At: at, Seen: at, After: at}
	}
	return out, nil
}

// AppPrincipal is who a request with an app's sign-in acts for. store.ErrNotFound for a
// person who is gone; the caller looks at Disabled.
func (s *Service) AppPrincipal(ctx context.Context, userID string, g *Grant, proofs map[string]store.Proof) (*Principal, error) {
	u, access, err := s.cachedEntry(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !u.Disabled {
		if err := s.st.NoteActive(ctx, u.ID, "", s.now()); err != nil {
			s.log.Warn("could not record a person's last use", "error", err)
		}
	}
	return &Principal{User: *u, Access: access, Grant: g, Proofs: proofs}, nil
}

// SignInProofs is what a finished sign-in hands to the app: what the sign-in itself
// proved. What was verified for one organization in the session on the way, and an
// emergency entry, are not handed on.
func SignInProofs(p *Principal) (map[string]store.Proof, error) {
	home, ok := p.Proofs[store.DefaultTenantID]
	if !ok || home.At == 0 || home.Method == store.ProofEmergency {
		return nil, errors.New("auth: the session has no proof of its sign-in")
	}
	home.Reverified, home.ReverifiedBy = 0, ""
	return map[string]store.Proof{store.DefaultTenantID: home}, nil
}
