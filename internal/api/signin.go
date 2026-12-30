package api

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

const samlACSPattern = "/api/auth/saml/{slug}/acs"

// samlSLOPattern is the logout endpoint of a SAML provider: the identity
// provider's LogoutRequest by redirect or form post, and its LogoutResponse.
const samlSLOPattern = "/api/auth/saml/{slug}/slo"

// oidcFormPostPattern is where a provider that answers with response_mode
// form_post (Apple) posts the code.
const oidcFormPostPattern = "/api/auth/oidc/{slug}/callback"

// formRoute says whether a route ("METHOD pattern") takes a form, which an identity
// provider or a page of the server's own posts, not JSON.
func formRoute(route string) bool {
	return route == "POST "+samlACSPattern || route == "POST "+samlSLOPattern || route == "POST "+oidcFormPostPattern || route == "POST "+handoffPath || route == "POST "+oauth.PathAuthorize
}

// heldAllowed are the routes a held session may still use, by what it waits
// for (docs/api.md, "When a passkey is required", and the temporary password
// of POST /api/users/{id}/password); everything else is refused. The passkey
// routes are a passkey hold's only: registering one lifts that hold, and must
// not lift a hold for a new password (the administrator would still know the
// password in use).
func heldAllowed(holdBy, route string) bool {
	if heldAlways[route] {
		return true
	}
	if holdBy == auth.HoldPassword {
		return heldForPassword[route]
	}
	return heldForPasskey[route]
}

var heldAlways = map[string]bool{
	"GET /api/session":        true,
	"GET /api/meta":           true,
	"GET /api/auth/providers": true,
	"GET /api/account":        true,
	"POST /api/logout":        true,
}

// A person who does not choose a password soon after the sign-in is asked to verify themselves for it
// (auth.FreshFor), so the ways to do that are open too. They lift no hold.
var heldForPassword = map[string]bool{
	"POST /api/account/password":                true,
	"GET /api/session/reverify":                 true,
	"POST /api/session/reverify/password":       true,
	"POST /api/session/reverify/passkey/begin":  true,
	"POST /api/session/reverify/passkey/finish": true,
	"POST /api/session/reverify/email/begin":    true,
	"POST /api/session/reverify/email/finish":   true,
	"POST /api/session/reverify/signin/start":   true,
}

var heldForPasskey = map[string]bool{
	"GET /api/account/passkeys":         true,
	"POST /api/account/passkeys/begin":  true,
	"POST /api/account/passkeys/finish": true,
	"PATCH /api/account/passkeys/{id}":  true,
	"DELETE /api/account/passkeys/{id}": true,
}

