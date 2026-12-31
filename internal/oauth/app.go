package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// The sign-in of PetalBook's own apps (Core's docs/design/milestones/native-sign-in.md).
// An app gets what an MCP client gets, a short access token and a refresh token that
// rotates, from the same endpoint, but its sign-in is the person's: it is not for /mcp, it
// is not bound to one organization or to named spaces, and it is there whether MCP is on
// or not. What it may do is judged at each request (auth.GateOf).

const (
	// appClientPath and a platform make the client id of an app.
	appClientPath = apphost.PathClients
	// AppResource is where an app's access token is good.
	AppResource = "/api/app"
	PathRevoke  = "/oauth/revoke"

	appRefreshPerMinute = 10 // of a device
	revokePerMinute     = 30 // of an address
	// grantRefreshPerMinute is of a grant: an MCP client asks for a token about once an hour.
	grantRefreshPerMinute = 10
	// tokenReadsPerMinute is how often a refresh token (a generation of one sign-in or grant,
	// so that an old one takes nothing from the live one) is looked up, whatever comes of it: above what a client that asks again needs.
	tokenReadsPerMinute = 60
	// appProofIdle: a longer pause between two refreshes is asked against the idle times
	// of the organizations, which are whole days.
	appProofIdle = 24 * time.Hour
)

// Why a refresh of an app is refused, besides the reasons of store (AppSignedOut and others).
const (
	reasonDisabled = "account_disabled"
	reasonReplaced = "replaced"
	reasonRefused  = "app_refused"
)

// Apps is what the sign-in of an app asks of the accounts (auth.Service).
type Apps interface {
	AppRefused(ctx context.Context, tenant, platform string) bool
	AppLifetimes(ctx context.Context, tenant string) (idle, max time.Duration)
	IdleAppProofs(ctx context.Context, userID string, gap time.Duration) (map[string]store.Proof, error)
	AppPrincipal(ctx context.Context, userID string, g *auth.Grant, proofs map[string]store.Proof) (*auth.Principal, error)
	// DropAppSessions forgets the cached sessions of the devices' pages.
	DropAppSessions(devices ...string)
}

// AppEnded is a sign-in that ended here (OnAppEnded).
type AppEnded struct {
	Device store.AppDevice
	Reason string // store.AppExpired, store.AppReuse or, by the app itself, store.AppSignedOut
}

// OnAppEnded sets what is called when a sign-in of an app expired, its refresh token was
// used twice, or the app ended it: f must not block.
func (s *Service) OnAppEnded(f func(AppEnded)) { s.onAppEnded.Store(&f) }

// appEntry is a device as kept in memory, ended or not.
type appEntry struct {
	store.AppDevice
	loaded time.Time
	grant  *auth.Grant
}

func (s *Service) platformOf(clientID string) (string, bool) {
	p, ok := strings.CutPrefix(clientID, s.issuer+appClientPath)
	return p, ok && slices.Contains(settings.AppPlatforms, p)
}

// AppRequest is an authorization request of an app: the sign-in with a provider that it
// shows in a sheet of the system, or in the browser of a desktop.
type AppRequest struct {
	Platform, State, Challenge string
	// Redirect is where the answer goes, checked for the platform.
	Redirect string
}

