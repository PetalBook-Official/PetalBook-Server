package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	authoidc "github.com/KazuhaHub/authcore/oidc"
	authsaml "github.com/KazuhaHub/authcore/saml"
	crewjamsaml "github.com/crewjam/saml"
	"golang.org/x/oauth2"

	"petalbook.app/server/internal/forge"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// --- OpenID Connect runtime ----------------------------------------------------

// discoveryTransport serves the stored discovery document without asking the
// network, or records the one that comes back.
type discoveryTransport struct {
	base   http.RoundTripper
	url    string
	cached string
	mu     sync.Mutex
	got    string
}

func (t *discoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost {
		// The token endpoint: the access token of a sign-in's code is kept for
		// what the sign-in reads with it (oidcextra.go).
		if c, ok := r.Context().Value(captureKey{}).(*tokenCapture); ok {
			resp, err := t.base.RoundTrip(r)
			if err == nil {
				c.keep(resp)
			}
			return resp, err
		}
	}
	if r.URL.String() == t.url {
		if t.cached != "" {
			return &http.Response{StatusCode: 200, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header:        http.Header{"Content-Type": {"application/json"}},
				Body:          io.NopCloser(strings.NewReader(t.cached)),
				ContentLength: int64(len(t.cached)), Request: r}, nil
		}
		resp, err := t.base.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, metadataLimit+1))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(body) <= metadataLimit {
			t.mu.Lock()
			t.got = string(body)
			t.mu.Unlock()
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		return resp, nil
	}
	return t.base.RoundTrip(r)
}

func (s *Service) discoveryClient(owner, issuer, cached string) (*http.Client, *discoveryTransport) {
	c := *s.httpClientFor(owner)
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	t := &discoveryTransport{base: base, url: strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration", cached: cached}
	c.Transport = t
	return &c, t
}

// buildOIDC makes the library's provider; with a stored discovery document
// nothing is fetched.
func (s *Service) buildOIDC(ctx context.Context, owner string, cfg provCfg, secret, redirect, cached string) (*authoidc.Provider, string, error) {
	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{"profile", "email"}
	}
	client, tr := s.discoveryClient(owner, cfg.Issuer, cached)
	p, err := authoidc.New(context.WithoutCancel(ctx), authoidc.Config{IssuerURL: cfg.Issuer, ClientID: cfg.ClientID, ClientSecret: secret,
		RedirectURL: redirect, Scopes: scopes, HTTPClient: client})
	if err != nil {
		return nil, "", err
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return p, tr.got, nil
}

// discover fetches and checks the discovery document and returns it.
func (s *Service) discover(ctx context.Context, owner string, cfg provCfg, secret, redirect string) (string, error) {
	_, doc, err := s.buildOIDC(ctx, owner, cfg, secret, redirect, "")
	return doc, err
}

// oidcFor returns the provider's client, making it on first use (from the
// stored document, so without the network) and keeping it; after a failure it
// waits a few seconds before trying again.
func (s *Service) oidcFor(ctx context.Context, rt *providerRT) (*authoidc.Provider, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.secretErr != nil {
		return nil, rt.secretErr
	}
	secret, cached := rt.secret, rt.row.Cache
	if rt.row.Template != "" {
		// The addresses are the row's, copied from the template: nothing is
		// discovered.
		cached = templateDoc(rt.cfg)
	}
	if rt.row.Template == TemplateApple {
		// Apple's secret is signed here, and replaced as it nears its end:
		// a new one makes a new client (the state of an attempt under way
		// does not depend on the secret, so it still completes).
		if rt.apple == nil {
			return nil, errors.New("sign in with Apple has no key")
		}
		v, _, err := rt.apple.at(s.now())
		if err != nil {
			return nil, err
		}
		secret = v
	}
	if rt.oidc != nil && secret == rt.oidcSecret {
		return rt.oidc, nil
	}
	if rt.err != nil && s.now().Sub(rt.tried) < 5*time.Second {
		return nil, rt.err
	}
	p, doc, err := s.buildOIDC(ctx, rt.row.Owner, rt.cfg, secret, s.redirectURL(rt), cached)
	rt.tried = s.now()
	if err != nil {
		rt.err = err
		rt.statusOK, rt.statusChecked, rt.statusMessage = false, s.now().UTC(), oidcReason(err)
		return nil, err
	}
	rt.oidc, rt.oidcSecret, rt.err = p, secret, nil
	if doc != "" && rt.row.Template == "" {
		// Reached the provider just now: keep what it said for the next start.
		rt.statusOK, rt.statusChecked, rt.statusMessage = true, s.now().UTC(), ""
		go s.storeDiscovery(rt.row.ID, doc, rt.statusChecked)
	}
	return p, nil
}

func (s *Service) storeDiscovery(id, doc string, at time.Time) {
	if err := store.SetProviderStatus(context.Background(), s.st.Q(), id, true, at, "", doc, false); err != nil {
		s.log.Warn("could not store the discovery document", "provider", id, "error", err)
	}
}

// WarmProviders reaches the OpenID Connect providers that have no stored
// document yet, once, so a wrong issuer shows in the log at start-up. A
// failure is not fatal.
func (s *Service) WarmProviders(ctx context.Context) {
	for _, rt := range s.provs.all() {
		if rt.row.Kind != KindOIDC || !rt.row.Enabled || rt.row.Cache != "" {
			continue
		}
		if _, err := s.oidcFor(ctx, rt); err != nil {
			s.log.Warn("could not reach the OpenID Connect provider yet; will try again at the next sign-in", "provider", rt.row.Slug, "issuer", rt.cfg.Issuer, "reason", oidcReason(err))
			continue
		}
		s.log.Info("OpenID Connect provider ready", "provider", rt.row.Slug, "issuer", rt.cfg.Issuer)
	}
}

// --- SAML runtime ---------------------------------------------------------------

func (s *Service) samlFor(rt *providerRT) (*authsaml.Provider, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.saml != nil {
		return rt.saml, nil
	}
	if rt.secretErr != nil {
		return nil, rt.secretErr
	}
	meta, err := parseIDPMetadata(rt.row.Cache)
	if err != nil {
		return nil, err
	}
	key, cert, err := parseSAMLKey(rt.secret, rt.cfg.Certificate)
	if err != nil {
		return nil, err
	}
	entity, acs, _ := s.samlURLs(rt.row)
	if rt.cfg.EntityID != "" {
		entity = rt.cfg.EntityID
	}
	p, err := authsaml.New(authsaml.Config{EntityID: entity, ACSURL: acs, Key: key, Certificate: cert, SignAuthnRequests: rt.cfg.SignRequests,
		IDPMetadata: meta, AllowIDPInitiated: rt.cfg.AllowIDPInitiated, NameIDFormat: crewjamsaml.NameIDFormat(rt.cfg.NameIDFormat),
		ReplayCache: s.replay, StrictAttributes: true, Clock: s.now})
	if err != nil {
		return nil, err
	}
	rt.saml, rt.samlMeta = p, meta
	return p, nil
}

// SAMLMetadata is the service provider metadata of a provider (served even
// when the provider is not enabled yet).
func (s *Service) SAMLMetadata(slug string) ([]byte, error) {
	rt := s.provs.get(slug)
	if rt == nil || rt.row.Kind != KindSAML {
		return nil, errf(NotFound, "No such provider.")
	}
	p, err := s.samlFor(rt)
	if err != nil {
		return nil, errf(Unavailable, "The provider's metadata is not available.")
	}
	// Only the signing key is offered: encrypted assertions are not supported
	// (and are refused), and a provider that is shown an encryption key uses it.
	// The signing certificate is always listed: it signs the logout requests too,
	// not only the sign-in requests (5.10).
	md := p.Metadata()
	slo := s.samlSLOURL(rt.row)
	for i := range md.SPSSODescriptors {
		var keep []crewjamsaml.KeyDescriptor
		if cur, ok := nextKeyDescriptor(rt.cfg.Certificate); ok {
			keep = append(keep, cur)
		}
		// While the signing key is being rotated the next certificate is
		// published beside the current one.
		if next, ok := nextKeyDescriptor(rt.cfg.NextCertificate); ok {
			keep = append(keep, next)
		}
		md.SPSSODescriptors[i].KeyDescriptors = keep
		md.SPSSODescriptors[i].SingleLogoutServices = []crewjamsaml.Endpoint{
			{Binding: crewjamsaml.HTTPRedirectBinding, Location: slo},
			{Binding: crewjamsaml.HTTPPostBinding, Location: slo},
		}
	}
	return xml.MarshalIndent(md, "", "  ")
}

// --- starting ------------------------------------------------------------------

// BeginParams is a request to start a sign-in.
type BeginParams struct {
	Intent string // login (default), setup, invite, link, verify or reverify
	// Purpose is what the session verifies itself for, for reverify (ReverifySignInBegin).
	Purpose string
	Token   string
	Return  string
	// User is the signed-in user, for link.
	User *store.User
	// LoginHint is the address the person gave (the sign-in page after a
	// session ended, or the address typed first, 3.6 d4). An OpenID Connect
	// provider gets it as `login_hint`, a SAML provider whose NameID is the
	// address as the request's Subject; GitHub has no such parameter.
	LoginHint string
	// For the intent verify (3.7): a signed-in person proves themselves to an
	// organisation through its single sign-on, without signing out. Session is
	// the id of the session that asks (for link too), Tenant the organisation, Member whether
	// the person has an active membership of it (the caller's cached subject).
	Session, Tenant string
	Member          bool
	// Scoped says the session that asks is for one organisation only
	// (ScopedTo): it starts a sign-in or a verification and nothing else.
	Scoped bool
	// App is set for the sign-in, the verification or the link of an app.
	App *AppBegin
}

// plausibleHint says whether a login hint is sent at all: one line of at most
// 254 bytes (the longest address), for OpenID Connect and SAML alike.
func plausibleHint(hint string) bool {
	return hint != "" && len(hint) <= 254 && !strings.ContainsFunc(hint, unicode.IsControl)
}

// withLoginHint adds `login_hint` to an authorization address, if the hint is
// plausible. Anything else leaves the address as it is.
func withLoginHint(authURL, hint string) string {
	if !plausibleHint(hint) {
		return authURL
	}
	u, err := url.Parse(authURL)
	if err != nil {
		return authURL
	}
	q := u.Query()
	q.Set("login_hint", hint)
	u.RawQuery = q.Encode()
	return u.String()
}

// withParam sets one parameter of an authorization address.
func withParam(authURL, k, v string) string {
	u, err := url.Parse(authURL)
	if err != nil {
		return authURL
	}
	q := u.Query()
	q.Set(k, v)
	u.RawQuery = q.Encode()
	return u.String()
}

// TakesFormPost says whether the site provider with the slug answers by a
// form posted to its callback (Apple): only then is that post taken.
func (s *Service) TakesFormPost(slug string) bool {
	rt := s.provs.get(slug)
	return rt != nil && rt.row.Kind == KindOIDC && rt.cfg.ResponseMode == "form_post"
}

// KeepFormPost keeps what a provider posted beside its answer (Apple's user
// field: the name, at the first sign-in only) with the attempt of the state,
// to be read when the callback takes it. Only the name is kept; the address
// in it is not (the ID token says which one is the person's). Nothing of it
// goes into the address the browser is sent on to.
func (s *Service) KeepFormPost(slug, state, user string) {
	if !s.TakesFormPost(slug) || state == "" {
		return
	}
	if name := appleUserName(user); name != "" {
		s.pending.noteFormName(slug, state, clip(name, 100))
	}
}

// BeginResult is where to send the browser and the cookie that ties the
// attempt to it.
type BeginResult struct {
	URL    string
	Slug   string
	Cookie *http.Cookie
	// Binding is set too for a SAML link: the host-only cookie that ties the
	// attempt to the signed-in browser.
	Binding *http.Cookie
	// Name is what the provider is called. Asks says, of an attempt with AppBegin.Ask, that
	// the provider asks the person; else the caller has to, before the browser goes to URL.
	Name string
	Asks bool
}

func (s *Service) ssoCookie(binding string) *http.Cookie {
	return s.newCookie(s.SSOCookieName(), binding, int(pendingTTL/time.Second))
}

// SSOCookieName is the binding cookie of OpenID Connect and GitHub attempts,
// with the same prefix rule as the session cookie.
func (s *Service) SSOCookieName() string { return s.cookieName("petalbook_oidc") }

// ClearSSOCookie removes the binding cookie.
func (s *Service) ClearSSOCookie() *http.Cookie { return s.newCookie(s.SSOCookieName(), "", -1) }

// samlCookieName is __Secure-petalbook_saml_<slug>: the post to the ACS comes
// from the identity provider's site, so the cookie needs SameSite=None.
func samlCookieName(slug string) string { return "__Secure-petalbook_saml_" + slug }

func (s *Service) samlCookie(slug, binding string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: samlCookieName(slug), Value: binding, Path: "/api/auth/saml/" + slug + "/acs", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode}
}