// signinRoutes are the routes of milestone 2.8, joined to the table at start-up.
var signinRoutes = []route{
	{"GET", "/api/auth/providers", public.always(), true, false, false, (*server).getAuthProviders},
	{"POST", "/api/auth/discover", public.always(), true, false, false, (*server).discoverSSO},
	{"GET", "/api/captcha", public.always(), true, false, false, (*server).getCaptcha},

	{"GET", "/api/auth/{kind}/{slug}/start", public.always(), true, false, false, (*server).ssoStartGET},
	{"POST", "/api/auth/{kind}/{slug}/start", public.always(), true, true, false, (*server).ssoStartPOST},
	{"GET", "/api/auth/oidc/{slug}/callback", public.always(), true, false, false, (*server).oidcSlugCallback},
	{"POST", oidcFormPostPattern, public.always(), true, false, false, (*server).oidcFormPost},
	{"GET", "/api/auth/github/{slug}/callback", public.always(), true, false, false, (*server).oidcSlugCallback},
	{"GET", "/api/auth/oauth2/{slug}/callback", public.always(), true, false, false, (*server).oidcSlugCallback},
	{"POST", samlACSPattern, public.always(), true, false, false, (*server).samlACS},
	{"GET", "/api/auth/saml/{slug}/metadata", public.always(), true, false, false, (*server).samlMetadata},
	{"GET", samlSLOPattern, public.always(), true, false, false, (*server).samlSLO},
	{"POST", samlSLOPattern, public.always(), true, false, false, (*server).samlSLO},

	{"POST", "/api/auth/passkey/begin", public.always(), true, false, false, (*server).passkeyBegin},
	{"POST", "/api/auth/passkey/finish", public.always(), true, false, false, (*server).passkeyFinish},

	{"POST", "/api/session/verify/passkey/begin", signedIn.always(), true, false, false, (*server).verifyPasskeyBegin},
	{"POST", "/api/session/verify/passkey/finish", signedIn.always(), true, false, false, (*server).verifyPasskeyFinish},
	// Emergency entry to an organisation that requires its single sign-on: its own request, never implied by a verification.
	{"POST", "/api/session/emergency/begin", signedIn.always(), true, false, false, (*server).emergencyBegin},
	{"POST", "/api/session/emergency/finish", signedIn.always(), true, false, false, (*server).emergencyFinish},

	{"GET", "/api/account/passkeys", signedIn.always(), true, false, false, (*server).listAccountPasskeys},
	{"POST", "/api/account/passkeys/begin", signedIn.always(), true, false, false, (*server).accountPasskeyBegin},
	{"POST", "/api/account/passkeys/finish", signedIn.always(), true, false, false, (*server).accountPasskeyFinish},
	{"PATCH", "/api/account/passkeys/{id}", signedIn.always(), true, false, false, (*server).renameAccountPasskey},
	{"DELETE", "/api/account/passkeys/{id}", signedIn.always(), true, false, false, (*server).deleteAccountPasskey},

	{"GET", "/api/users/{id}/passkeys", needs(authz.TenantUsersRead).always(), true, false, false, (*server).listUserPasskeys},
	{"DELETE", "/api/users/{id}/passkeys/{passkey}", needs(authz.TenantUsersManage).always(), true, false, false, (*server).deleteUserPasskey},

	{"GET", "/api/admin/security", needs(authz.SiteSecurityManage).always(), true, false, false, (*server).adminGetSecurity},
	{"PUT", "/api/admin/security", needs(authz.SiteSecurityManage).always(), true, false, false, (*server).adminPutSecurity},
}

func init() { routeTable = append(routeTable, signinRoutes...) }

// --- the sign-in page ------------------------------------------------------------

