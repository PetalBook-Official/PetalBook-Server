package api

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/store"
)

// A provider in the sign-in of an app (Core's docs/design/milestones/native-sign-in.md, 5).
// The app shows GET /oauth/authorize in a sheet of the phone's system, for the attempt it
// began, with a challenge whose verifier it keeps. That goes on to the provider; the answer
// comes back to the server's callback, as every provider's does, and from there to the
// app's own address with a code. The app gives the code with the attempt's secret and the
// verifier (appSignInCode), and has a session of its sign-in as after a password.
//
// The app of a desktop shows it in the person's own browser, and the answer goes to a port
// of that computer (RFC 8252). Any program there can do the same, with a session that the
// browser has with the provider, so nobody is signed in without being asked (appask.go).
//
// So what is seen in the sheet, or by whoever else opens the address, is worth nothing: the
// code is good once, for a minute, and with the two secrets that never leave the app.

// appCodeTTL is how long a code is good.
const appCodeTTL = 60 * time.Second

// appFlow is one provider that was asked in an attempt.
type appFlow struct {
	s                *server
	a                *appAttempt
	state, challenge string
	redirect         string // where the answer goes

	// ask is the question that is asked first, nil when there is none (any more); a.mu
	// guards it.
	ask *appQuestion

	// code and what it is for, once the provider has answered; a.mu guards them.
	code    string
	expires time.Time
	redeem  auth.Redeem
}

// Answer is auth.AppFlow's.
func (f *appFlow) Answer(redeem auth.Redeem, failed string) string {
	f.a.mu.Lock()
	defer f.a.mu.Unlock()
	now := f.s.now()
	if f.a.flow != f || f.a.answer != nil || f.code != "" || now.After(f.a.expires) {
		failed = "expired" // the app asked again since, or is done
		if f.a.platform == apphost.Desktop {
			return "" // it does not listen there any more, and another program may
		}
	}
	if failed != "" {
		return f.back(url.Values{"error": {failed}})
	}
	f.code, f.expires, f.redeem = randomText(32), now.Add(appCodeTTL), redeem
	return f.back(url.Values{"code": {f.code}})
}

func (f *appFlow) back(v url.Values) string { return f.s.oauth.AppAnswer(f.redirect, f.state, v) }

