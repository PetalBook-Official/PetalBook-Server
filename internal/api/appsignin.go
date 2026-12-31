package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/store"
)

// How an app gets its sign-in (Core's docs/design/milestones/native-sign-in.md, 4.2). It
// begins an attempt and gets a secret; the person then signs in on the web's page and
// routes, whose requests the app sends with the secret (signInHeader); the session this
// makes is good for what a sign-in still needs and for nothing else (auth.ClientSignIn);
// and finish turns it into the sign-in of a device (oauth.SignInApp). A session of a
// browser is never turned into one: a script in a page could do it.
//
// Attempts are in memory: after a restart the app begins again. One that is over is
// forgotten within about a minute, with the address that began it.

func init() { routeTable = append(routeTable, appSignInRoutes...) }

const (
	appBeginRoute  = "POST /api/app/signin"
	appFinishRoute = "POST /api/app/signin/finish"
)

var appSignInRoutes = []route{
	{"POST", "/api/app/signin", public.always(), true, false, false, (*server).appSignIn},
	{"POST", "/api/app/signin/code", public.always(), true, false, false, (*server).appSignInCode},
	{"POST", "/api/app/signin/apple", public.always(), true, false, false, (*server).appSignInApple},
	{"POST", "/api/app/signin/finish", public.always(), true, true, false, (*server).appSignInFinish},
	{"POST", "/api/app/session", signedIn.always().forDevices(), true, false, false, (*server).appSession},
}

const (
	// signInHeader carries the secret of an attempt.
	signInHeader = "PetalBook-Signin"
	signInPrefix = "pbs_"

	signInsPerMinute   = 30  // of an address
	signInsOfAnAddress = 100 // at once
	maxSignIns         = 10_000
	finishesOfASignIn  = 10
	finishRepeat       = time.Minute // a repeat of finish gets the same answer

	pageSessionsPerMinute = 30 // of a device
)

// signInAlways are the routes that the session of an app's sign-in reaches. While it is
// held it reaches what lifts the hold besides (heldAllowed).
var signInAlways = map[string]bool{
	"GET /api/session":        true,
	"GET /api/meta":           true,
	"GET /api/auth/providers": true,
	"GET /api/account":        true,
	"POST /api/account/terms": true,
	"POST /api/logout":        true,
	appFinishRoute:            true,
}

// signInRoutes are the routes that make a session of a person who was nobody before. A
// provider is asked in ssoStartJSON.
var signInRoutes = map[string]bool{
	"POST /api/setup":               true,
	"POST /api/login":               true,
	"POST /api/register/confirm":    true,
	"POST /api/invites/accept":      true,
	"POST /api/auth/passkey/finish": true,
	"POST /api/auth/email/finish":   true,
	"POST /api/auth/email/signup":   true,
}

// ofAppPage says whether the request comes from the page of an app that somebody is
// signed in to.
func (s *server) ofAppPage(r *http.Request) bool {
	ck, err := r.Cookie(s.auth.SessionCookieName())
	if err != nil {
		return false
	}
	p, err := s.auth.Authenticate(r.Context(), ck.Value)
	return err == nil && p.Device != ""
}

func signInExpired(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "signin_expired", "This sign-in took too long, or has ended. Start again.")
}

func signInReaches(route string) bool {
	return signInAlways[route] || heldAllowed(auth.HoldPassword, route) || heldAllowed("", route)
}

// appAttempt is a sign-in that an app began.
type appAttempt struct {
	platform, os, name, was string
	addr                    string // the address that began it
	expires                 time.Time
	// inUse: a person signed in in it, and it is not finished yet.
	inUse atomic.Bool

	mu sync.Mutex
	// session is the id of the last session that was made in it.
	session  string
	finishes int
	answer   *appSignedIn
	answered time.Time

	// id names it where the secret must not be seen: in the address the sheet opens.
	id string
	// who is the person of the device was, when that asked: to sign in again (tenant and
	// link are unset), to prove the sign-in of an organization, or to link a provider.
	who    *store.User
	tenant string
	link   *appLink
	// flow is the last provider that was asked (appprovider.go).
	flow *appFlow
	// opened are the addresses of a desktop that a browser opened, by their challenge (openedBy).
	opened map[string]string
}