func (s *server) getAuthProviders(c *call) {
	// The same providers for every tenant; ?tenant={slug} names the tenant the
	// page is for (absent: the default tenant), and an unknown or disabled one
	// is not found.
	tenant, ok := s.tenantOfRequest(c, c.r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	answer, err := s.publicAnswer(c.r.Context(), tenant, c.r.URL.Query().Has("tenant"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, answer)
}

// providersAnswer is what GET /api/auth/providers says, to anybody: nothing in
// it is private or of a person, as the app's page carries it too (PageData).
type providersAnswer struct {
	Providers []auth.PublicProvider `json:"providers"`
	LoginMode string                `json:"loginMode"`
	Local     bool                  `json:"local"`
	SSO       bool                  `json:"sso"`
	Passkey   bool                  `json:"passkey"`
	Register  bool                  `json:"register"`
	Forgot    bool                  `json:"forgot"`
	// OrgCreation: a person may register an organisation of their own.
	OrgCreation bool `json:"orgCreation"`
	// IdentifierFirst: the page asks for the address (or username) first,
	// and POST /api/auth/discover says where it signs in; SSOEntry: the
	// "Sign in with SSO" entry (/login/sso) is offered (3.6 d4).
	IdentifierFirst bool `json:"identifierFirst"`
	SSOEntry        bool `json:"ssoEntry"`
	// EmailCode: the page offers signing in with a code mailed to the address
	// (signin.emailCode on for the page's tenant, and mail enabled).
	EmailCode bool `json:"emailCode"`
	// Contact is where people reach the administrators (legal.contact), "" for none.
	Contact string `json:"contact"`
	// Links are the site's links for the pages before the app, the same for every organisation.
	Links []settings.PublicLink `json:"links"`
}

// publicAnswer is the sign-in page's answer for a tenant; named says that the
// address names it (?tenant=). ctx carries the organisation of the request's
// host. Warm, it is read from memory.
func (s *server) publicAnswer(ctx context.Context, tenant string, named bool) (providersAnswer, error) {
	// register and forgot are what the page links to; they come with mail and
	// registration (3.3).
	rules, err := s.auth.Registration(ctx, tenant)
	if err != nil {
		return providersAnswer{}, err
	}
	// Without ?tenant the page is everyone's: the site's enabled providers.
	// With it, what that tenant's people may use (3.6 d3): the social ones it
	// allows, the site's SSO offered to it, and its own.
	links, err := s.settings.PublicLinks(ctx, false)
	if err != nil {
		return providersAnswer{}, err
	}
	info := s.auth.PublicInfo(ctx)
	if named || hostTenantOf(ctx) != "" {
		info = s.auth.PublicInfoFor(ctx, tenant)
	}
	if hostTenantOf(ctx) != "" {
		// A passkey belongs to the host it was made on (its relying party is the app's host): not offered on another.
		info.Passkey = false
	}
	return providersAnswer{info.Providers, info.Mode, info.Local, info.SSO, info.Passkey, rules.PasswordOpen || s.auth.DomainJoinOpen(ctx), s.auth.MailEnabled(), s.auth.OrgCreation(ctx).Open,
		info.IdentifierFirst, info.SSOEntry, s.auth.EmailCodeOn(ctx, tenant), s.contactFor(ctx, cmp.Or(tenant, store.DefaultTenantID)),
		links}, nil
}

// discoverSSO is POST /api/auth/discover {"email"}: where the domain of the
// address routes its sign-in, or null. It never looks at an account, so the
// answer is the same whether one exists; something without an @ (a
// username) is null.
func (s *server) discoverSSO(c *call) {
	var req struct {
		Email string `json:"email"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	d, err := s.auth.Discover(c.r.Context(), req.Email, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		SSO *auth.Discovered `json:"sso"`
	}{d})
}

func (s *server) getCaptcha(c *call) {
	q := c.r.URL.Query()
	// ?tenant={slug} scopes the form to a tenant (absent: the site's settings).
	tenant := ""
	slug := q.Get("tenant")
	if slug == "" {
		slug = s.hostSlug(c.r.Context()) // on an organisation's host, its own
	}
	if slug != "" {
		var ok bool
		if tenant, ok = s.scopedTenant(c, slug); !ok {
			return
		}
	}
	ch, err := s.auth.CaptchaFor(c.r.Context(), tenant, q.Get("ctx"), q.Get("account"), s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := map[string]any{"required": ch.Required}
	if ch.Required {
		out["provider"], out["siteKey"] = ch.Provider, ch.SiteKey
		if ch.Provider == auth.CaptchaImage {
			out["id"], out["image"] = ch.ID, ch.Image
		}
	}
	writeJSON(c.w, http.StatusOK, out)
}

// --- single sign-on ------------------------------------------------------------------

func validKind(k string) bool {
	return k == auth.KindOIDC || k == auth.KindSAML || k == auth.KindGitHub || k == auth.KindOAuth2
}

func (s *server) ssoStartJSON(c *call, kind, slug string) {
	var req struct {
		Intent string `json:"intent"`
		Token  string `json:"token"`
		Return string `json:"return"`
		// Tenant is the organisation (id or slug) a signed-in person verifies themselves to (intent verify).
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	// Only an administrator's own route starts a test (TestBegin).
	if req.Intent == "test" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Unknown intent.")
		return
	}
	if req.Intent != "verify" && req.Intent != "link" && c.signIn == nil && s.ofAppPage(c.r) {
		signInExpired(c.w) // an app signs in through its sheet (ofAppSignIn)
		return
	}
	// A start that acts for a signed-in person (linking a sign-in, verifying to an organisation) is theirs: the
	// terms they have not agreed to in the context it acts in stop it (terms.go). A plain sign-in is not theirs yet.
	if c.p != nil && req.Intent != "" && req.Intent != "login" && req.Intent != "invite" && req.Intent != "setup" && !s.termsGate(c, c.scope.tenant) {
		return
	}
	bp := auth.BeginParams{Intent: req.Intent, Token: req.Token, Return: req.Return}
	bp.Scoped = c.self != nil && auth.ScopedTo(c.self) != ""
	if c.p != nil {
		u := c.user()
		bp.User, bp.Session = &u, c.p.SessionID
		// Linking asks for a fresh session here as on its own route (accountLinkStart); a session for one
		// organisation only is refused by SSOBegin, whatever its age.
		if req.Intent == "link" && !bp.Scoped && !s.requireFresh(c) {
			return
		}
	}
	if req.Intent == "verify" && c.self != nil && c.self.Grant == nil {
		// The session that asks, for an organisation it is an active member of: anything else is answered by
		// SSOBegin as a provider that is not there.
		u := c.self.User
		bp.User, bp.Session = &u, c.self.SessionID
		if id, ok := s.resolveTenant(strings.TrimSpace(req.Tenant)); ok {
			bp.Tenant, bp.Member = id, c.self.Access.Active(id)
		}
	}
	res, err := s.auth.SSOBegin(c.r.Context(), kind, slug, bp, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	http.SetCookie(c.w, res.Cookie)
	if res.Binding != nil {
		http.SetCookie(c.w, res.Binding)
	}
	writeJSON(c.w, http.StatusOK, struct {
		URL string `json:"url"`
	}{res.URL})
}

func (s *server) ssoStartPOST(c *call) {
	kind := c.r.PathValue("kind")
	if !validKind(kind) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
		return
	}
	s.ssoStartJSON(c, kind, c.r.PathValue("slug"))
}

// ssoStartGET is the button of the sign-in page: a navigation that ends in a
// redirect to the provider, or back to the sign-in page with the reason.
func (s *server) ssoStartGET(c *call) {
	c.w.Header().Set("Cache-Control", "no-store")
	kind := c.r.PathValue("kind")
	if !validKind(kind) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
		return
	}
	if c.signIn == nil && s.ofAppPage(c.r) {
		http.Redirect(c.w, c.r, "/login?sso_error=expired", http.StatusSeeOther)
		return
	}
	res, err := s.auth.SSOBegin(c.r.Context(), kind, c.r.PathValue("slug"), auth.BeginParams{Intent: "login", Return: c.r.URL.Query().Get("return"), LoginHint: c.r.URL.Query().Get("login_hint")}, s.auth.ClientAddr(c.r))
	if err != nil {
		http.Redirect(c.w, c.r, "/login?sso_error="+s.startFailure(err), http.StatusSeeOther)
		return
	}
	http.SetCookie(c.w, res.Cookie)
	http.Redirect(c.w, c.r, res.URL, http.StatusSeeOther)
}

func (s *server) oidcSlugCallback(c *call) {
	slug := c.r.PathValue("slug")
	c.w.Header().Set("Cache-Control", "no-store")
	sessionTok := ""
	at := s.auth.SSOAttemptOf(c.r, c.r.URL.Query().Get("state"))
	if ck, err := c.r.Cookie(s.auth.SessionCookieName()); err == nil {
		sessionTok = ck.Value
	}
	out := s.auth.OIDCComplete(auth.WithAcceptLanguage(c.r.Context(), c.r.Header.Get("Accept-Language")), slug, at.Binding, sessionTok, c.r.URL.Query(), s.auth.ClientAddr(c.r))
	if out.Lost = at.Lost; len(out.Clear) > 0 {
		out.Clear = []*http.Cookie{at.Clear}
	}
	s.finishOutcome(c, out)
}

// oidcFormPost takes the answer a provider posts (response_mode=form_post:
// Apple's) and sends the browser on to the callback with it, by a page of this
// site. The post comes from the provider's site, so the browser sends it no
// SameSite=Lax cookie: neither the attempt's binding nor the session (for a
// link). The page's own navigation to the callback is same-site, so the
// callback gets both and checks the attempt exactly as for a redirect. Only a
// provider that asked for form_post is answered so.
func (s *server) oidcFormPost(c *call) {
	c.w.Header().Set("Cache-Control", "no-store")
	slug := c.r.PathValue("slug")
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, 64<<10)
	if err := c.r.ParseForm(); err != nil || !s.auth.TakesFormPost(slug) {
		http.Redirect(c.w, c.r, "/login?sso_error=provider_unavailable", http.StatusSeeOther)
		return
	}
	// The name Apple posts (user) stays here, with the attempt: the address
	// the browser goes on to (its history, the logs) carries only the
	// protocol's values.
	if vs := c.r.PostForm["state"]; len(vs) == 1 {
		if us := c.r.PostForm["user"]; len(us) == 1 {
			s.auth.KeepFormPost(slug, vs[0], us[0])
		}
	}
	q := url.Values{}
	for _, k := range []string{"code", "state", "error"} {
		if v, ok := c.r.PostForm[k]; ok {
			q[k] = v
		}
	}
	target := "/api/auth/oidc/" + url.PathEscape(slug) + "/callback?" + q.Encode()
	h := c.w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	esc := html.EscapeString(target)
	c.w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(c.w, `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=`+esc+`"><title>Signing in</title><a href="`+esc+`">Continue</a>`)
}

func (s *server) finishOutcome(c *call, out auth.Outcome) {
	for _, ck := range out.Clear {
		http.SetCookie(c.w, ck)
	}
	if out.Session != "" {
		s.startSession(c, out.Session)
	}
	if out.Lost != "" {
		out.Redirect = s.oauth.AppLost(out.Lost)
	}
	if out.Redirect == "" {
		c.w.Header().Set("Referrer-Policy", "no-referrer")
		s.oauth.WriteProblem(c.w, c.r, oauth.AppProblem())
		return
	}
	http.Redirect(c.w, c.r, out.Redirect, http.StatusSeeOther)
}

func (s *server) samlACS(c *call) {
	c.w.Header().Set("Cache-Control", "no-store")
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, 1<<20)
	sessionTok := ""
	if ck, err := c.r.Cookie(s.auth.SessionCookieName()); err == nil {
		sessionTok = ck.Value
	}
	out := s.auth.SAMLComplete(auth.WithAcceptLanguage(c.r.Context(), c.r.Header.Get("Accept-Language")), c.r.PathValue("slug"), c.r, sessionTok, s.auth.ClientAddr(c.r))
	s.finishOutcome(c, out)
}

// samlSLO is the logout endpoint of a SAML provider (docs/api.md, "SAML:
// single logout"). A request the signature of the identity provider does not
// stand behind is answered 400 and ends nothing.
func (s *server) samlSLO(c *call) {
	h := c.w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, 256<<10)
	ans := s.auth.SAMLSLO(auth.WithAcceptLanguage(c.r.Context(), c.r.Header.Get("Accept-Language")), c.r.PathValue("slug"), c.r, s.auth.ClientAddr(c.r))
	switch {
	case ans.Err != nil:
		s.fail(c.w, ans.Err)
	case ans.Form != nil:
		writeSLOForm(c.w, ans.Form)
	default:
		http.Redirect(c.w, c.r, ans.Redirect, http.StatusFound)
	}
}

// sloScript submits the form of a LogoutResponse; the page's policy allows this
// one script by its hash, and the form goes to the identity provider's origin only.
const sloScript = `document.getElementById("f").submit()`

var sloScriptHash = func() string {
	sum := sha256.Sum256([]byte(sloScript))
	return base64.StdEncoding.EncodeToString(sum[:])
}()

func writeSLOForm(w http.ResponseWriter, f *auth.SLOForm) {
	origin := f.Action
	if u, err := url.Parse(f.Action); err == nil {
		origin = u.Scheme + "://" + u.Host
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'sha256-"+sloScriptHash+"'; form-action "+origin+"; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>Signed out</title>`+
		`<form id="f" method="post" action="`+html.EscapeString(f.Action)+`"><input type="hidden" name="`+f.Field+`" value="`+html.EscapeString(f.Value)+`">`+
		`<input type="hidden" name="RelayState" value="`+html.EscapeString(f.Relay)+`"><noscript><button type="submit">Continue</button></noscript></form>`+
		`<script>`+sloScript+`</script>`)
}

func (s *server) samlMetadata(c *call) {
	xml, err := s.auth.SAMLMetadata(c.r.PathValue("slug"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Content-Type", "application/samlmetadata+xml")
	c.w.Header().Set("Cache-Control", "no-store")
	c.w.Write(xml)
}

// --- passkeys ----------------------------------------------------------------------------

func (s *server) passkeyBegin(c *call) {
	var req struct {
		Username string `json:"username"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	id, as, err := s.auth.PasskeyBegin(c.r.Context(), req.Username, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ceremony string `json:"ceremony"`
		Options  any    `json:"options"`
	}{id, as.Response})
}

func (s *server) passkeyFinish(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, authBodyLimit)
	res, err := s.auth.PasskeyFinish(c.r.Context(), c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.startSession(c, res.Token)
	user, hold, ok := s.signedIn(c, *res.User, res.Held, res.HeldBy)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		signInAnswer
		Return string `json:"return"`
	}{signInAnswer{User: user, Hold: hold, Restricted: res.Restricted}, auth.SafeReturn(c.r.URL.Query().Get("return"))})
}