// appAuthorize is GET /oauth/authorize for the client of an app; false for another's. It
// comes before the switch of MCP, which it has nothing to do with, and reads no session:
// whoever is signed in where the sheet is shown is not who signs in.
func (s *server) appAuthorize(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	req, app, problem := s.oauth.AppRequestOf(q, s.opt.Apps.Has)
	if !app {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	var a *appAttempt
	if problem == nil {
		if a = s.signIns.named(q.Get("attempt"), s.now()); a == nil || a.platform != req.Platform {
			problem = oauth.AppProblem()
		}
	}
	if problem != nil {
		s.oauth.WriteProblem(w, r, problem)
		return true
	}
	kind, base, ok := s.auth.ProviderKind(q.Get("provider"))
	if ok && hostTenantOf(r.Context()) == "" && !strings.EqualFold(base, strings.TrimRight(s.opt.PublicURL, "/")) {
		// The provider of an organization with a host of its own answers there, so its cookie has to be there.
		http.Redirect(w, r, base+r.URL.RequestURI(), http.StatusFound)
		return true
	}
	f := &appFlow{s: s, a: a, state: req.State, challenge: req.Challenge, redirect: req.Redirect}
	a.mu.Lock()
	over := a.answer != nil
	if !over {
		a.flow = f // what was asked before is void
	}
	a.mu.Unlock()
	if over && a.platform == apphost.Desktop {
		s.oauth.WriteProblem(w, r, oauth.AppProblem())
		return true
	}
	fail := func(code string) bool {
		http.Redirect(w, r, f.back(url.Values{"error": {code}}), http.StatusFound)
		return true
	}
	switch {
	case over:
		return fail("expired")
	case !ok:
		return fail("provider_unavailable")
	case s.auth.AppRefused(r.Context(), "", a.platform):
		return fail("app_refused")
	}
	p, ok := a.asks(f, q.Get("provider"), q.Get("invite"))
	if !ok {
		return fail("provider_unavailable")
	}
	p.LoginHint = q.Get("login_hint")
	res, err := s.auth.SSOBegin(r.Context(), kind, q.Get("provider"), p, s.auth.ClientAddr(r))
	if err != nil {
		return fail(s.startFailure(err))
	}
	if p.App.Ask && !res.Asks {
		s.appAsk(w, r, f, res)
		return true
	}
	setAttemptCookies(w, res)
	http.Redirect(w, r, res.URL, http.StatusFound)
	return true
}

func setAttemptCookies(w http.ResponseWriter, res *auth.BeginResult) {
	http.SetCookie(w, res.Cookie)
	if res.Binding != nil {
		http.SetCookie(w, res.Binding)
	}
}

// asks is what the attempt asks a provider for: a sign-in, one of the person of the device,
// an invitation, a link, or a verification of an organization or of the session. flow is
// where the answer goes, nil where the app has it already. false when the attempt is for
// another provider.
func (a *appAttempt) asks(flow auth.AppFlow, provider, invite string) (auth.BeginParams, bool) {
	begin := &auth.AppBegin{Flow: flow, Platform: a.platform, Device: a.was, Ask: a.platform == apphost.Desktop}
	p := auth.BeginParams{Intent: "login", App: begin}
	switch {
	case a.link != nil:
		if a.link.provider != provider {
			return p, false
		}
		p.Intent, p.User, p.Session = "link", a.who, a.link.session
		if a.link.purpose != "" {
			p.Intent, p.Purpose = "reverify", a.link.purpose
		}
	case a.tenant != "":
		p.Intent, p.User, p.Tenant, p.Member = "verify", a.who, a.tenant, true // asked again with the answer
	case a.who != nil:
		begin.Same = a.who.ID
	case invite != "":
		p.Intent, p.Token = "invite", invite
	}
	return p, true
}

// startFailure is the sign-in page's code for a provider that could not be asked.
func (s *server) startFailure(err error) string {
	var ae *auth.Error
	if !errors.As(err, &ae) {
		s.log.Error("could not start a sign-in", "error", err)
		return "internal"
	}
	switch ae.Kind {
	case auth.RateLimited:
		return "rate_limited"
	case auth.NotFound, auth.Unavailable:
		return "provider_unavailable"
	}
	return "internal"
}

// appSignInCode is POST /api/app/signin/code: the app gives the code of a provider's answer.
func (s *server) appSignInCode(c *call) {
	expired := func() { signInExpired(c.w) }
	a := c.signIn
	if a == nil {
		expired()
		return
	}
	var in struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
		// Redirect is the redirect_uri the app asked with; compared when it is given.
		Redirect string `json:"redirect_uri"`
	}
	if !s.readJSONMax(c.w, c.r, &in, false, authBodyLimit) {
		return
	}
	a.mu.Lock()
	f := a.flow
	good := f != nil && a.answer == nil && f.code != "" && !s.now().After(f.expires) &&
		subtle.ConstantTimeCompare([]byte(f.code), []byte(in.Code)) == 1 && oauth.AppVerifies(f.challenge, in.Verifier) &&
		(in.Redirect == "" || in.Redirect == f.redirect)
	if f != nil && f.code != "" {
		a.flow = nil // one try, good or not
	}
	a.mu.Unlock()
	if !good {
		expired()
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	session, failed := f.redeem(auth.WithAcceptLanguage(c.r.Context(), c.r.Header.Get("Accept-Language")), s.auth.ClientAddr(c.r))
	if failed != "" {
		signInFailed(c.w, failed)
		return
	}
	if session != "" {
		s.startSession(c, session)
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// appAsksFor notes what a device that is signed in begins the attempt for: without an
// organization, that its person signs in again. false when the request was answered.
func (s *server) appAsksFor(c *call, a *appAttempt, tenant, link string) bool {
	if c.p == nil {
		if tenant != "" || link != "" {
			writeError(c.w, http.StatusUnauthorized, "unauthenticated", "Sign in to continue.")
			return false
		}
		return true
	}
	if !isApp(c.p) || c.p.Grant.Platform != a.platform {
		writeError(c.w, http.StatusForbidden, "token_scope", "Begin with the credential of the app itself.")
		return false
	}
	u := c.user()
	a.who, a.was = &u, c.p.Grant.ID
	if link != "" {
		if a.link = s.signIns.takeLink(a.was, link, s.now()); a.link == nil || a.link.user != u.ID || tenant != "" {
			signInExpired(c.w)
			return false
		}
		return true
	}
	if tenant == "" {
		return true
	}
	id, ok := s.resolveTenant(strings.TrimSpace(tenant))
	if only := auth.ScopedTo(c.p); !ok || id == store.DefaultTenantID || !c.p.Access.Active(id) || only != "" && only != id {
		tenantNotFound(c)
		return false
	}
	a.tenant = id
	return true
}

// appLink is a link to a provider that the page of an app asked for, in a session that is
// fresh enough for it. The page gives its ticket to the app, which begins an attempt with it.
// With a purpose nothing is linked: the session verifies itself for that at the provider.
type appLink struct {
	ticket, user, session, provider, purpose string

	expires time.Time
}

const appLinkTTL = 10 * time.Minute

// putLink keeps a link of a device, in place of the one before.
func (l *appAttempts) putLink(device string, k *appLink, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.links) >= maxSignIns {
		for d, o := range l.links {
			if now.After(o.expires) {
				delete(l.links, d)
			}
		}
	}
	if len(l.links) < maxSignIns || l.links[device] != nil {
		l.links[device] = k
	}
}

func (l *appAttempts) takeLink(device, ticket string, now time.Time) *appLink {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.links[device]
	if k == nil || now.After(k.expires) || subtle.ConstantTimeCompare([]byte(k.ticket), []byte(ticket)) != 1 {
		return nil
	}
	delete(l.links, device)
	return k
}

// linkInApp answers the start of a link in the page of an app: a ticket, and no address,
// which the page could not open.
func (s *server) linkInApp(c *call, provider, purpose string) {
	k := &appLink{ticket: randomText(24), user: c.p.User.ID, session: c.p.SessionID, provider: provider, purpose: purpose, expires: s.now().Add(appLinkTTL)}
	s.signIns.putLink(c.p.Device, k, s.now())
	writeJSON(c.w, http.StatusOK, struct {
		Link     string `json:"link"`
		Provider string `json:"provider"`
	}{k.ticket, provider})
}
