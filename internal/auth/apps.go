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
//
// The page of an app has a session of its own, made with the app's credential
// (StartAppSession). It is the device's: it has the device's proofs, what is verified in
// it is verified for the device (store.ChangeMemberProofs), and it ends with it.
//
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

// ClientApp is the client of the session of the page in an app, which lasts at most
// AppSessionLifetime: the app makes the next one from its credential.
const (
	ClientApp          = "app"
	AppSessionLifetime = 24 * time.Hour
)

// GateApp: the organization, or the site, does not let apps of the platform in.
const GateApp = "app_refused"

// AppGrant is what the sign-in of an app on a device may do: what the person may do as
// a member of the spaces, whichever organizations they are in.
// floor is the sign-in of the device it stands for (store.AppDevice.RefreshFloor).
func AppGrant(device, name, platform string, floor int64) *Grant {
	return &Grant{Kind: GrantApp, ID: device, Name: name, Write: true, Platform: platform, floor: floor, all: true}
}

// AppPlatform is the platform of the app that asks, with its credential or in its page's
// session; "" for anything else.
func (p *Principal) AppPlatform() string {
	switch {
	case p == nil:
		return ""
	case p.Grant != nil && p.Grant.Kind == GrantApp:
		return p.Grant.Platform
	case p.Grant != nil:
		return ""
	}
	return p.Platform
}

// StartAppSession makes the session of the page in the app whose credential p is, and
// gives its cookie's value. Unauthenticated when the sign-in of the device has ended.
func (s *Service) StartAppSession(ctx context.Context, p *Principal) (string, error) {
	if p == nil || p.Grant == nil || p.Grant.Kind != GrantApp {
		return "", errf(Forbidden, "Only an app has a session for its page.")
	}
	token, now, info := randomToken(), s.now().UTC(), ClientInfoFrom(ctx)
	ua, _ := ctx.Value(userAgentKey{}).(string)
	err := store.StartAppSession(ctx, s.st.Q(), store.Session{ID: hashToken(token), UserID: p.User.ID, Device: p.Grant.ID, Created: now, LastUsed: now, UserAgent: ua, Info: info},
		p.Grant.floor, sessionMethod)
	if errors.Is(err, store.ErrNotFound) {
		return "", errf(Unauthenticated, "This device was signed out.")
	}
	if err == nil && info.Known() {
		s.cmu.Lock()
		s.noteClientWritten(hashToken(token), now)
		s.cmu.Unlock()
	}
	return token, err
}

// sessionMethod is the method of a session (see the sessions table) by the proof of its
// sign-in: what ends the sessions made through a provider ends that of an app's page.
func sessionMethod(home store.Proof) string {
	switch home.Method {
	case store.ProofSSO, store.ProofSocial:
		return "sso:" + home.Provider
	case store.ProofPasskey:
		return "passkey"
	}
	return "password"
}

// AppWatch is told of what this package does to devices, which whoever keeps them in
// memory (internal/oauth) has to know.
type AppWatch struct {
	// Changed: what a device proved changed, or (device "") something of a person did.
	Changed func(user, device string)
	// Ended: the sign-ins of devices ended.
	Ended func([]store.AppDevice)
}

// WatchApps sets it.
func (s *Service) WatchApps(w AppWatch) { s.appWatch.Store(&w) }

func (s *Service) appChanged(user, device string) {
	if device != "" {
		s.DropAppSessions(device)
	}
	if w := s.appWatch.Load(); w != nil {
		w.Changed(user, device)
	}
}

func (s *Service) devicesEnded(l []store.AppDevice) {
	if len(l) == 0 {
		return
	}
	ids := make([]string, len(l))
	for i, d := range l {
		ids[i] = d.ID
	}
	s.DropAppSessions(ids...)
	if w := s.appWatch.Load(); w != nil {
		w.Ended(l)
	}
}

type signInRouteKey struct{}

// WithSignInRoutes lets the request under ctx be made with a session of ClientSignIn;
// any other request is refused it.
func WithSignInRoutes(ctx context.Context) context.Context {
	return context.WithValue(ctx, signInRouteKey{}, true)
}

// ErrSignInUnfinished is the refusal of what an app may do only once its sign-in is
// finished.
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

// LowestAppVersion is the lowest version of a platform's app the site talks to, "" for any.
// What cannot be read refuses nobody.
func (s *Service) LowestAppVersion(ctx context.Context, platform string) string {
	set := s.settings.Load()
	if set == nil || !slices.Contains(settings.AppPlatforms, platform) {
		return ""
	}
	e, err := set.Get(ctx, "", settings.AppsMinVersion+platform)
	if err != nil {
		return ""
	}
	v, _ := e.Value.(string)
	return v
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
	if p.AppPlatform() == "" {
		_, max := s.lifetimesOf(ctx, st, tenant)
		return max
	}
	_, max := s.AppLifetimes(ctx, tenant)
	if ssoOnly && (max == 0 || max > days(90)) {
		max = days(90) // its identity provider is asked again now and then
	}
	return max
}

// IdleAppProofs are the marks of the organizations whose idle time has passed in gap, as
// idleProofs makes them on a session, by tenant; nil when there is none.
func (s *Service) IdleAppProofs(ctx context.Context, userID string, gap time.Duration) (map[string]store.Proof, error) {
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
			out = map[string]store.Proof{}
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
// proved, and the organization it is for if it is for one only. What was verified for one organization in the session on the way, and an
// emergency entry, are not handed on.
func SignInProofs(p *Principal) (map[string]store.Proof, error) {
	home, ok := p.Proofs[store.DefaultTenantID]
	if !ok || home.At == 0 || home.Method == store.ProofEmergency {
		return nil, errors.New("auth: the session has no proof of its sign-in")
	}
	home.Reverified, home.ReverifiedBy = 0, ""
	home.For, home.ForAt, home.ForBy = "", 0, ""
	home.First = false
	return map[string]store.Proof{store.DefaultTenantID: home}, nil
}