// samlLinkCookie is __Host-petalbook_saml_link_<slug>, set when a signed-in
// user starts linking a SAML identity. The attempt cookie is __Secure-, which a
// sibling subdomain can set; a __Host- cookie it cannot, so the ACS knows the
// post comes from the browser that asked. The post is cross-site: SameSite=None.
func (s *Service) samlLinkCookie(slug, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: "__Host-petalbook_saml_link_" + slug, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode}
}

// SAMLCookieName is the cookie name of a provider's attempts.
func SAMLCookieName(slug string) string { return samlCookieName(slug) }

// LinkBegin starts linking the signed-in user to an account at a provider (by
// the provider's id; a site provider's id is its slug). A tenant's provider
// links only its own tenant's people (3.6 d3); session is the id of the session
// that asks, which must still live at the end. A provider the person may not
// use is answered as one that is not there.
func (s *Service) LinkBegin(ctx context.Context, providerID string, u *store.User, session, ret, ip string) (*BeginResult, error) {
	rt := s.provs.getID(providerID)
	if rt == nil || !s.signInOn(ctx, rt) {
		return nil, errf(NotFound, "Single sign-on is not configured.")
	}
	if err := s.mayUse(ctx, rt, *u); err != nil {
		var se *ssoError
		if errors.As(err, &se) {
			return nil, errf(NotFound, "Single sign-on is not configured.")
		}
		return nil, err
	}
	return s.SSOBegin(ctx, rt.row.Kind, rt.row.Slug, BeginParams{Intent: "link", Return: ret, User: u, Session: session}, ip)
}

// SSOBegin starts a sign-in with a provider.
func (s *Service) SSOBegin(ctx context.Context, kind, slug string, p BeginParams, ip string) (*BeginResult, error) {
	rt := s.provs.get(slug)
	if rt == nil || rt.row.Kind != kind {
		return nil, errf(NotFound, "Single sign-on is not configured.")
	}
	res, err := s.ssoBegin(ctx, rt, p, ip)
	if err != nil {
		return nil, err
	}
	res.Name = rt.row.Name
	if p.App != nil && p.App.Ask {
		res.URL, res.Asks = asking(res.URL)
	}
	return res, nil
}

func (s *Service) ssoBegin(ctx context.Context, rt *providerRT, p BeginParams, ip string) (*BeginResult, error) {
	kind := rt.row.Kind
	e, err := s.attemptOf(ctx, rt, p, ip)
	if err != nil {
		return nil, err
	}
	p.Intent = e.intent
	unavailable := func(err error) error {
		s.log.Error("sign-in provider unavailable", "provider", rt.row.Slug, "kind", kind, "reason", providerReason(err))
		return errf(Unavailable, "The single sign-on provider cannot be reached right now.")
	}
	switch kind {
	case KindOIDC:
		var az authoidc.Authorization
		if multiTenant(rt.cfg.Issuer) {
			tf, err := s.tenantFlowFor(rt)
			if err != nil {
				return nil, unavailable(err)
			}
			if az, err = tf.begin(); err != nil {
				return nil, unavailable(err)
			}
		} else {
			prov, err := s.oidcFor(ctx, rt)
			if err != nil {
				return nil, unavailable(err)
			}
			if az, err = prov.Begin(); err != nil {
				return nil, unavailable(err)
			}
		}
		e.state, e.stateValue = az.State, az.State.Value
		u := withLoginHint(az.URL, p.LoginHint)
		if p.App != nil {
			e.stateValue += ofApp(p.App.Platform)
			u = withParam(u, "state", e.stateValue)
		}
		if rt.cfg.ResponseMode == "form_post" {
			// Apple posts its answer (it must, when the name or the address
			// is asked for); the post is turned back into the callback here.
			u = withParam(u, "response_mode", "form_post")
		}
		if p.Intent == "reverify" && askAgain(rt) {
			u = withParam(withParam(u, "prompt", "login"), "max_age", "0")
		}
		return &BeginResult{Slug: rt.row.Slug, URL: u, Cookie: s.attemptCookie(p.App, s.pending.put(e))}, nil
	case KindGitHub:
		if rt.secretErr != nil {
			return nil, unavailable(rt.secretErr)
		}
		e.stateValue, e.verifier = randomToken(), oauth2.GenerateVerifier()
		if p.App != nil {
			e.stateValue += ofApp(p.App.Platform)
		}
		cfg := s.githubOAuth(rt, p.Intent == "test")
		return &BeginResult{Slug: rt.row.Slug, URL: cfg.AuthCodeURL(e.stateValue, oauth2.S256ChallengeOption(e.verifier)), Cookie: s.attemptCookie(p.App, s.pending.put(e))}, nil
	case KindOAuth2:
		if rt.secretErr != nil || rt.cfg.OAuth2 == nil {
			return nil, unavailable(errors.New("the provider's client secret or settings are unreadable"))
		}
		e.stateValue, e.verifier = randomToken(), oauth2.GenerateVerifier()
		if p.App != nil {
			e.stateValue += ofApp(p.App.Platform)
		}
		cfg := s.oauth2Config(rt)
		return &BeginResult{Slug: rt.row.Slug, URL: cfg.AuthCodeURL(e.stateValue, oauth2.S256ChallengeOption(e.verifier)), Cookie: s.attemptCookie(p.App, s.pending.put(e))}, nil
	case KindSAML:
		prov, err := s.samlFor(rt)
		if err != nil {
			return nil, unavailable(err)
		}
		binding := randomToken()
		if p.App != nil {
			binding += ofApp(p.App.Platform)
		}
		// The address goes as the request's Subject only to a provider whose
		// NameID is the address (emailAddress): an identity provider that
		// honours a Subject authenticates that subject alone (3.6 d4).
		var opts authsaml.AuthnOptions
		if plausibleHint(p.LoginHint) && rt.cfg.NameIDFormat == string(crewjamsaml.EmailAddressNameIDFormat) {
			opts.SubjectHint = p.LoginHint
		}
		req, err := prov.NewAuthnRequestWith(binding, opts)
		if err != nil {
			return nil, unavailable(err)
		}
		e.samlID = req.ID
		out := &BeginResult{Slug: rt.row.Slug, URL: req.RedirectURL, Cookie: s.samlAttemptCookie(p.App, rt.row.Slug, binding, int(pendingTTL/time.Second))}
		if tiedToBrowser(e.intent) {
			tie := randomToken()
			e.linkBinding = hashToken(tie)
			out.Binding = s.samlLinkCookie(rt.row.Slug, tie, int(pendingTTL/time.Second))
		}
		s.pending.putAs(binding, e)
		return out, nil
	}
	return nil, errf(NotFound, "Single sign-on is not configured.")
}