// AppRequestOf judges the parameters of GET /oauth/authorize that make a request an app's.
// app is false for the client of anybody else.
func (s *Service) AppRequestOf(q url.Values, has func(platform string) bool) (r AppRequest, app bool, p *Problem) {
	platform, app := strings.CutPrefix(q.Get("client_id"), s.issuer+appClientPath)
	if !app {
		return r, false, nil
	}
	r = AppRequest{platform, q.Get("state"), q.Get("code_challenge"), q.Get("redirect_uri")}
	switch {
	case !has(platform):
		return r, true, &Problem{Status: http.StatusBadRequest, why: reasonClient, err: errUnknownClient}
	case len(q["redirect_uri"]) != 1 || !s.appRedirect(platform, r.Redirect):
		return r, true, &Problem{Status: http.StatusBadRequest, why: reasonRedirect}
	case q.Get("response_type") != "code":
		return r, true, badRequest(http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
	case q.Get("code_challenge_method") != "S256" || !challengeRe.MatchString(r.Challenge):
		return r, true, badRequest(http.StatusBadRequest, "invalid_request", "PKCE with code_challenge_method S256 is required")
	case q.Get("resource") != s.issuer+AppResource:
		return r, true, badRequest(http.StatusBadRequest, "invalid_target", "unknown resource")
	case len(r.State) < 16 || len(r.State) > 256:
		return r, true, badRequest(http.StatusBadRequest, "invalid_request", "state of 16 to 256 characters is required")
	}
	return r, true, nil
}

// AppProblem is a request, or an answer of a provider, for an attempt of an app that is
// not there.
func AppProblem() *Problem {
	return &Problem{Status: http.StatusBadRequest, why: reasonEnded}
}

// appRedirect says whether an answer for the app of the platform may go to the address.
func (s *Service) appRedirect(platform, uri string) bool {
	if platform == apphost.Desktop {
		return apphost.DesktopRedirect(uri)
	}
	return uri == s.appCallback(platform)
}

func (s *Service) appCallback(platform string) string {
	return s.issuer + apphost.PathCallback + platform
}

// AppAnswer is the address that ends the sheet of an app: redirect is AppRequest's.
func (s *Service) AppAnswer(redirect, state string, params url.Values) string {
	return s.callback(redirect, state, params)
}

// AppLost is the address that ends the sheet of a phone when its attempt is not known any
// more. "" for every other platform: where a desktop listened went with its attempt, and
// what a request says of it is not taken.
func (s *Service) AppLost(platform string) string {
	if platform != apphost.IOS && platform != apphost.Android {
		return ""
	}
	return s.callback(s.appCallback(platform), "", url.Values{"error": {"expired"}})
}

// AppVerifies says whether the verifier is that of the challenge.
func AppVerifies(challenge, verifier string) bool { return pkceOK(verifier, challenge) }

// AppTokens is what an app gets at the end of its sign-in and at a refresh.
type AppTokens struct {
	Access  string `json:"access_token"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Refresh string `json:"refresh_token"`
}

type appClaims struct {
	jwt.Claims
	ClientID string `json:"client_id"`
	Kind     string `json:"kind"`
	Device   string `json:"did"`
	// Floor is the refresh_floor of the sign-in: the tokens of the one before are void.
	Floor int64 `json:"sin"`
}

func (s *Service) appTokens(d *store.AppDevice, gen int64, secret string) (AppTokens, error) {
	jti, err := randomToken(12)
	if err != nil {
		return AppTokens{}, err
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: s.key.priv},
		(&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", s.key.kid))
	if err != nil {
		return AppTokens{}, err
	}
	now := s.now()
	raw, err := jwt.Signed(signer).Claims(appClaims{
		Claims: jwt.Claims{Issuer: s.issuer, Subject: d.UserID, Audience: jwt.Audience{s.issuer + AppResource}, ID: jti,
			IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(AccessTTL))},
		ClientID: s.issuer + appClientPath + d.Platform, Kind: auth.GrantApp, Device: d.ID, Floor: d.RefreshFloor,
	}).Serialize()
	return AppTokens{Access: raw, Type: "Bearer", Expires: int(AccessTTL / time.Second), Refresh: s.newRefreshToken(d.ID, gen, secret)}, err
}

// SignInApp stores the finished sign-in of an app (store.SignInAppDevice) and gives its
// first tokens. d has who and what; its id and times are set here. session is the id of the
// session it was made in.
func (s *Service) SignInApp(ctx context.Context, d *store.AppDevice, was, session string) (t AppTokens, again bool, err error) {
	id, err := randomToken(12)
	if err != nil {
		return t, false, err
	}
	sec, err := randomToken(32)
	if err != nil {
		return t, false, err
	}
	now := s.now()
	d.ID, d.Created, d.SignedIn, d.LastSeen, d.RefreshHash = id, now, now, now, hashToken(sec)
	if was != "" {
		defer s.refreshLocks.lock(was)()
	}
	if again, err = store.SignInAppDevice(ctx, s.st.Q(), d, was, session); err != nil {
		return t, false, err
	}
	if again {
		s.forgetApps(d.ID)
	}
	t, err = s.appTokens(d, d.RefreshGen, sec)
	return t, again, err
}

// AuthenticateApp resolves the access token of an app to its person, as Authenticate does
// one of an MCP client. A sign-in that has ended is refused with whose it was (Of) and
// what becomes of its copies.
func (s *Service) AuthenticateApp(ctx context.Context, raw, ip string) (*auth.Principal, error) {
	now := s.now()
	v, bad := s.verify(raw, now)
	switch {
	case bad != nil:
		return nil, s.refusedToken(ip, bad)
	case !v.app:
		return nil, refuse(http.StatusForbidden, "token_scope", "An OAuth access token of an MCP client can only be used on /mcp.")
	}
	e, err := s.lookupApp(ctx, v.gid, now)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, refuse(http.StatusUnauthorized, "token_invalid", "This is not a token this server issued.")
	}
	if !e.Ended.IsZero() {
		return nil, e.over(refuse(http.StatusUnauthorized, "token_revoked", "This device was signed out."), e.Copies)
	}
	if v.floor != e.RefreshFloor {
		// The app signed in again since: it has a newer one.
		return nil, refuse(http.StatusUnauthorized, "token_expired", "This access token has expired.")
	}
	p, err := s.cfg.Apps.AppPrincipal(ctx, e.UserID, e.grant, e.Proofs)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && p.User.Disabled:
		return nil, e.over(refuse(http.StatusUnauthorized, "token_owner_disabled", "The account this sign-in belongs to is disabled."), store.CopiesKeep)
	case err != nil:
		return nil, err
	case s.cfg.Apps.AppRefused(ctx, "", e.Platform):
		return nil, e.over(refuse(http.StatusForbidden, "app_refused", "This server does not allow the PetalBook app on this device. Ask its administrators."), store.CopiesKeep)
	}
	return p, nil
}

func (e *appEntry) over(err *tokens.Error, copies string) *tokens.Error {
	err.Of, err.Copies = &auth.Principal{User: store.User{ID: e.UserID}, Grant: e.grant}, copies
	return err
}

// KnownApp is whose sign-in a refresh token is of, for a device that has only that left:
// the live one, or the one before it. nil for any other.
func (s *Service) KnownApp(ctx context.Context, raw, ip string) (*auth.Principal, error) {
	t, ok := splitRefresh(raw)
	if ok && s.tagOK(t) {
		if wait, ok := s.tokenReads.Take(t.reads()); !ok {
			return nil, &tokens.Error{Status: http.StatusTooManyRequests, Code: "rate_limited", Msg: "Asking too often; wait a moment.", RetryAfter: wait}
		}
		d, err := store.GetAppDevice(ctx, s.st.Q(), t.gid)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && d.Holds(hashToken(t.secret)) {
			return &auth.Principal{User: store.User{ID: d.UserID}, Grant: auth.AppGrant(d.ID, d.Name, d.Platform, d.RefreshFloor)}, nil
		}
	}
	if err := s.refusedToken(ip, refuse(http.StatusUnauthorized, "token_invalid", "This is not a token this server issued.")); err.(*tokens.Error).Code == "rate_limited" {
		return nil, err
	}
	return nil, nil
}

// lookupApp finds a device in memory, else reads it once; nil for none.
func (s *Service) lookupApp(ctx context.Context, id string, now time.Time) (*appEntry, error) {
	s.gmu.Lock()
	if e := s.apps[id]; e != nil && now.Sub(e.loaded) <= cacheTTL {
		s.gmu.Unlock()
		return e, nil
	}
	gen := s.gen
	s.gmu.Unlock()
	d, err := store.GetAppDevice(ctx, s.st.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e := &appEntry{AppDevice: *d, loaded: now, grant: auth.AppGrant(d.ID, d.Name, d.Platform, d.RefreshFloor)}
	s.gmu.Lock()
	defer s.gmu.Unlock()
	if s.gen == gen {
		if len(s.apps) >= maxCached {
			for k := range s.apps {
				delete(s.apps, k)
				break
			}
		}
		s.apps[id] = e
	}
	return e, nil
}

// forgetApps drops devices from memory after their rows changed.
func (s *Service) forgetApps(ids ...string) {
	s.gmu.Lock()
	s.gen++
	for _, id := range ids {
		delete(s.apps, id)
	}
	s.gmu.Unlock()
	for _, id := range ids {
		s.dropReplay(id)
	}
	s.cfg.Apps.DropAppSessions(ids...)
}

// AppChanged reads a device, or (id "") every device of a person, again at its next
// request: what it proved may have changed.
func (s *Service) AppChanged(user, id string) {
	s.gmu.Lock()
	defer s.gmu.Unlock()
	s.gen++
	if id != "" {
		delete(s.apps, id)
		return
	}
	for k, e := range s.apps {
		if e.UserID == user {
			delete(s.apps, k)
		}
	}
}

// EndApps ends the sign-ins of a person's devices, or (ids nil) all of them, and gives
// those that held until now. Their access tokens stop at once in this process.
func (s *Service) EndApps(ctx context.Context, user string, ids []string, by, reason string) ([]store.AppDevice, error) {
	l, err := store.EndAppDevices(ctx, s.st.Q(), user, ids, by, reason, s.now())
	if err != nil {
		return nil, err
	}
	s.AppsEnded(l)
	return l, nil
}

// AppsEnded tells this process that the devices' rows ended.
func (s *Service) AppsEnded(l []store.AppDevice) {
	if len(l) == 0 {
		return
	}
	ids := make([]string, len(l))
	for i, d := range l {
		ids[i] = d.ID
	}
	s.forgetApps(ids...)
}

func (s *Service) tellEnded(l []store.AppDevice, reason string) {
	if f := s.onAppEnded.Load(); f != nil {
		for _, d := range l {
			(*f)(AppEnded{d, reason})
		}
	}
}

// sweepApps ends the sign-ins that are over by the site's rules, and forgets the ones
// that ended long ago.
func (s *Service) sweepApps(ctx context.Context) {
	if s.cfg.Apps == nil {
		return
	}
	now := s.now()
	idle, max := s.cfg.Apps.AppLifetimes(ctx, "")
	var old time.Time
	if max > 0 {
		old = now.Add(-max)
	}
	for {
		l, err := store.ExpireAppDevices(ctx, s.st.Q(), now.Add(-idle), old, now)
		if err != nil {
			s.log.Warn("could not end the unused sign-ins of apps", "error", err)
			break
		}
		if len(l) == 0 {
			break
		}
		s.AppsEnded(l)
		s.tellEnded(l, store.AppExpired)
	}
	if err := store.SweepAppDevices(ctx, s.st.Q(), now); err != nil {
		s.log.Warn("could not forget the ended sign-ins of apps", "error", err)
	}
}

// --- the refresh ------------------------------------------------------------------

// appRefusal is the refusal of a refresh by a server that knows the token: why, and
// what becomes of the copies of the device.
type appRefusal struct {
	Error       string   `json:"error"`
	Description string   `json:"error_description"`
	Reason      string   `json:"petalbook_reason"`
	Copies      string   `json:"copies"`
	Remove      []string `json:"remove,omitempty"`
	IdleDays    int      `json:"petalbook_idle_days,omitempty"`
}

var appRefusals = map[string]string{
	store.AppSignedOut:      "this device was signed out; sign in again",
	store.AppExpired:        "this device was not used for too long, or was signed in too long ago; sign in again",
	store.AppReuse:          "the refresh token was used twice, so the sign-in was ended; sign in again",
	store.AppAccountDeleted: "the account was deleted",
	reasonDisabled:          "the account is not in use on this server",
	reasonReplaced:          "the app has signed in again since",
	reasonRefused:           "this server does not allow the app on this device",
}

func (s *Service) refuseApp(w http.ResponseWriter, r *http.Request, d *store.AppDevice, reason, copies string) {
	remove, err := store.PendingOfflineRemovals(r.Context(), s.st.Q(), auth.GrantApp, d.ID)
	if err != nil {
		s.fail(w, "reading the removals of a device", err)
		return
	}
	if copies == "" {
		copies = store.CopiesKeep
	}
	body := appRefusal{Error: "invalid_grant", Description: appRefusals[reason], Reason: reason, Copies: copies, Remove: remove}
	if reason == store.AppExpired {
		idle, _ := s.cfg.Apps.AppLifetimes(r.Context(), "")
		body.IdleDays = int(idle / (24 * time.Hour))
	}
	writeJSON(w, http.StatusBadRequest, body)
}

// tooOften is the refusal of these endpoints over a limit.
func tooOften(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int((wait+time.Second-1)/time.Second))))
	oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests; wait before trying again")
}

// refreshApp answers the refresh token of an app. It is the refresh of a grant but for
// this: the token that was replaced last stays good until the one that replaced it is
// presented. A phone loses answers, and one it never got must not sign it out. Whoever
// presents a token older than that has a copy of it, and the sign-in ends.
func (s *Service) refreshApp(w http.ResponseWriter, r *http.Request, platform string) {
	ctx, ip := r.Context(), s.cfg.ClientIP(r)
	unknown := func() {
		if blocked, wait := s.failLimit.Blocked(ip); blocked {
			tooOften(w, time.Duration(wait)*time.Second)
			return
		}
		s.failLimit.Fail(ip)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh token is not valid")
	}
	t, ok := splitRefresh(r.PostForm.Get("refresh_token"))
	if !ok || !s.tagOK(t) {
		unknown()
		return
	}
	if wait, ok := s.tokenReads.Take(t.reads()); !ok {
		tooOften(w, wait)
		return
	}
	defer s.refreshLocks.lock(t.gid)()
	if s.afterRefreshLock != nil {
		s.afterRefreshLock(t.gid)
	}
	now, h := s.now(), hashToken(t.secret)
	s.pruneReplay(now)
	d, err := store.GetAppDevice(ctx, s.st.Q(), t.gid)
	if errors.Is(err, store.ErrNotFound) || err == nil && d.Platform != platform {
		unknown()
		return
	}
	if err != nil {
		s.fail(w, "reading a device", err)
		return
	}
	holds := d.Holds(h)
	end := func(reason string) {
		l, err := s.EndApps(ctx, d.UserID, []string{d.ID}, "system", reason)
		if err != nil {
			s.fail(w, "ending the sign-in of an app", err)
			return
		}
		s.tellEnded(l, reason)
		s.refuseApp(w, r, d, reason, store.CopiesKeep)
	}
	switch {
	case !holds && t.gen >= d.RefreshGen:
		unknown() // a guess must not end anyone's sign-in
		return
	case !d.Ended.IsZero():
		s.refuseApp(w, r, d, d.EndReason, d.Copies)
		return
	case !holds && t.gen < d.RefreshFloor:
		s.refuseApp(w, r, d, reasonReplaced, "")
		return
	case !holds && s.replayFor(h, d.ID, now) == nil:
		s.log.Warn("the refresh token of an app was used again; its sign-in is ended", "device", d.ID, "generation", t.gen, "current", d.RefreshGen)
		end(store.AppReuse)
		return
	}
	idle, max := s.cfg.Apps.AppLifetimes(ctx, "")
	gap := now.Sub(d.LastSeen)
	if gap > idle || max > 0 && now.Sub(d.SignedIn) > max {
		end(store.AppExpired)
		return
	}
	u, err := s.cfg.Users.CachedUser(ctx, d.UserID)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && u.Disabled:
		// Kept: it works again if the account does.
		s.refuseApp(w, r, d, reasonDisabled, "")
		return
	case err != nil:
		s.fail(w, "reading the owner", err)
		return
	case s.cfg.Apps.AppRefused(ctx, "", d.Platform):
		s.refuseApp(w, r, d, reasonRefused, "")
		return
	}
	if body := s.replayFor(h, d.ID, now); body != nil {
		writeBytes(w, body)
		return
	}
	if wait, ok := s.appRefreshes.Take(d.ID); !ok {
		tooOften(w, wait)
		return
	}
	var gone map[string]store.Proof
	if gap > appProofIdle {
		if gone, err = s.cfg.Apps.IdleAppProofs(ctx, d.UserID, gap); err != nil {
			s.fail(w, "reading the organizations of a person", err)
			return
		}
		if gone != nil {
			defer s.forgetApps(d.ID)
		}
	}
	sec, err := randomToken(32)
	if err != nil {
		s.fail(w, "refresh token", err)
		return
	}
	out, err := s.appTokens(d, d.RefreshGen+1, sec)
	if err != nil {
		s.fail(w, "signing", err)
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		s.fail(w, "signing", err)
		return
	}
	d.LastSeen = now
	if v := clientinfo.FromHeader(r.Header).Version; v != "" {
		d.AppVersion = v
	}
	won, err := store.RotateAppRefresh(ctx, s.st.Q(), d, h, hashToken(sec), gone)
	if err != nil {
		s.fail(w, "refreshing", err)
		return
	}
	if !won {
		// Another process answered at the same moment: the same token is good again.
		tooOften(w, time.Second)
		return
	}
	s.rememberReplay(h, d.ID, body, now.Add(RefreshGrace))
	writeBytes(w, body)
}

// revoke is POST /oauth/revoke (RFC 7009), for an app that signs out and for MCP
// clients: whoever holds the refresh token may end what it belongs to. The answer is 200
// whether there was anything to end or not.
func (s *Service) revoke(w http.ResponseWriter, r *http.Request) {
	if !postedForm(w, r) {
		return
	}
	if wait, ok := s.revokes.Take(s.cfg.ClientIP(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests; wait before trying again")
		return
	}
	ctx, f := r.Context(), r.PostForm
	done := func(err error) {
		if err != nil {
			s.fail(w, "ending a sign-in", err)
			return
		}
		writeJSON(w, http.StatusOK, struct{}{})
	}
	t, ok := splitRefresh(f.Get("token"))
	if !ok || !s.tagOK(t) {
		done(nil)
		return
	}
	h := hashToken(t.secret)
	if platform, app := s.platformOf(f.Get("client_id")); app {
		if s.cfg.Apps == nil {
			done(nil)
			return
		}
		defer s.refreshLocks.lock(t.gid)()
		d, err := store.GetAppDevice(ctx, s.st.Q(), t.gid)
		if errors.Is(err, store.ErrNotFound) || err == nil && (d.Platform != platform || !d.Holds(h)) {
			done(nil)
			return
		}
		var l []store.AppDevice
		if err == nil {
			l, err = s.EndApps(ctx, d.UserID, []string{d.ID}, "device", store.AppSignedOut)
		}
		s.tellEnded(l, store.AppSignedOut)
		done(err)
		return
	}
	g, err := store.GetOAuthGrant(ctx, s.st.Q(), t.gid)
	if errors.Is(err, store.ErrNotFound) || err == nil && (g.ClientID != f.Get("client_id") || t.gen != g.RefreshGen || !equalStrings(g.RefreshHash, h)) {
		done(nil)
		return
	}
	if err == nil {
		_, err = s.Revoke(ctx, g.ID, "revoked by the client")
	}
	done(err)
}