func (s *server) listAccountPasskeys(c *call) {
	l, err := s.auth.Passkeys(c.r.Context(), c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Passkeys []passkeyResp `json:"passkeys"`
	}{toPasskeys(l)})
}

func (s *server) accountPasskeyBegin(c *call) {
	var req struct {
		Name string `json:"name"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	id, cc, err := s.auth.PasskeyRegisterBegin(c.r.Context(), c.p, req.Name)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ceremony string `json:"ceremony"`
		Options  any    `json:"options"`
	}{id, cc.Response})
}

func (s *server) accountPasskeyFinish(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, authBodyLimit)
	l, err := s.auth.PasskeyRegisterFinish(c.r.Context(), c.p, c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.auth.NoteAccount(c.r.Context(), c.user(), mail.NoticePasskeyAdded, langOf(c, ""))
	writeJSON(c.w, http.StatusCreated, struct {
		Passkeys []passkeyResp `json:"passkeys"`
	}{toPasskeys(l)})
}

func (s *server) renameAccountPasskey(c *call) {
	var req struct {
		Name string `json:"name"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	v, err := s.auth.RenamePasskey(c.r.Context(), c.user().ID, c.r.PathValue("id"), req.Name)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toPasskeys([]auth.PasskeyView{*v})[0])
}