// attemptOf checks what a provider is asked for, whoever asks it (the browser that is sent
// there, or an app that shows the provider's own sheet), and gives the attempt.
func (s *Service) attemptOf(ctx context.Context, rt *providerRT, p BeginParams, ip string) (e pendingEntry, err error) {
	// A session for one organisation only links nothing to the account and
	// begins nothing else in its name: a link made from it would sign in to the
	// whole account afterwards. Refused where the attempt would start, so no
	// attempt of such a session exists for a callback to finish (a SAML answer
	// comes without the session's cookie, and could not ask again).
	if p.Scoped && p.Intent != "" && p.Intent != "login" && p.Intent != "verify" {
		return e, Gate{Code: GateScoped}.Error()
	}
	// A provider that is off answers only the test an administrator runs on
	// it; so does a tenant's whose tenant lost features.ownSso or its domains.
	if p.Intent != "test" && !s.signInOn(ctx, rt) {
		return e, errf(NotFound, "Single sign-on is not configured.")
	}
	// A tenant's own provider makes no first administrator of the server.
	if p.Intent == "setup" && rt.row.Owner != store.ProviderSite {
		return e, errf(NotFound, "Single sign-on is not configured.")
	}
	switch p.Intent {
	case "":
		p.Intent = "login"
	case "login", "setup", "invite":
	case "test":
		if p.User == nil {
			return e, errf(Unauthenticated, "Sign in to test a provider.")
		}
	case "verify":
		// Answered as a provider that is not there for anyone it is not for:
		// nothing is told of an organisation or of its providers.
		if p.User == nil || p.Session == "" && p.App == nil {
			return e, errf(Unauthenticated, "Sign in to continue.")
		}
		if p.Tenant == "" || p.Tenant == store.DefaultTenantID || p.User.IsSiteAdmin() || !p.Member || s.st.TenantDisabled(p.Tenant) || !s.provesTenant(ctx, rt.row.ID, p.Tenant) {
			return e, errf(NotFound, "Single sign-on is not configured.")
		}
	case "link":
		if p.User == nil || p.Session == "" {
			return e, errf(Unauthenticated, "Sign in to link an account.")
		}
		// A link that only connects repositories (the GitHub row's) may be made
		// to sign in too, with the same account.
		if l, err := store.FindUserLink(ctx, s.st.Q(), rt.row.ID, p.User.ID); err == nil {
			// (One an organisation's rule made, scoped, is linked again by the
			// person to make it theirs: ssoLink.)
			if l.SignIn {
				if scoped, err := store.LinkScoped(ctx, s.st.Q(), l.ID); err != nil {
					return e, err
				} else if !scoped {
					return e, errAlreadyLinked
				}
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return e, err
		}
	case "reverify":
		// Only ReverifySignInBegin has a purpose: no request names this intent.
		if p.Purpose == "" || p.User == nil || p.Session == "" {
			return e, errf(Invalid, "Intent is login, setup, invite, link, verify or test.")
		}
		if ok, err := s.providerServes(ctx, p.User.ID, p.Purpose); err != nil {
			return e, err
		} else if !ok {
			return e, errf(NotFound, "Single sign-on is not configured.")
		}
	default:
		return e, errf(Invalid, "Intent is login, setup, invite, link, verify or test.")
	}
	if len(p.Token) > 256 {
		return e, errf(Invalid, "The token is too long.")
	}
	if d, ok := s.starts.Take(ip); !ok {
		return e, retryAfter(d)
	}
	e = pendingEntry{kind: rt.row.Kind, slug: rt.row.Slug, intent: p.Intent, token: p.Token, ret: SafeReturn(p.Return), app: p.App}
	if p.User != nil {
		e.userID = p.User.ID
	}
	switch p.Intent {
	case "link":
		e.sessionID = p.Session
	case "reverify":
		e.sessionID, e.purpose = p.Session, p.Purpose
	case "verify":
		e.sessionID, e.tenant = p.Session, p.Tenant
	}
	return e, nil
}

// --- finishing -------------------------------------------------------------------

// Outcome is how a callback ends: a redirect, but for the attempt of an app that is over.
type Outcome struct {
	// Redirect is "" when nobody waits for the answer (AppFlow).
	Redirect string
	// Code is why it failed, as Redirect says it; "" when it did not.
	Code string
	// Lost is the platform of the app whose attempt it was, when that is over.
	Lost string
	// Session is the cookie value of a new session; "" when none was started.
	Session string
	// Clear lists the cookies to remove: the sign-in is over, whatever the result.
	Clear []*http.Cookie
}

func oneParam(q url.Values, k string) (string, bool) {
	v := q[k]
	if len(v) > 1 {
		return "", false
	}
	if len(v) == 0 {
		return "", true
	}
	return v[0], true
}

// tiedToBrowser says whether an attempt is for something of whoever began it, so that a
// SAML answer, which comes without the session's cookie, needs the binding cookie.
func tiedToBrowser(intent string) bool {
	return intent == "link" || intent == "test" || intent == "verify" || intent == "reverify"
}

func failURL(intent, code string) string {
	if intent == "reverify" {
		return "/settings/security?reverify_error=" + code
	}
	if intent == "verify" {
		// Back in the app, which shows the organisation's verification step
		// again with the reason (its own parameter: ?sso_error= is the sign-in
		// page's and the settings').
		return "/?verify_error=" + code
	}
	base := "/login"
	switch intent {
	case "link":
		base = "/settings"
	case "test":
		base = "/admin/security/providers"
	}
	return base + "?sso_error=" + code
}

// tenantTestPage is where a test sign-in of a tenant's own provider goes back
// to: the organisation console's sign-in tab.
const tenantTestPage = "/admin/settings/signin"

// ssoFailFor is ssoFail for a sign-in refused once its account was found
// (not_allowed): the audit row names the account and its tenant.
func (s *Service) ssoFailFor(kind, slug, intent, code, ip string, u *store.User, clear ...*http.Cookie) Outcome {
	if intent == "test" {
		return Outcome{Redirect: failURL(intent, code), Code: code, Clear: clear}
	}
	s.Audit(AuditEvent{Kind: "login_failed", Tenant: store.DefaultTenantID, User: u.ID, Username: u.Username, IP: ip,
		Detail: map[string]any{"method": kind, "reason": code, "provider": slug}})
	return Outcome{Redirect: failURL(intent, code), Code: code, Clear: clear}
}

// ssoFail is the outcome of a sign-in that did not work, and the audit row for it.
func (s *Service) ssoFail(kind, slug, intent, code, ip string, clear ...*http.Cookie) Outcome {
	// Only a sign-in that was really under way (it has an intent) is written
	// down: anyone can send a callback that matches nothing, and the log is not
	// for them to fill.
	rt := s.provs.get(slug)
	if intent != "" && intent != "test" && rt != nil {
		s.Audit(AuditEvent{Kind: "login_failed", Tenant: auditTenant(rt.row.Owner), IP: ip, Detail: map[string]any{"method": kind, "reason": code, "provider": slug}})
	}
	if intent == "test" && rt != nil && rt.row.Owner != store.ProviderSite {
		return Outcome{Redirect: tenantTestPage + "?sso_error=" + code, Code: code, Clear: clear}
	}
	return Outcome{Redirect: failURL(intent, code), Code: code, Clear: clear}
}

// OIDCComplete finishes a sign-in from the redirect of an OpenID Connect or
// GitHub provider. binding is the value of
// the browser's binding cookie; sessionToken the browser's session cookie (for
// link). It never returns an error: every failure is a redirect to a page that
// can explain it.
func (s *Service) OIDCComplete(ctx context.Context, slug, binding, sessionToken string, q url.Values, ip string) Outcome {
	var e *pendingEntry
	return s.answered(s.oidcComplete(ctx, slug, binding, sessionToken, q, ip, &e), e)
}

// oidcComplete is OIDCComplete; it sets took to the attempt the answer belongs to.
func (s *Service) oidcComplete(ctx context.Context, slug, binding, sessionToken string, q url.Values, ip string, took **pendingEntry) Outcome {
	rt := s.provs.get(slug)
	kind := KindOIDC
	if rt != nil {
		kind = rt.row.Kind
		slug = rt.row.Slug
	}
	clear := []*http.Cookie{s.ClearSSOCookie()}
	if rt == nil || kind == KindSAML {
		return s.ssoFail(kind, slug, "", "provider_unavailable", ip)
	}
	// A provider that is off answers only the test an administrator ran on it.
	off := !s.signInOn(ctx, rt)
	if off && binding == "" {
		return s.ssoFail(kind, slug, "", "provider_unavailable", ip)
	}
	state, ok1 := oneParam(q, "state")
	code, ok2 := oneParam(q, "code")
	idpErr, ok3 := oneParam(q, "error")
	if !ok1 || !ok2 || !ok3 {
		s.log.Warn("sign-in refused: repeated callback parameters")
		return s.ssoFail(kind, slug, "", "idp_error", ip)
	}
	if idpErr != "" {
		// Only the browser that started the attempt can end it.
		intent := ""
		if binding != "" && state != "" {
			if e, res := s.pending.take(binding, state); res == takeOK && e.slug == slug {
				intent, *took = e.intent, e
			}
		}
		if off && intent != "test" {
			return s.ssoFail(kind, slug, "", "provider_unavailable", ip)
		}
		s.log.Warn("sign-in failed at the provider", "provider", slug, "error", sanitizeLog(idpErr))
		if intent == "" {
			return s.ssoFail(kind, slug, "", "idp_error", ip)
		}
		return s.ssoFail(kind, slug, intent, "idp_error", ip, clear...)
	}
	if state == "" || code == "" {
		return s.ssoFail(kind, slug, "", "idp_error", ip)
	}
	if binding == "" {
		return s.ssoFail(kind, slug, "", "expired", ip)
	}
	e, res := s.pending.take(binding, state)
	switch res {
	case takeUnknown:
		s.log.Warn("sign-in refused: unknown, expired or replayed state")
		return s.ssoFail(kind, slug, "", "expired", ip, clear...)
	case takeBinding:
		// The real attempt stays: a forged callback must not cancel it.
		s.log.Warn("sign-in refused: the state does not belong to this browser")
		return s.ssoFail(kind, slug, "", "idp_error", ip)
	}
	*took = e
	if e.app != nil {
		state = strings.TrimSuffix(state, ofApp(e.app.Platform)) // as the library made it
	}
	if e.slug != slug || e.kind != kind {
		return s.ssoFail(kind, slug, e.intent, "expired", ip, clear...)
	}
	if off && e.intent != "test" {
		return s.ssoFail(kind, slug, "", "provider_unavailable", ip, clear...)
	}
	fail := func(code string) Outcome { return s.ssoFail(kind, slug, e.intent, code, ip, clear...) }
	var c claimed
	switch kind {
	case KindOIDC:
		var sub, access, refresh string
		var raw map[string]json.RawMessage
		if multiTenant(rt.cfg.Issuer) {
			tf, err := s.tenantFlowFor(rt)
			if err != nil {
				s.log.Error("OpenID Connect provider unavailable", "provider", slug, "reason", oidcReason(err))
				return fail("provider_unavailable")
			}
			v, err := tf.complete(ctx, state, code, e.state)
			if err != nil {
				reason := oidcReason(err)
				if errors.Is(err, errTenantIssuer) {
					reason = "the token's issuer is not the one of its tenant (tid)"
				}
				s.log.Warn("sign-in failed: the code or ID token was rejected", "provider", slug, "reason", reason)
				return fail("idp_error")
			}
			sub, raw, access = v.subject, v.claims, v.access
		} else {
			prov, err := s.oidcFor(ctx, rt)
			if err != nil {
				s.log.Error("OpenID Connect provider unavailable", "provider", slug, "reason", oidcReason(err))
				return fail("provider_unavailable")
			}
			cctx, capture := withTokenCapture(ctx)
			a, err := prov.Complete(cctx, state, code, e.state)
			if err != nil {
				s.log.Warn("sign-in failed: the code or ID token was rejected", "provider", slug, "reason", oidcReason(err))
				return fail("idp_error")
			}
			if a.Claims(&raw) != nil {
				s.log.Warn("sign-in failed: unusable claims", "provider", slug, "reason", "the claims are not a JSON object")
				return fail("idp_error")
			}
			sub, access, refresh = a.Subject, capture.token(), capture.refreshed()
		}
		var err error
		if c, err = identityFromClaims(rt, sub, raw); err != nil {
			s.log.Warn("sign-in failed: unusable claims", "provider", slug, "reason", err.Error())
			return fail("idp_error")
		}
		if code := s.oidcEnrich(ctx, rt, &c, sub, raw, access); code != "" {
			return fail(code)
		}
		if rt.row.Template == TemplateApple {
			c.apple = appleGrant{client: rt.cfg.ClientID, refresh: refresh}
		}
		if c.name == "" && rt.row.Template == TemplateApple {
			// Apple sends the name once, beside the token (the form's user),
			// kept with the attempt (KeepFormPost), never in an address.
			c.name = e.formName
		}
	case KindGitHub:
		var errCode string
		c, errCode = s.githubClaims(ctx, rt, code, e.verifier, e.intent == "test")
		if errCode != "" {
			return fail(errCode)
		}
	case KindOAuth2:
		var errCode string
		c, errCode = s.oauth2Claims(ctx, rt, code, e.verifier)
		if errCode != "" {
			return fail(errCode)
		}
		// The callback took a while (up to 20s) with the settings it read at
		// its start. An administrator may have changed the provider since (the
		// subject path, the userinfo host): what it read means nothing now, and
		// nothing is linked or made from it. The provider list is in memory:
		// no query, no settings read.
		if cur := s.provs.getID(rt.row.ID); cur == nil || !cur.row.Updated.Equal(rt.row.Updated) {
			s.log.Warn("sign-in refused: the provider changed during the callback", "provider", slug)
			return fail("provider_unavailable")
		}
	}
	return s.finishSSO(ctx, rt, e, c, sessionToken, ip, clear)
}

// SAMLComplete finishes a sign-in from the form the identity provider posted
// to the ACS. r has its body limited already.
func (s *Service) SAMLComplete(ctx context.Context, slug string, r *http.Request, sessionToken, ip string) Outcome {
	var e *pendingEntry
	return s.answered(s.samlComplete(ctx, slug, r, sessionToken, ip, &e), e)
}

// samlComplete is SAMLComplete; it sets took to the attempt the answer belongs to.
func (s *Service) samlComplete(ctx context.Context, slug string, r *http.Request, sessionToken, ip string, took **pendingEntry) Outcome {
	if err := s.allow(ctx, ip); err != nil {
		return Outcome{Redirect: failURL("", "rate_limited"), Code: "rate_limited"}
	}
	rt := s.provs.get(slug)
	if rt == nil || rt.row.Kind != KindSAML {
		return s.ssoFail(KindSAML, slug, "", "provider_unavailable", ip)
	}
	// A provider that is off answers only the test an administrator ran on it.
	off := !s.signInOn(ctx, rt)
	clear := []*http.Cookie{s.samlCookie(slug, "", -1)}
	linkTie := ""
	if ck, err := r.Cookie(s.samlLinkCookie(slug, "", 0).Name); err == nil {
		linkTie = ck.Value
		clear = append(clear, s.samlLinkCookie(slug, "", -1))
	}
	if err := r.ParseForm(); err != nil {
		return s.ssoFail(KindSAML, slug, "", "saml_assertion_rejected", ip)
	}
	relay := r.PostForm.Get("RelayState")
	cookieVal := ""
	if ck, err := r.Cookie(samlCookieName(slug)); err == nil {
		cookieVal = ck.Value
	}
	lost := ""
	if appOf(relay) != "" {
		cookieVal = "" // the browser's own sign-in has no part in it
		held, binding := "", ""
		if ck, err := r.Cookie(samlAppCookieName(slug)); err == nil {
			held, binding, _ = strings.Cut(ck.Value, ".")
		}
		if lost = lostOf(relay, held); ctEqual(binding, relay) {
			cookieVal = binding
			clear[0] = s.samlAppCookie(slug, "", -1)
		}
	}
	if off && cookieVal == "" {
		out := s.ssoFail(KindSAML, slug, "", "provider_unavailable", ip)
		out.Lost = lost
		return out
	}
	prov, err := s.samlFor(rt)
	if err != nil {
		s.log.Error("SAML provider unavailable", "provider", slug, "reason", providerReason(err))
		return s.ssoFail(KindSAML, slug, "", "provider_unavailable", ip)
	}
	var e *pendingEntry
	var ids []string
	switch {
	case cookieVal != "" || relay != "":
		var res takeResult
		if cookieVal == "" {
			out := s.ssoFail(KindSAML, slug, "", "expired", ip)
			out.Lost = lost
			return out
		}
		e, res = s.pending.take(cookieVal, relay)
		switch res {
		case takeUnknown:
			out := s.ssoFail(KindSAML, slug, "", "expired", ip, clear...)
			out.Lost = lost
			return out
		case takeBinding:
			// RelayState is not the cookie: not the browser that started it.
			return s.ssoFail(KindSAML, slug, "", "expired", ip)
		}
		*took = e
		if e.slug != slug || e.kind != KindSAML {
			return s.ssoFail(KindSAML, slug, "", "expired", ip, clear...)
		}
		// A link or a test is answered only in the browser that started it.
		if tiedToBrowser(e.intent) && (e.linkBinding == "" || linkTie == "" || !ctEqual(hashToken(linkTie), e.linkBinding)) {
			return s.ssoFail(KindSAML, slug, e.intent, "expired", ip, clear...)
		}
		ids = []string{e.samlID}
	case rt.cfg.AllowIDPInitiated:
		e = &pendingEntry{kind: KindSAML, slug: slug, intent: "login", ret: "/"}
	default:
		return s.ssoFail(KindSAML, slug, "", "expired", ip)
	}
	if off && e.intent != "test" {
		return s.ssoFail(KindSAML, slug, "", "provider_unavailable", ip, clear...)
	}
	fail := func(code string) Outcome { return s.ssoFail(KindSAML, slug, e.intent, code, ip, clear...) }
	_, acs, _ := s.samlURLs(rt.row)
	acsURL, _ := url.Parse(acs)
	r2 := r.Clone(ctx)
	r2.URL = acsURL
	a, err := prov.ValidateResponse(ctx, r2, ids)
	if err != nil && samlCode(err) == "saml_assertion_rejected" {
		// A signature that does not verify may be the identity provider's key
		// changed: a provider set up from a metadata address reads it again (at
		// most once a minute) and the response is checked once more.
		if rt2, prov2 := s.refetchedSAML(ctx, rt); prov2 != nil {
			rt, prov = rt2, prov2
			a, err = prov.ValidateResponse(ctx, r2, ids)
		}
	}
	if err != nil {
		code := samlCode(err)
		s.log.Warn("SAML response refused", "provider", slug, "code", code, "reason", sanitizeLog(err.Error()))
		return fail(code)
	}
	if a.IsTransient() {
		return fail("saml_transient_nameid")
	}
	if strings.TrimSpace(a.NameID) == "" {
		return fail("saml_no_nameid")
	}
	if a.Issuer != "" && a.Issuer != rt.cfg.IDPEntityID {
		return fail("saml_assertion_rejected")
	}
	c, err := samlClaims(rt, a)
	if errors.Is(err, errSAMLNoEmail) {
		return fail("saml_no_email")
	} else if err != nil {
		return fail("saml_assertion_rejected")
	}
	c.samlSess = samlSessionOf(a)
	return s.finishSSO(ctx, rt, e, c, sessionToken, ip, clear)
}

func samlCode(err error) string {
	switch {
	case errors.Is(err, authsaml.ErrMissingDestination), errors.Is(err, authsaml.ErrDestinationMismatch):
		return "saml_destination"
	case errors.Is(err, authsaml.ErrWeakSignatureAlgorithm):
		return "saml_weak_signature"
	case errors.Is(err, authsaml.ErrEncryptedAssertionNotAllowed):
		return "saml_encrypted"
	case errors.Is(err, authsaml.ErrReplayed):
		return "saml_replay"
	case errors.Is(err, authsaml.ErrTooManyAssertions):
		return "saml_multiple_assertions"
	case errors.Is(err, authsaml.ErrDuplicateAttribute):
		return "saml_attributes"
	case errors.Is(err, authsaml.ErrReplayCacheFull):
		return "internal"
	}
	return "saml_assertion_rejected"
}

// errSAMLNoEmail: the assertion carries no address: neither in the attribute the
// provider names for it nor, with a NameID in the emailAddress format, as the NameID.
var errSAMLNoEmail = errors.New("the assertion has no email address")

// samlNameIDEmail is the NameID format that says the NameID is an address.
const samlNameIDEmail = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"

func looksLikeEmail(v string) bool {
	i := strings.IndexByte(v, '@')
	return i > 0 && i < len(v)-1 && strings.Count(v, "@") == 1
}

func samlClaims(rt *providerRT, a *authsaml.Assertion) (claimed, error) {
	sub := strings.TrimSpace(a.NameID)
	if len(sub) > 255 || !utf8.ValidString(sub) || strings.ContainsFunc(sub, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return claimed{}, errors.New("the NameID is not usable")
	}
	at := rt.cfg.Attributes
	attr := func(name string) string {
		if name == "" {
			return ""
		}
		return clip(a.Attribute(name), 254)
	}
	// The address is the account's UPN, so it is required: from the attribute
	// the provider names (mail by default), else the NameID, only when its
	// format says it is an address. The NameID itself is the subject either way
	// and need not be the address (a persistent one is recommended: an address
	// can change).
	emailAttr := at.Email
	if emailAttr == "" {
		emailAttr = samlDefaultEmailAttr
	}
	email := attr(emailAttr)
	if !looksLikeEmail(email) {
		email = ""
		if a.NameIDFormat == samlNameIDEmail && looksLikeEmail(sub) {
			email = clip(sub, 254)
		}
	}
	if email == "" {
		return claimed{}, errSAMLNoEmail
	}
	c := claimed{subject: sub, name: attr(at.Name), email: email, src: emailSource{template: tmplSAML}}
	c.labelOverride = email
	if g, on := rt.groupsRead(); on {
		c.groups = samlGroupClaim(g, a.Attributes)
	}
	return c, nil
}

// --- who signed in -----------------------------------------------------------------

// claimed is the verified identity and what the provider says about it.
type claimed struct {
	// subject is the account's id at the provider (the OIDC sub, the SAML
	// NameID, the GitHub user id). With the provider's own id it is all that
	// finds the account: the issuer plays no part.
	subject string
	name    string
	// preferred is what the provider calls the person (preferred_username, a
	// login): shown as the label of an identity without an address, and never
	// made into the username.
	preferred string
	email     string
	// src is what the sign-in said that the trust rules read; finishSSO adds
	// what the provider's configuration says (trustSource).
	src emailSource
	// emailVerified: the sign-in vouches for the address (trustsEmail).
	emailVerified bool
	// providerID is the id of the provider the sign-in went through.
	providerID string
	// provider is the slug of the provider (verified_by of an address it
	// vouched for).
	provider string
	// labelOverride, when set, is the label shown for the identity.
	labelOverride string
	// groups is what the sign-in said about the person's groups (3.2).
	groups groupClaim
	// samlSess is what a SAML sign-in recorded of its assertion, for single logout.
	samlSess *store.SAMLSession
	// apple is the token Apple gave with the sign-in, and tokens what a link made of it holds.
	apple  appleGrant
	tokens string
	// unresolved are the configured paths of a plain OAuth 2.0 provider that
	// found nothing in the userinfo answer (a test sign-in tells them).
	unresolved []string
}

func (c claimed) label() string {
	if c.labelOverride != "" {
		return c.labelOverride
	}
	if c.email != "" {
		return c.email
	}
	return c.preferred
}

func (c claimed) params() *IdentityParams {
	return &IdentityParams{ProviderID: c.providerID, Subject: c.subject, Label: c.label(), Email: c.email, EmailTrusted: c.emailVerified, Tokens: c.tokens}
}

// identityFromClaims reads who signed in from a verified ID token's subject
// and claims.
func identityFromClaims(rt *providerRT, subject string, raw map[string]json.RawMessage) (claimed, error) {
	if raw == nil {
		return claimed{}, errors.New("the claims are not a JSON object")
	}
	str := func(k string) string {
		var v string
		if json.Unmarshal(raw[k], &v) != nil {
			return ""
		}
		return v
	}
	verified := false
	var vb bool
	if json.Unmarshal(raw["email_verified"], &vb) == nil {
		verified = vb
	} else if str("email_verified") == "true" {
		verified = true
	}
	sub := strings.TrimSpace(subject)
	if sub == "" || len(sub) > 255 || !utf8.ValidString(sub) || strings.ContainsFunc(sub, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return claimed{}, errors.New("the sub claim is empty or not usable")
	}
	// The token's issuer was checked against the configured one (a
	// multi-tenant provider's against its tid); the account is found by the
	// provider's id and sub, not by the issuer.
	email := clip(str("email"), 254)
	c := claimed{subject: sub, name: str("name"), preferred: str("preferred_username"), email: email,
		src: emailSource{template: trustTemplate(rt.row), verified: verified, claims: raw}}
	if rt.row.Template == TemplateApple {
		c.src.relay = isAppleRelay(email) || claimTrue(raw, "is_private_email")
	}
	if g, on := rt.groupsRead(); on {
		c.groups = oidcGroupClaim(g, raw)
	}
	return c, nil
}

func clip(s string, n int) string {
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "")
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// ssoError is a sign-in refused with an sso_error code; user is the account
// it found, when it found one (its audit row names it).
type ssoError struct {
	code string
	user *store.User
}

func (e *ssoError) Error() string { return e.code }

func ssoErr(code string) error { return &ssoError{code: code} }

// notAllowed is the refusal of a sign-in through a provider the account may
// not use (mayUse): sso_error=not_allowed, audited with the account.
func notAllowed(u *store.User) error { return &ssoError{code: "not_allowed", user: u} }

// finishSSO turns a verified identity into what the intent asked for and ends
// the attempt with a redirect.
func (s *Service) finishSSO(ctx context.Context, rt *providerRT, e *pendingEntry, c claimed, sessionToken, ip string, clear []*http.Cookie) Outcome {
	kind, slug := rt.row.Kind, rt.row.Slug
	c.provider, c.providerID = slug, rt.row.ID
	if e.app != nil && !e.app.redeemed {
		return Outcome{Redirect: e.app.Flow.Answer(s.redeemer(rt, *e, c), ""), Clear: clear}
	}
	c.emailVerified = trustsEmail(s.trustSource(ctx, rt, c.src, c.email))
	c.tokens = s.withAppleGrant(rt, "", c.apple)
	var user *store.User
	var created bool
	var link *store.Link // the link that signed in, to record its use
	var err error
	// The groups allowlist is asked at every sign-in, not only when an
	// account is made: who the identity provider takes out of the groups
	// signs in no more.
	if (e.intent == "login" || e.intent == "invite") && !rt.allowedByGroups(c.groups) {
		return s.ssoFail(kind, slug, e.intent, "not_allowed", ip, clear...)
	}
	switch e.intent {
	case "login":
		if err = s.sameAgain(ctx, rt, e, c); err == nil {
			user, created, link, err = s.ssoLogin(ctx, rt, c, ip)
		}
	case "setup":
		user, err = s.ssoSetup(ctx, c, e.token)
		created = true
	case "invite":
		user, err = s.ssoInvite(ctx, rt, c, e.token, ip)
		created = true
	case "link":
		err = s.ssoLink(ctx, rt, c, e, sessionToken, ip)
	case "verify":
		err = s.ssoVerify(ctx, rt, e, c, sessionToken, ip)
	case "reverify":
		err = s.ssoReverify(ctx, rt, c, e, sessionToken, ip)
	case "test":
		// Nothing is made, linked or signed in: what the provider said is kept
		// for the administrator who asked, to read once.
		s.keepTest(e.userID, rt.row.ID, c)
		return Outcome{Redirect: e.ret, Clear: clear}
	}
	if err != nil {
		var sw *ssoWaiting
		if errors.As(err, &sw) {
			// A request to join waits for the organisation's administrators: no
			// session, and the waiting page by the request's token (in the fragment).
			return Outcome{Redirect: "/register/waiting#" + sw.token, Code: "join_waiting", Clear: clear}
		}
		var se *ssoError
		if errors.As(err, &se) {
			if se.user != nil {
				return s.ssoFailFor(kind, slug, e.intent, se.code, ip, se.user, clear...)
			}
			return s.ssoFail(kind, slug, e.intent, se.code, ip, clear...)
		}
		s.log.Error("sign-in failed", "error", err)
		return s.ssoFail(kind, slug, e.intent, "internal", ip, clear...)
	}
	out := Outcome{Redirect: e.ret, Clear: clear}
	switch e.intent {
	case "link":
		s.syncGroups(ctx, rt, e.userID, "", ip, c.groups)
		return out // the session stays as it is
	case "verify":
		return out // the same session, with the organisation's proof
	case "reverify":
		return out // the same session, verified
	case "login", "invite":
		// A restricted sign-in changes nothing: the groups of the identity provider are not applied.
		if !user.Disabled {
			s.syncGroups(ctx, rt, user.ID, user.Username, ip, c.groups)
			if err := s.syncAdminRole(ctx, rt, user, ip, c.groups); err != nil {
				s.log.Error("could not apply the administrator groups of a sign-in", "provider", slug, "user", user.ID, "error", err)
			}
		}
		// What the sync changed is asked again before a session starts: a
		// tenant's provider never signs in an account that holds a site key.
		if rt.row.Owner != store.ProviderSite {
			if err := s.mayUse(ctx, rt, *user); err != nil {
				var se *ssoError
				if errors.As(err, &se) && se.user != nil {
					return s.ssoFailFor(kind, slug, e.intent, se.code, ip, se.user, clear...)
				}
				s.log.Error("sign-in failed", "error", err)
				return s.ssoFail(kind, slug, e.intent, "internal", ip, clear...)
			}
		}
	}
	// A link an organisation's own single sign-on made by its domain rule is not the person's
	// own: its sessions are for that organisation only (ssoautolink.go).
	only := ""
	if link != nil && rt.row.Owner != store.ProviderSite {
		scoped, err := store.LinkScoped(ctx, s.st.Q(), link.ID)
		if err != nil {
			s.log.Error("could not read a link", "error", err)
			return s.ssoFail(kind, slug, e.intent, "internal", ip, clear...)
		}
		if scoped {
			only = rt.row.Owner
		}
	}
	// A disabled account's sign-in is a restricted session for the person themselves: a link made scoped by an
	// organisation's domain rule is for that organisation only, and is refused as a disabled account is.
	restricted := user.Disabled
	if restricted && (only != "" || !s.disabledDataOn(ctx)) {
		return s.ssoFailFor(kind, slug, e.intent, "disabled", ip, user, clear...)
	}
	var tok string
	ctx, note := noteLater(ctx)
	if only != "" {
		tok, err = s.issueScopedSession(ctx, user.ID, "sso:"+slug, only)
	} else if restricted {
		tok, err = s.issueSession(withRestricted(ctx), user.ID, false, "sso:"+slug)
	} else {
		tok, err = s.issueSession(ctx, user.ID, false, "sso:"+slug)
	}
	if err == nil && c.samlSess != nil {
		// What single logout finds the session by, written with it: a session
		// the identity provider could not end is not kept.
		x := *c.samlSess
		x.SessionID, x.ProviderID = hashToken(tok), rt.row.ID
		if err = store.InsertSAMLSession(ctx, s.st.Q(), x); err != nil {
			s.endSession(ctx, x.SessionID, "", "")
		}
	}
	if err != nil {
		s.log.Error("could not start a session", "error", err)
		return s.ssoFail(kind, slug, e.intent, "internal", ip, clear...)
	}
	out.Session = tok
	note()
	// The use is recorded once the sign-in is through every check: a refused one leaves the time alone.
	if link != nil && !restricted {
		if err := store.TouchLink(ctx, s.st.Q(), link, c.email, c.emailVerified, c.label(), s.withAppleGrant(rt, link.Tokens, c.apple), s.now()); err != nil {
			s.log.Warn("could not record the sign-in on its linked account", "provider", slug, "error", err)
		}
	}
	s.log.Info("signed in", "user", user.ID, "method", kind, "provider", slug)
	s.Audit(stamped(ctx, AuditEvent{Kind: "login", Tenant: store.DefaultTenantID, Actor: user.ID, User: user.ID, Username: user.Username, IP: ip, Detail: ssoSignInDetail(kind, slug, created, restricted)}))
	return out
}

// ssoLogin finds the account of the identity (or makes one); link is the link used, when there was one.
func (s *Service) ssoLogin(ctx context.Context, rt *providerRT, c claimed, ip string) (*store.User, bool, *store.Link, error) {
	ident, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, c.subject)
	switch {
	case err == nil && !ident.SignIn:
		// The account is connected for repositories only: signing in with it was
		// never turned on, by the person, for this link ("use to sign in").
		return nil, false, nil, ssoErr("not_for_signin")
	case err == nil:
		u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), ident.UserID) // a link signs in to its account, whatever tenant
		if errors.Is(err, store.ErrNotFound) {
			// The person is in the recycle bin (their identities stay attached,
			// unusable): refused, not made a new account by the registration mode.
			return nil, false, nil, ssoErr("disabled")
		}
		if err != nil {
			return nil, false, nil, err
		}
		// A disabled account is refused, unless the site lets it sign in to its account data (restricted.go): the
		// identity provider's answer is then the proof, and finishSSO makes a restricted session.
		if u.Disabled && !s.disabledDataOn(ctx) {
			return nil, false, nil, ssoErr("disabled")
		}
		// The link row is not trusted to keep to the provider's tenant: the
		// account it names is asked again (a row written across tenants
		// signs nobody in), as is everything else the provider may reach.
		if err := s.mayUse(ctx, rt, *u); err != nil {
			return nil, false, nil, err
		}
		return u, false, ident, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, nil, err
	}
	// Nobody has this identity. It is never attached to an account by its
	// address: an address the sign-in vouches for that another account holds
	// verified (store.EmailRow.Holds: a tenant administrator's mark alone does
	// not count) sends the person to sign in to that account and link the
	// provider there (email_in_use). Making an account is opt-in, and never
	// the first: that is the administrator's, made with the setup token.
	if e, err := s.cleanEmailFor(ctx, c.email); err == nil && e != "" && c.emailVerified && matchesByAddress(c.src) {
		row, err := store.EmailOwner(ctx, s.st.Q(), e)
		switch {
		case err == nil:
			// An account an administrator made for this tenant's SSO waits for
			// this very sign-in (claimWaiting says when it is the one). Its
			// address is never taken from it, nor made a second account's:
			// whoever else vouches for it signs in to that account instead.
			if u, ok, err := s.claimWaiting(ctx, rt, c, e, row, ip); err != nil {
				return nil, false, nil, err
			} else if ok {
				return u, false, nil, nil
			}
			// An organisation's own single sign-on signs in to an existing personal
			// account by its domain rule (ssoautolink.go): a link made scoped, a
			// session for that organisation only.
			if u, l, err := s.autoLink(ctx, rt, c, e, row, ip); err != nil {
				return nil, false, nil, err
			} else if u != nil {
				return u, false, l, nil
			}
			if row.Holds() {
				return nil, false, nil, ssoErr("email_in_use")
			}
			// Kept for a waiting account only while its own tenant can still
			// vouch for the address (a verified domain of it, or routed to it):
			// once the domain lapses or moves, it is an ordinary unverified
			// holder's, and the address must not stay locked for nothing.
			if tenant, err := store.AwaitingSSO(ctx, s.st.Q(), row.UserID); err != nil {
				return nil, false, nil, err
			} else if tenant != "" && s.ssoCanVouch(ctx, tenant, e) {
				return nil, false, nil, ssoErr("email_in_use")
			}
		case !errors.Is(err, store.ErrNotFound):
			return nil, false, nil, err
		}
	}
	if noUsers, _ := s.SetupOpen(ctx); noUsers {
		return nil, false, nil, ssoErr("no_account") // the first account is the administrator's, by the setup token
	}
	// Whether a sign-in makes an account is the registration mode of the tenant
	// it would land in. An address the sign-in vouches for, on a domain that
	// joins people to a tenant, lands there and makes the account as that
	// domain's join mode says (3.6 d5): the organisation's own opt-in, which
	// works under open and invite, and is off under closed. Only the site's
	// social providers join, whose accounts are anyone's.
	if rt.row.Owner == store.ProviderSite && rt.row.Class == ClassSocial && c.emailVerified {
		if e, err := s.cleanEmailFor(ctx, c.email); err == nil && e != "" {
			if jt, jd, jm, ok := s.joinOf(ctx, e); ok && s.RegistrationMode(ctx, jt) != settings.RegClosed {
				u, created, err := s.socialJoin(ctx, rt, c, e, jt, jd, jm, ip)
				return u, created, nil, err
			}
		}
	}
	// Else the provider's target tenant: a tenant's own provider lands in that
	// tenant, a site provider in its jit tenant, or in the default tenant (the
	// site's value).
	tenant := rt.row.TenantID
	if rt.row.Owner != store.ProviderSite {
		tenant = rt.row.Owner
	}
	if tenant == "" {
		tenant = store.DefaultTenantID
	}
	if s.st.TenantDisabled(tenant) { // the provider's tenant was disabled after it was set up
		return nil, false, nil, ssoErr("no_account")
	}
	if !s.tenantMayUse(ctx, rt, tenant) {
		return nil, false, nil, ssoErr("not_allowed")
	}
	switch s.RegistrationMode(ctx, tenant) {
	case settings.RegOpen:
	case settings.RegInvite:
		return nil, false, nil, ssoErr("invite_required")
	default:
		return nil, false, nil, ssoErr("registration_closed")
	}
	// A tenant that holds every new member for approval keeps the identity in a request instead of making the account.
	if s.approvalOn(ctx, tenant) {
		return nil, false, nil, s.holdIdentity(ctx, rt, c, tenant, "", ip)
	}
	u, err := s.createFromClaims(ctx, c, "member", "", false, tenant, false, store.ViaSSO)
	return u, true, nil, err
}