// proves says whether the attempt is for something of a device that is signed in already,
// so that no sign-in is made in it.
func (a *appAttempt) proves() bool { return a.tenant != "" || a.link != nil }

type appAttempts struct {
	begins *ratelimit.Bucket
	pages  *ratelimit.Bucket
	mu     sync.Mutex
	m      map[attemptKey]*appAttempt
	of     map[string]int // how many of m each address has
	byID   map[string]attemptKey
	links  map[string]*appLink // by device, the last link its page asked for

	now     ratelimit.Clock
	forgets func() bool // whether what is over goes by itself (ratelimit.ForgetIdle)
	planned bool        // a round of forgetting is due
}

type attemptKey = [sha256.Size]byte

func newAppAttempts(now ratelimit.Clock) *appAttempts {
	return &appAttempts{begins: ratelimit.NewBucket(maxGateKeys, signInsPerMinute, signInsPerMinute, now),
		pages: ratelimit.NewBucket(maxGateKeys, pageSessionsPerMinute, pageSessionsPerMinute, now), m: map[attemptKey]*appAttempt{}, of: map[string]int{}, byID: map[string]attemptKey{}, links: map[string]*appLink{},
		now: now, forgets: ratelimit.Forgetting}
}

// put keeps an attempt. Anybody may begin one, so where there are too many, of its address
// or in all, one that nobody signed in in makes room: in all, one of the address that has
// the most, and of those the oldest. false when there is none.
func (l *appAttempts) put(secret string, a *appAttempt, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.of[a.addr] >= signInsOfAnAddress || len(l.m) >= maxSignIns {
		l.dropOver(now)
		own := l.of[a.addr] >= signInsOfAnAddress
		if own || len(l.m) >= maxSignIns {
			var last attemptKey
			var is *appAttempt
			for k, o := range l.m {
				if o.inUse.Load() || own && o.addr != a.addr {
					continue
				}
				if n := l.of[o.addr]; is == nil || n > l.of[is.addr] || n == l.of[is.addr] && o.expires.Before(is.expires) {
					last, is = k, o
				}
			}
			if is == nil {
				return false
			}
			l.drop(last)
		}
	}
	k := sha256.Sum256([]byte(secret))
	l.m[k], l.byID[a.id] = a, k
	l.of[a.addr]++
	l.plan()
	return true
}

// dropOver drops the attempts and the links that are over. The caller holds the lock.
func (l *appAttempts) dropOver(now time.Time) {
	for k, a := range l.m {
		if now.After(a.expires) {
			l.drop(k)
		}
	}
	for d, k := range l.links {
		if now.After(k.expires) {
			delete(l.links, d)
		}
	}
}

// plan sees to it that what was just kept, an attempt with the address that began it among
// it, goes within about a minute of its end though nobody asks for it: one timer, for as
// long as anything is kept, and it does not keep l alive. The caller holds the lock.
func (l *appAttempts) plan() {
	if l.planned || !l.forgets() {
		return
	}
	l.planned = true
	w := weak.Make(l)
	time.AfterFunc(time.Minute, func() {
		if l := w.Value(); l != nil {
			l.forget()
		}
	})
}

func (l *appAttempts) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.planned = false
	l.dropOver(l.now())
	if len(l.m)+len(l.links) > 0 {
		l.plan()
		return
	}
	// A map keeps the room it once took.
	l.m, l.of, l.byID, l.links = map[attemptKey]*appAttempt{}, map[string]int{}, map[string]attemptKey{}, map[string]*appLink{}
}

func (l *appAttempts) drop(k attemptKey) {
	a := l.m[k]
	delete(l.m, k)
	delete(l.byID, a.id)
	if l.of[a.addr]--; l.of[a.addr] == 0 {
		delete(l.of, a.addr)
	}
}

func (l *appAttempts) get(secret string, now time.Time) *appAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := sha256.Sum256([]byte(secret))
	a := l.m[k]
	if a != nil && now.After(a.expires) {
		l.drop(k)
		return nil
	}
	return a
}