func (s *server) deleteAccountPasskey(c *call) {
	if err := s.auth.DeletePasskey(c.r.Context(), c.p, c.user().ID, c.r.PathValue("id"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	s.auth.NoteAccount(c.r.Context(), c.user(), mail.NoticePasskeyRemoved, langOf(c, ""))
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) listUserPasskeys(c *call) {
	if !s.heldAccount(c, authz.TenantUsersRead) {
		return
	}
	l, err := s.auth.UserPasskeys(c.r.Context(), c.reach(), c.r.PathValue("id"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Passkeys []passkeyResp `json:"passkeys"`
	}{toPasskeys(l)})
}

func (s *server) deleteUserPasskey(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersManage) {
		return
	}
	if err := s.auth.DeletePasskey(c.r.Context(), c.p, c.r.PathValue("id"), c.r.PathValue("passkey"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// --- administration -------------------------------------------------------------------------

// securityBody is what GET /api/admin/security shows: what the sign-in policy
// means now (the policy itself is under /api/admin/settings) and the captcha's
// keys, the secret only as set or not.
func (s *server) securityBody(v *auth.SecurityView) any {
	type notice struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Slug    string `json:"slug,omitempty"`
		Field   string `json:"field,omitempty"`
	}
	notices := make([]notice, len(v.Notices))
	for i, n := range v.Notices {
		notices[i] = notice{n.Code, n.Message, n.Slug, n.Field}
	}
	return map[string]any{
		"login":          map[string]any{"effectiveMode": v.EffectiveMode, "ssoOnlyInEffect": v.SSOOnlyInEffect, "ssoAvailable": v.SSOAvailable},
		"passkeys":       map[string]any{"available": v.PasskeysAvailable, "required": v.Required, "requiredWithout": v.RequiredWithout},
		"captcha":        map[string]any{"siteKey": v.CaptchaSiteKey, "hasSecret": v.CaptchaHasSecret},
		"passwordAdmins": v.PasswordAdmins,
		"notices":        notices,
	}
}

func (s *server) adminGetSecurity(c *call) {
	v, err := s.auth.SecurityView(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.securityBody(v))
}

// adminPutSecurity sets the captcha provider's keys, the part of the sign-in
// policy that is not a setting. The secret is write-only.
func (s *server) adminPutSecurity(c *call) {
	var req struct {
		Captcha *struct {
			SiteKey *string `json:"siteKey"`
			Secret  *string `json:"secret"`
		} `json:"captcha"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Captcha == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give captcha: {siteKey, secret}. The rest of the sign-in policy is under /api/admin/settings.")
		return
	}
	if err := s.auth.UpdateCaptchaKeys(c.r.Context(), c.user().ID, s.auth.ClientAddr(c.r), req.Captcha.SiteKey, req.Captcha.Secret); err != nil {
		s.fail(c.w, err)
		return
	}
	s.adminGetSecurity(c)
}