func (s *Service) ssoSetup(ctx context.Context, c claimed, token string) (*store.User, error) {
	if open, err := s.SetupOpen(ctx); err != nil {
		return nil, err
	} else if !open || !s.setupTokenOK(token) {
		return nil, ssoErr("setup_invalid")
	}
	u, err := s.createFromClaims(ctx, c, "admin", "", true, store.DefaultTenantID, true, "")
	var ae *Error
	if errors.As(err, &ae) && ae.Kind == Exists {
		return nil, ssoErr("setup_invalid")
	}
	return u, err
}

// ssoInvite makes the account of an invitation for an identity. An address the
// invitation names is the account's, verified, when it is proved: by the link or
// a code, or by the provider vouching for that very address. Until one of them
// does, nobody is looked up by it.
func (s *Service) ssoInvite(ctx context.Context, rt *providerRT, c claimed, token, ip string) (*store.User, error) {
	inv, err := s.findInvite(ctx, token)
	var ae *Error
	if errors.As(err, &ae) {
		return nil, ssoErr("invite_invalid")
	} else if err != nil {
		return nil, err
	}
	// The account the invitation makes must be one the provider may sign in:
	// a tenant's provider makes no site administrator, nor anyone of another
	// tenant.
	if store.IsSiteAdminRole(inv.Role, inv.SiteAdmin) && rt.row.Owner != store.ProviderSite || !s.tenantMayUse(ctx, rt, inv.TenantID) {
		return nil, ssoErr("not_allowed")
	}
	if s.RegistrationMode(ctx, inv.TenantID) == settings.RegClosed {
		return nil, ssoErr("registration_closed")
	}
	// (An Apple relay address stands for no other account's: matchesByAddress.)
	proof, by := s.inviteProof(ctx, inv), ""
	if (proof == ProofCode || proof == ProofOff) && c.emailVerified && matchesByAddress(c.src) && sameMailbox(c.email, inv.Email) && s.mailable(ctx, inv.Email) {
		proof, by = ProofDone, store.VerifiedByProvider(c.provider)
	}
	var u *store.User
	switch proof {
	case ProofCode:
		return nil, ssoErr("invite_code_required")
	case ProofDone:
		holder, err := s.inviteHolder(ctx, inv.Email)
		if err != nil {
			return nil, err
		}
		if holder != HolderNone {
			return nil, ssoErr("email_in_use")
		}
		if u, err = s.createLinked(ctx, c, CreateParams{Email: inv.Email, EmailVerified: true, VerifiedBy: by, TakeUnverified: true,
			Role: inv.Role, InviteID: inv.ID, TenantID: inv.TenantID, SiteAdmin: inv.SiteAdmin, Via: store.ViaInvite}); err == nil {
			s.auditInviteProved(*u, ip)
			return u, nil
		} else if errors.As(err, &ae) && ae.Code == errEmailTaken().Code {
			return nil, ssoErr("email_in_use") // somebody proved it meanwhile
		} else if errors.As(err, &ae) && ae.Kind == NotFound {
			return nil, ssoErr("invite_invalid")
		}
		return nil, err
	}
	u, err = s.createFromClaims(ctx, c, inv.Role, inv.ID, false, inv.TenantID, inv.SiteAdmin, store.ViaInvite)
	if errors.As(err, &ae) && ae.Kind == NotFound {
		return nil, ssoErr("invite_invalid")
	}
	return u, err
}