// named is the attempt with the id.
func (l *appAttempts) named(id string, now time.Time) *appAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.m[l.byID[id]]; a != nil && !now.After(a.expires) {
		return a
	}
	return nil
}

// ofAppSignIn is the request of a page in the sign-in of an app: it gets the attempt,
// and what starts or judges a session under the request's context knows of it. false
// when the secret is of none: the page is not to go on and make a session of a browser.
// Where somebody is signed in to the app that alone is refused, with no secret too: such a
// session would outlive the device and administer.
func (s *server) ofAppSignIn(c *call, rt route) bool {
	secret := c.r.Header.Get(signInHeader)
	if s.single || rt.access.device {
		return true
	}
	makes := signInRoutes[rt.method+" "+rt.pattern]
	if secret == "" {
		if makes && s.ofAppPage(c.r) {
			signInExpired(c.w)
			return false
		}
		return true
	}
	a := s.signIns.get(secret, s.now())
	if a == nil {
		if !makes && s.ofAppPage(c.r) {
			return true
		}
		signInExpired(c.w)
		return false
	}
	c.signIn = a
	ctx := c.r.Context()
	if rt.access.kind == kindPublic {
		ctx = auth.WithClient(ctx, auth.ClientSignIn)
	}
	if signInReaches(rt.method + " " + rt.pattern) {
		ctx = auth.WithSignInRoutes(ctx)
	}
	c.r = c.r.WithContext(ctx)
	return true
}

// startedIn notes the session that was made in the attempt.
func (a *appAttempt) startedIn(session string) {
	a.mu.Lock()
	a.session = session
	a.mu.Unlock()
	a.inUse.Store(true)
}

// appSystems are the systems of each platform, and appDefaults what a device is called
// that has no name.
var (
	appSystems = map[string][]string{
		"desktop": {"windows", "macos", "linux"},
		"ios":     {"ios"},
		"android": {"android"},
	}
	appDefaults = map[string]string{"windows": "Windows computer", "macos": "Mac", "linux": "Linux computer", "ios": "iPhone or iPad", "android": "Android device"}

	appDeviceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

func (s *server) refuseApps(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "app_refused", "This server does not allow the PetalBook app on this device. Ask its administrators.")
}