// askingSession is the session that a link or a verification was begun in.
func (s *Service) askingSession(ctx context.Context, rt *providerRT, e *pendingEntry, sessionToken string) (*Principal, error) {
	// The browser must still be signed in as the user who asked. A SAML
	// response comes in a post from the identity provider's site, where the
	// session cookie (SameSite=Lax) is not sent: there the attempt, which
	// SAMLComplete has checked is tied to this browser by its host-only binding
	// cookie, says which session asked, and that session must still live (one
	// that was ended, by a new password say, does nothing any more).
	var p *Principal
	var err error
	if rt.row.Kind == KindSAML || e.app != nil {
		p, err = s.authenticateID(ctx, e.sessionID)
	} else {
		p, err = s.Authenticate(ctx, sessionToken)
	}
	if err != nil || p.User.ID != e.userID || p.Restricted {
		return nil, ssoErr("expired")
	}
	// What a session verifies is itself, and no other of the person's.
	if e.intent == "reverify" && p.SessionID != e.sessionID {
		return nil, ssoErr("expired")
	}
	// A session that is for one organisation only (ssoautolink.go) does nothing to
	// the account.
	if ScopedTo(p) != "" {
		return nil, ssoErr("expired")
	}
	return p, nil
}

// ssoLink links the identity to the account that asked, and records its address
// on the account (linkedemail.go).
func (s *Service) ssoLink(ctx context.Context, rt *providerRT, c claimed, e *pendingEntry, sessionToken, ip string) error {
	userID := e.userID
	p, err := s.askingSession(ctx, rt, e, sessionToken)
	if err != nil {
		return err
	}
	// Only who may sign in through the provider links it: a tenant's own
	// provider, its tenant's people and never a site administrator.
	if err := s.mayUse(ctx, rt, p.User); err != nil {
		return err
	}
	addr, err := s.addressToLink(ctx, c)
	if err != nil {
		return err
	}
	if ident, err := store.FindLink(ctx, s.st.Q(), rt.row.ID, c.subject); err == nil {
		if ident.UserID != userID {
			return ssoErr("identity_in_use")
		}
		if ident.SignIn {
			// A link the organisation's rule made becomes the person's own: they
			// proved the account is theirs by linking the identity from it. One
			// that is their own already changes nothing.
			if scoped, err := store.LinkScoped(ctx, s.st.Q(), ident.ID); err != nil || !scoped {
				return err
			}
			got, err := s.linkRecording(ctx, addr, userID, func(q store.Q) error { return store.ClearLinkScoped(ctx, q, ident.ID, userID, s.now()) })
			if err != nil || got.email == "" {
				return err
			}
			s.noteLinked(ctx, s.addressLinked(ctx, p.User, got, rt.row.Slug, ip), got)
			return nil
		}
		// The person's own account, connected for repositories: it signs them in
		// now too, on the same link (no second link at the provider).
		got, err := s.linkRecording(ctx, addr, userID, func(q store.Q) error {
			return store.EnableLinkSignin(ctx, q, ident.ID, userID, c.email, c.emailVerified, c.label(), s.now())
		})
		if err != nil {
			return err
		}
		s.identityLinked(ctx, rt, p.User, got, ip)
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// One account per provider per person: to switch to another, unlink first.
	if _, err := store.FindUserLink(ctx, s.st.Q(), rt.row.ID, userID); err == nil {
		return ssoErr("already_linked")
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	got, err := s.linkRecording(ctx, addr, userID, func(q store.Q) error {
		return store.InsertLink(ctx, q, store.Link{ID: s.newRowID(), ProviderID: rt.row.ID, UserID: userID, Subject: c.subject, Email: c.email, EmailTrusted: c.emailVerified,
			SignIn: true, Label: c.label(), Created: s.now(), LastUsed: s.now(), Tokens: c.tokens})
	})
	switch {
	case errors.Is(err, store.ErrLinkSubjectTaken):
		return ssoErr("identity_in_use")
	case errors.Is(err, store.ErrLinkProviderTaken):
		return ssoErr("already_linked")
	case err != nil:
		return err
	}
	s.identityLinked(ctx, rt, p.User, got, ip)
	return nil
}

// identityLinked audits a link a person made, and what it recorded, and tells them.
func (s *Service) identityLinked(ctx context.Context, rt *providerRT, u store.User, got linkedAddress, ip string) {
	s.Audit(AuditEvent{Kind: "identity_linked", User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"provider": rt.row.Slug, "by": "user"}})
	s.noteLinked(ctx, s.addressLinked(ctx, u, got, rt.row.Slug, ip), got)
}

// createFromClaims makes an account for an identity: the name from the name
// claim, and the username made from it as everybody's is. The address is the
// provider's only when the sign-in vouches for it (trustsEmail), then verified
// and recorded as the provider's; one it does not vouch for is never stored,
// held by another account or not, so that nothing tells the two apart. The
// address follows the rules of every address: it is taken from an account that
// holds it unverified; any other holder keeps it and the account is made
// without one (as for an address the site does not accept).
func (s *Service) createFromClaims(ctx context.Context, c claimed, role, inviteID string, setup bool, tenantID string, siteAdmin bool, via string) (*store.User, error) {
	email, verified, by := "", false, ""
	if e, err := s.cleanEmailFor(ctx, c.email); err == nil && e != "" && c.emailVerified {
		email, verified, by = e, true, store.VerifiedByProvider(c.provider)
	}
	return s.createLinked(ctx, c, CreateParams{Role: role, Email: email, EmailVerified: verified, VerifiedBy: by,
		TakeUnverified: verified && matchesByAddress(c.src), DropTakenEmail: true,
		InviteID: inviteID, Setup: setup, TenantID: tenantID, SiteAdmin: siteAdmin, Via: via})
}

// createLinked makes the account p for an identity: with its name, its language
// and the link, and a refusal as a sign-in says it.
func (s *Service) createLinked(ctx context.Context, c claimed, p CreateParams) (*store.User, error) {
	p.Lang, p.Name, p.Identity = requestLanguage(ctx), madeName(c.name), c.params()
	u, err := s.CreateUser(ctx, p)
	var ae *Error
	if errors.As(err, &ae) && ae.Kind == Conflict && ae == errInUse {
		return nil, ssoErr("identity_in_use")
	}
	if errors.As(err, &ae) && ae.Code == codePeopleLimit {
		return nil, ssoErr(codePeopleLimit)
	}
	return u, err
}

func sanitizeLog(s string) string {
	if len(s) > 100 {
		s = s[:100]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

func oidcReason(err error) string {
	switch {
	case errors.Is(err, authoidc.ErrExchange):
		return "code exchange"
	case errors.Is(err, authoidc.ErrInvalidToken):
		return "id token"
	case errors.Is(err, authoidc.ErrNonceMismatch):
		return "nonce"
	case errors.Is(err, authoidc.ErrInvalidState):
		return "state"
	case errors.Is(err, authoidc.ErrDiscovery):
		return "discovery"
	case errors.Is(err, authoidc.ErrInvalidConfig):
		return "configuration"
	}
	return "other"
}

func providerReason(err error) string {
	if errors.Is(err, authoidc.ErrDiscovery) || errors.Is(err, authoidc.ErrExchange) || errors.Is(err, authoidc.ErrInvalidToken) || errors.Is(err, authoidc.ErrInvalidConfig) {
		return oidcReason(err)
	}
	return "other"
}

// --- GitHub --------------------------------------------------------------------------

func githubAPIBase(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return "https://api.github.com"
	}
	return baseURL + "/api/v3"
}

// githubOAuth is the OAuth configuration of a GitHub provider. probe asks for
// the groups as well (a test sign-in shows them, so the administrator can map
// them by id).
func (s *Service) githubOAuth(rt *providerRT, probe bool) *oauth2.Config {
	scopes := []string{"read:user", "user:email"}
	if _, read := rt.groupsRead(); read || probe {
		scopes = append(scopes, "read:org") // the groups are the organisations and teams, for the sync or the allowlist
	}
	b := rt.cfg.BaseURL
	return &oauth2.Config{ClientID: rt.cfg.ClientID, ClientSecret: rt.secret, RedirectURL: s.redirectURL(rt), Scopes: scopes,
		Endpoint: oauth2.Endpoint{AuthURL: b + "/login/oauth/authorize", TokenURL: b + "/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams}}
}

type ghUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
}

// githubHTTPClient is the client of a GitHub provider's sign-in. The address
// of any GitHub but github.com is an administrator's choice, so its calls
// (the code exchange, the user, the organisations and teams) go through the
// client of the GitHub App: public addresses only, checked as each name is
// dialled, no redirect and no proxy (the server's --remote-unsafe lifts the
// address rule). A client the tests give is used as it is.
func (s *Service) githubHTTPClient(rt *providerRT) *http.Client {
	if s.cfg.HTTPClient != nil {
		return s.cfg.HTTPClient
	}
	if isPublicGitHub(rt.cfg.BaseURL) {
		return s.httpClient()
	}
	s.ghGuardedOnce.Do(func() { s.ghGuarded = forge.NewHTTPClient(s.cfg.RemoteUnsafe) })
	return s.ghGuarded
}

func (s *Service) ghGet(ctx context.Context, hc *http.Client, token, apiBase, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "PetalBook")
	client := *hc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// githubClaims exchanges the code and reads the user. The user's token lives
// only in this call. A non-empty second value is the sso_error code.
func (s *Service) githubClaims(ctx context.Context, rt *providerRT, code, verifier string, probe bool) (claimed, string) {
	if rt.secretErr != nil {
		return claimed{}, "provider_unavailable"
	}
	hc := s.githubHTTPClient(rt)
	hctx := context.WithValue(ctx, oauth2.HTTPClient, hc)
	hctx, cancel := context.WithTimeout(hctx, 20*time.Second)
	defer cancel()
	tok, err := s.githubOAuth(rt, probe).Exchange(hctx, code, oauth2.VerifierOption(verifier))
	if err != nil || tok.AccessToken == "" {
		s.log.Warn("GitHub refused the code", "provider", rt.row.Slug)
		return claimed{}, "idp_error"
	}
	api := githubAPIBase(rt.cfg.BaseURL)
	var u ghUser
	if err := s.ghGet(hctx, hc, tok.AccessToken, api, "/user", &u); err != nil || u.ID <= 0 || u.Login == "" {
		s.log.Warn("could not read the GitHub user", "provider", rt.row.Slug)
		return claimed{}, "idp_error"
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	email, verified := "", false
	if err := s.ghGet(hctx, hc, tok.AccessToken, api, "/user/emails", &emails); err == nil {
		for _, e := range emails {
			if e.Primary {
				email, verified = clip(e.Email, 254), e.Verified
			}
		}
	}
	_, wantGroups := rt.groupsRead()
	var gc groupClaim
	if wantGroups || probe {
		gc = s.githubGroups(hctx, hc, rt, tok.AccessToken, api)
	}
	login := clip(u.Login, 100)
	return claimed{subject: strconv.FormatInt(u.ID, 10), name: clip(u.Name, 100), preferred: login, email: email,
		src: emailSource{template: tmplGitHub, publicGitHub: isPublicGitHub(rt.cfg.BaseURL), verified: verified}, labelOverride: login, groups: gc}, ""
}

// githubGroups reads the groups claim of a GitHub sign-in: the organisations
// the person belongs to as org:<organisation id> (GET /user/orgs, at most 500)
// and their teams as team:<organisation id>/<team id> (GET /user/teams, at most
// 1,000), by the ids GitHub never reuses; the logins and names go along as
// labels. It needs the read:org scope. A failed read leaves the claim missing,
// not the sign-in cut short.
func (s *Service) githubGroups(ctx context.Context, hc *http.Client, rt *providerRT, token, api string) groupClaim {
	gc := groupClaim{read: true, present: true, labels: map[string]string{}}
	orgs := 0
	for page := 1; page <= 5; page++ {
		var list []struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		}
		if err := s.ghGet(ctx, hc, token, api, "/user/orgs?per_page=100&page="+strconv.Itoa(page), &list); err != nil {
			s.log.Warn("could not read the GitHub organisations", "provider", rt.row.Slug)
			return groupClaim{read: true}
		}
		for _, o := range list {
			if orgs < maxGitHubOrgs && o.ID > 0 {
				v := "org:" + strconv.FormatInt(o.ID, 10)
				gc.add(v)
				gc.labels[v] = clip(o.Login, maxGroupLabel)
				orgs++
			}
		}
		if len(list) < 100 {
			break
		}
	}
	for page := 1; page <= maxGitHubTeamPages; page++ {
		var list []struct {
			ID   int64  `json:"id"`
			Slug string `json:"slug"`
			Name string `json:"name"`
			Org  struct {
				ID    int64  `json:"id"`
				Login string `json:"login"`
			} `json:"organization"`
		}
		if err := s.ghGet(ctx, hc, token, api, "/user/teams?per_page=100&page="+strconv.Itoa(page), &list); err != nil {
			s.log.Warn("could not read the GitHub teams", "provider", rt.row.Slug)
			return groupClaim{read: true}
		}
		for _, t := range list {
			if t.ID > 0 && t.Org.ID > 0 {
				v := "team:" + strconv.FormatInt(t.Org.ID, 10) + "/" + strconv.FormatInt(t.ID, 10)
				gc.add(v)
				label := t.Org.Login + "/" + t.Slug
				if t.Name != "" && t.Name != t.Slug {
					label += " (" + t.Name + ")"
				}
				gc.labels[v] = clip(label, maxGroupLabel)
			}
		}
		if len(list) < 100 {
			break
		}
	}
	return gc
}

// claimWaiting lets a sign-in claim the account an administrator made for the
// tenant's single sign-on (store.SetAwaitingSSO): the identity is attached to
// it, its address is marked verified by the provider, and the wait ends. All
// of these must hold, else nothing is claimed:
//   - the provider is the tenant's own SSO (a tenant can own only OIDC or
//     SAML), or a site SSO that routes the address's verified domain to that
//     tenant (d2, d4);
//   - the sign-in's address is one the provider vouches for under the trust
//     rules (emailtrust.go: for a tenant's SSO only its verified domains), is
//     not an Apple relay, and is the account's address;
//   - the account is still waiting, enabled, not deleted, and in that tenant
//     (and may use the provider: mayUse).
//
// The site's social providers and the custom OAuth2 kind never claim.
func (s *Service) claimWaiting(ctx context.Context, rt *providerRT, c claimed, email string, row *store.EmailRow, ip string) (*store.User, bool, error) {
	if row.UserDeleted || !c.emailVerified || !matchesByAddress(c.src) {
		return nil, false, nil
	}
	tenant, err := store.AwaitingSSO(ctx, s.st.Q(), row.UserID)
	if err != nil || tenant == "" {
		return nil, false, err
	}
	switch {
	case rt.row.Owner != store.ProviderSite:
		if rt.row.Owner != tenant {
			return nil, false, nil
		}
	case rt.row.Class == ClassSSO:
		if s.cfg.RouteDomain == nil {
			return nil, false, nil
		}
		if routed, id, ok := s.cfg.RouteDomain(ctx, email); !ok || routed != tenant || id != rt.row.ID {
			return nil, false, nil
		}
	default:
		return nil, false, nil
	}
	u, err := store.GetUser(ctx, s.st.Q(), store.AllTenants(), row.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	if in, err := store.ActiveMember(ctx, s.st.Q(), tenant, u.ID); err != nil {
		return nil, false, err
	} else if u.Disabled || !in || s.st.TenantDisabled(tenant) || !row.Primary || !sameAddress(u.Email, email) {
		return nil, false, nil
	}
	if err := s.mayUse(ctx, rt, *u); err != nil {
		return nil, false, nil
	}
	if _, err := store.FindUserLink(ctx, s.st.Q(), rt.row.ID, u.ID); err == nil {
		return nil, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	claimedOK := false
	err = s.st.Tx(ctx, func(q store.Q) error {
		ok, err := store.ClearAwaitingSSO(ctx, q, u.ID)
		if err != nil || !ok {
			return err
		}
		if err := store.InsertLink(ctx, q, store.Link{ID: s.newRowID(), ProviderID: rt.row.ID, UserID: u.ID, Subject: c.subject, Email: c.email, EmailTrusted: true,
			SignIn: true, Label: c.label(), Created: s.now(), LastUsed: s.now(), Tokens: c.tokens}); err != nil {
			return err
		}
		if err := store.SetEmailRowVerified(ctx, q, u.ID, row.Email, true, store.VerifiedByProvider(c.provider)); err != nil {
			return err
		}
		claimedOK = true
		return nil
	})
	switch {
	case errors.Is(err, store.ErrLinkSubjectTaken):
		return nil, false, ssoErr("identity_in_use")
	case errors.Is(err, store.ErrLinkProviderTaken):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case !claimedOK:
		return nil, false, nil
	}
	s.dropUser(u.ID)
	u.EmailVerified = true
	s.cfg.Spaces.UserChanged(ctx, *u)
	s.Audit(AuditEvent{Kind: "identity_linked", Actor: u.ID, User: u.ID, Username: u.Username, IP: ip, Detail: map[string]any{"provider": rt.row.Slug, "by": "sso_claim"}})
	s.addressProved(ctx, row.Email)
	return u, true, nil
}

// sameAddress compares two addresses as every address is (store.EmailKey).
func sameAddress(a, b string) bool {
	ka, ok := store.EmailKey(a)
	kb, ok2 := store.EmailKey(b)
	return ok && ok2 && ka == kb
}