// appSignIn is POST /api/app/signin.
func (s *server) appSignIn(c *call) {
	if s.oauth == nil {
		writeError(c.w, http.StatusNotFound, "not_found", "This server has no public address, so apps cannot sign in to it.")
		return
	}
	addr := s.auth.ClientAddr(c.r)
	if wait, ok := s.signIns.begins.Take(addr); !ok {
		s.tooOften(c, wait)
		return
	}
	var in struct {
		Client     string `json:"client"`
		OS         string `json:"os"`
		DeviceName string `json:"deviceName"`
		Device     string `json:"device"`
		Tenant     string `json:"tenant"`
		Link       string `json:"link"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, authBodyLimit) {
		return
	}
	if !slices.Contains(appSystems[in.Client], in.OS) || in.Device != "" && !appDeviceID.MatchString(in.Device) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Say which app it is (desktop, ios or android) and on which system.")
		return
	}
	if s.auth.AppRefused(c.r.Context(), "", in.Client) {
		s.refuseApps(c.w)
		return
	}
	name := deviceName(in.DeviceName)
	if name == "" {
		name = appDefaults[in.OS]
	}
	secret, id := signInPrefix+randomText(32), randomText(12)
	now := s.now()
	a := &appAttempt{platform: in.Client, os: in.OS, name: name, was: in.Device, addr: addr, expires: now.Add(auth.SignInLifetime), id: id}
	if !s.appAsksFor(c, a, in.Tenant, in.Link) {
		return
	}
	if !s.signIns.put(secret, a, now) {
		s.tooOften(c, time.Minute)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, struct {
		Secret  string `json:"secret"`
		Attempt string `json:"attempt"`
		Expires string `json:"expires"`
	}{secret, id, rfc3339(a.expires)})
}

func randomText(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // it does not fail
	return base64.RawURLEncoding.EncodeToString(b)
}

// appSignedIn is the answer of finish.
type appSignedIn struct {
	Device struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"device"`
	oauth.AppTokens
}

// unfinished says what a sign-in still needs: password, passkey or terms, and for terms
// which ones, as terms_required does: no other route tells the session of a sign-in.
func unfinished(w http.ResponseWriter, needs string, terms *auth.TermsLayer) {
	type due struct {
		Layer      string `json:"layer"`
		TermsURL   string `json:"termsUrl"`
		PrivacyURL string `json:"privacyUrl"`
		Version    string `json:"version"`
	}
	var d *due
	if terms != nil {
		d = &due{Layer: terms.Layer, TermsURL: terms.TermsURL, PrivacyURL: terms.PrivacyURL, Version: terms.Version}
	}
	writeJSON(w, http.StatusConflict, struct {
		errorBody
		Needs string `json:"needs"`
		*due
	}{errorBody{Error: "signin_unfinished", Message: "Finish signing in first."}, needs, d})
}

// appSignInFinish is POST /api/app/signin/finish. It is a public route so that a repeat
// gets its answer, whose session has ended.
func (s *server) appSignInFinish(c *call) {
	a := c.signIn
	if a == nil || s.oauth == nil {
		signInExpired(c.w)
		return
	}
	ck, err := c.r.Cookie(s.auth.SessionCookieName())
	if err != nil {
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := s.now()
	c.w.Header().Set("Cache-Control", "no-store")
	mine := a.session != "" && a.session == s.auth.SessionID(ck.Value)
	if a.answer != nil {
		if mine && now.Sub(a.answered) <= finishRepeat {
			writeJSON(c.w, http.StatusOK, a.answer)
			return
		}
		writeError(c.w, http.StatusConflict, "signin_expired", "This sign-in has ended. Start again.")
		return
	}
	if a.proves() {
		writeError(c.w, http.StatusConflict, "signin_expired", "This sign-in has ended. Start again.")
		return
	}
	if a.finishes++; a.finishes > finishesOfASignIn {
		s.tooOften(c, time.Until(a.expires))
		return
	}
	if c.p == nil {
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.")
		return
	}
	if !mine || !c.p.SignIn {
		writeError(c.w, http.StatusForbidden, "forbidden", "This session was not made in this sign-in.")
		return
	}
	if a.who != nil && a.who.ID != c.p.User.ID {
		writeError(c.w, http.StatusForbidden, "forbidden", "Sign in with the account that is signed in on this device.")
		return
	}
	if c.p.Held {
		needs := "passkey"
		if c.p.HeldBy == auth.HoldPassword {
			needs = "password"
		}
		unfinished(c.w, needs, nil)
		return
	}
	ctx := c.r.Context()
	due, err := s.auth.TermsDue(ctx, c.p.User.ID, "")
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if due != nil {
		unfinished(c.w, "terms", due)
		return
	}
	if s.auth.AppRefused(ctx, "", a.platform) {
		s.refuseApps(c.w)
		return
	}
	proofs, err := auth.SignInProofs(c.p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	d := &store.AppDevice{UserID: c.p.User.ID, Platform: a.platform, OS: a.os, Name: a.name, AppVersion: clientinfo.FromHeader(c.r.Header).Version, Proofs: proofs}
	tok, again, err := s.oauth.SignInApp(ctx, d, a.was, a.session)
	switch {
	case errors.Is(err, store.ErrDeviceLimit):
		writeError(c.w, http.StatusConflict, "device_limit", "You are signed in on too many devices, or added too many today. Sign out of one first.")
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	kind := "device_added"
	if again {
		kind = "device_reauthorized"
	}
	s.auditDevice(ctx, kind, d.UserID, s.auth.ClientAddr(c.r), *d, "device")
	if !again {
		s.auth.NoteApp(ctx, c.p, *d, s.auth.ClientAddr(c.r))
	}
	s.auth.Logout(context.WithoutCancel(ctx), ck.Value)
	http.SetCookie(c.w, s.auth.ClearSessionCookie())
	a.answer, a.answered = &appSignedIn{AppTokens: tok}, now
	a.inUse.Store(false)
	a.answer.Device.ID, a.answer.Device.Name = d.ID, d.Name
	writeJSON(c.w, http.StatusOK, a.answer)
}

func (s *server) auditDevice(ctx context.Context, kind, actor, ip string, d store.AppDevice, by string) {
	if s.auth == nil {
		return
	}
	s.auth.AuditIn(ctx, auth.AuditEvent{Kind: kind, Actor: actor, User: d.UserID, Tenant: store.DefaultTenantID, IP: ip,
		Detail: map[string]any{"device": d.ID, "name": d.Name, "client": d.Platform, "by": by}})
}

// appEnded is the audit row of a sign-in that ended without a request of a person.
func appEnded(a *auth.Service) func(oauth.AppEnded) {
	return func(e oauth.AppEnded) {
		ev := auth.AuditEvent{User: e.Device.UserID, Tenant: store.DefaultTenantID,
			Detail: map[string]any{"device": e.Device.ID, "name": e.Device.Name, "client": e.Device.Platform, "by": "system"}}
		switch e.Reason {
		case store.AppReuse:
			ev.Kind = "app_token_reuse"
		case store.AppExpired:
			ev.Kind = "device_expired"
		default:
			ev.Kind, ev.Actor = "device_signed_out", e.Device.UserID
			ev.Detail["by"] = "device"
		}
		a.Audit(ev)
		for _, c := range e.Device.Dropped {
			via := "person"
			if !c.RemovalAsked.IsZero() {
				via = "admin"
			}
			a.Audit(auth.AuditEvent{Kind: "offline_copy_removed", Actor: c.UserID, User: c.UserID, Tenant: c.TenantID,
				Detail: map[string]any{"space": c.SpaceID, "device": c.DeviceName, "via": via}})
		}
	}
}

// watchApps keeps what is known of devices in memory right after what the accounts do to
// them, and writes down the sign-ins that they ended.
func watchApps(a *auth.Service, o *oauth.Service) auth.AppWatch {
	return auth.AppWatch{Changed: o.AppChanged, Ended: func(l []store.AppDevice) {
		o.AppsEnded(l)
		for _, d := range l {
			a.Audit(auth.AuditEvent{Kind: "device_signed_out", User: d.UserID, Tenant: store.DefaultTenantID,
				Detail: map[string]any{"device": d.ID, "name": d.Name, "client": d.Platform, "by": "system"}})
		}
	}}
}

// endApps signs a person out of the apps on all their devices, as what ends their
// sessions everywhere does. by is self or admin. Their copies stay, read only.
func (s *server) endApps(c *call, user, by string) error {
	return s.endAppsOf(c.r.Context(), c.p.User.ID, s.auth.ClientAddr(c.r), user, by)
}

// endMyOtherApps is endApps for the person themself, but for the app they ask in.
func (s *server) endMyOtherApps(c *call) error {
	if c.p.Device == "" {
		return s.endApps(c, c.p.User.ID, "self")
	}
	l, err := store.AppDevicesOf(c.r.Context(), s.opt.Store.Q(), c.p.User.ID)
	if err != nil {
		return err
	}
	ids := []string{}
	for _, d := range l {
		if d.ID != c.p.Device {
			ids = append(ids, d.ID)
		}
	}
	return s.endDevices(c.r.Context(), c.p.User.ID, s.auth.ClientAddr(c.r), c.p.User.ID, ids, "self")
}

// endAppsOf is endApps for actor at ip, without a request.
func (s *server) endAppsOf(ctx context.Context, actor, ip, user, by string) error {
	return s.endDevices(ctx, actor, ip, user, nil, by)
}

func (s *server) endDevices(ctx context.Context, actor, ip, user string, ids []string, by string) error {
	var l []store.AppDevice
	var err error
	if s.oauth != nil {
		l, err = s.oauth.EndApps(ctx, user, ids, by, store.AppSignedOut)
	} else {
		l, err = store.EndAppDevices(ctx, s.opt.Store.Q(), user, ids, by, store.AppSignedOut, s.now())
	}
	for _, d := range l {
		s.auditDevice(ctx, "device_signed_out", actor, ip, d, by)
	}
	return err
}

// --- the session of the page --------------------------------------------------------

// appSession is POST /api/app/session: the session of the page in the app, for the
// credential of the app itself. No page can ask for it: it takes a token and no cookie.
func (s *server) appSession(c *call) {
	if !isApp(c.p) {
		writeError(c.w, http.StatusForbidden, "token_scope", "An API token cannot use this endpoint.")
		return
	}
	if wait, ok := s.signIns.pages.Take(c.p.Grant.ID); !ok {
		s.tooOften(c, wait)
		return
	}
	token, err := s.auth.StartAppSession(auth.WithUserAgent(c.r.Context(), c.r.UserAgent()), c.p)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	http.SetCookie(c.w, s.auth.SessionCookie(c.r.Context(), token))
	c.w.Header().Set("Cache-Control", "no-store")
	c.w.WriteHeader(http.StatusNoContent)
}

// pageOfApp is what holds for a request of the page in an app beyond what holds for a
// browser's. The session was made from what a phone keeps for months, so nothing is
// administered with it: every such route is refused, and in the others the person holds
// what a member holds, so a space they only administer is not there. false when the
// request was answered.
func (s *server) pageOfApp(c *call, rt route, viewing bool) bool {
	if c.p == nil || c.p.Device == "" {
		return true
	}
	if s.auth.AppRefused(c.r.Context(), "", c.p.Platform) {
		s.refuseApps(c.w)
		return false
	}
	name := rt.method + " " + rt.pattern
	if viewing || strings.HasPrefix(rt.pattern, "/api/admin/") || len(c.r.Header.Values(ScopeHeader)) > 0 || notInApps[name] ||
		rt.access.kind == kindKey && !slices.ContainsFunc(rt.access.keys(), func(k authz.Key) bool { return !administers(k) }) {
		writeError(c.w, http.StatusForbidden, "app_session_scope", "Administration is not available in the app. Sign in to the website to do that.")
		return false
	}
	p := *c.p
	p.Access = p.Access.AsMember(store.DefaultTenantID)
	c.p = &p
	return true
}

// notInApps are the routes that the session of an app's page does not reach though they
// administer nothing: an emergency entry, and carrying the session to another host, where
// the app is not.
var notInApps = map[string]bool{
	"POST /api/session/emergency/begin":  true,
	"POST /api/session/emergency/finish": true,
	"POST /api/session/handoff":          true,
}

// --- the credential --------------------------------------------------------------

// appReaches says whether the sign-in of an app may be sent to the route: the routes of
// a device, the session, which tells the app whose it is, and the begin of a sign-in for
// what the person proves again.
func appReaches(rt route) bool {
	return rt.access.device || rt.method+" "+rt.pattern == appBeginRoute || rt.method == http.MethodGet && rt.pattern == "/api/session"
}

// credential is who a bearer credential acts for: an app's access token, or an API token.
// With a route a device reaches when its credential has ended, the refresh token of an app
// will do: it may have nothing else left.
func (s *server) credential(r *http.Request, rt route, secret string) (*auth.Principal, error) {
	if s.oauth != nil && s.auth != nil {
		if oauth.LooksLikeAccessToken(secret) {
			return s.oauth.AuthenticateApp(r.Context(), secret, s.auth.ClientAddr(r))
		}
		if rt.access.ended && strings.HasPrefix(secret, oauth.RefreshPrefix) {
			p, err := s.oauth.KnownApp(r.Context(), secret, s.auth.ClientAddr(r))
			if err == nil && p == nil {
				err = &auth.Error{Kind: auth.Unauthenticated, Msg: "This is not a token this server issued."}
			}
			return p, err
		}
	}
	return s.tokenPrincipal(r, secret)
}

func isApp(p *auth.Principal) bool {
	return p != nil && p.Grant != nil && p.Grant.Kind == auth.GrantApp
}
