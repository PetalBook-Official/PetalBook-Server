package api

import (
	"net/http"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
)

// Re-verification for high-risk actions (docs/api.md, "Re-verification for
// high-risk actions"). The rule is auth.Service.Fresh; this file is the routes
// that make a session fresh, the one helper every high-risk handler calls, and
// the pinned lists of what asks.

// reverifyRoutes: all need a session, and are used by an organisation's closed gate too (the person verifies
// themselves, not an organisation).
var reverifyRoutes = []route{
	{"GET", "/api/session/reverify", signedIn.always(), true, false, false, (*server).getReverify},
	{"POST", "/api/session/reverify/password", signedIn.always(), true, false, false, (*server).reverifyPassword},
	{"POST", "/api/session/reverify/passkey/begin", signedIn.always(), true, false, false, (*server).reverifyPasskeyBegin},
	{"POST", "/api/session/reverify/passkey/finish", signedIn.always(), true, false, false, (*server).reverifyPasskeyFinish},
	{"POST", "/api/session/reverify/email/begin", signedIn.always(), true, false, false, (*server).reverifyEmailBegin},
	{"POST", "/api/session/reverify/email/finish", signedIn.always(), true, false, false, (*server).reverifyEmailFinish},
	{"POST", "/api/session/reverify/signin/start", signedIn.always(), true, false, false, (*server).reverifySignInStart},
}

func init() { routeTable = append(routeTable, reverifyRoutes...) }

// highRiskRoutes are the routes that always ask for a fresh session, enforced
// in one place (handle): a person's own account and the organisations' protected
// administration. TestHighRiskRoutesArePinned holds the list: a route joins it
// on purpose.
var highRiskRoutes = map[string]bool{
	"DELETE /api/admin/guests/held": true, // texts of guests that are nowhere else
	// A person's own account.
	"POST /api/account/password":         true,
	"POST /api/account/passkeys/begin":   true,
	"POST /api/account/passkeys/finish":  true,
	"DELETE /api/account/passkeys/{id}":  true,
	"POST /api/account/emails":           true,
	"POST /api/account/emails/primary":   true,
	"DELETE /api/account/emails/{email}": true,
	"POST /api/account/tokens":           true,
	// A person's account data: a copy of what the server holds about the account.
	"POST /api/account/export": true,
	// Deleting one's own account, in 7 days or now.
	"POST /api/account/deletion": true,
	// An export of spaces by the administration takes the data of many spaces out of the server.
	"POST /api/admin/exports": true,
	// An organisation's SCIM token makes people and groups there: its secret is shown once.
	"POST /api/admin/tenant/scim/tokens": true,
	// An organisation's emergency accounts, its provider and its verified domain.
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency": true,
	"DELETE /api/admin/tenants/{tenant}/providers/{id}":      true,
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}":    true,
	// What makes a way in for someone else. The site's sender of mail carries every code and reset link, so
	// whoever points it elsewhere reads them; whoever answers for a sign-in provider signs in as the people linked
	// to it, or as anyone whose address it asserts on a domain it serves. Changing either is asked of the
	// administrator as changing a password is asked of a person.
	"PUT /api/admin/mail":                           true,
	"POST /api/admin/providers":                     true,
	"PUT /api/admin/providers/{id}":                 true,
	"PATCH /api/admin/providers/{id}":               true,
	"DELETE /api/admin/providers/{id}":              true,
	"POST /api/admin/providers/{id}/manifest":       true,
	"POST /api/admin/providers/{id}/manifest/retry": true,
	// The signing key of a SAML provider: a new one is published to the identity provider and then signs.
	"POST /api/admin/providers/{id}/saml/rotate":                         true,
	"DELETE /api/admin/providers/{id}/saml/rotate":                       true,
	"POST /api/admin/providers/{id}/saml/rotate/finish":                  true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":        true,
	"DELETE /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":      true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate/finish": true,
	"PUT /api/admin/security":                                            true,
	"POST /api/admin/tenants/{tenant}/providers":                         true,
	"PATCH /api/admin/tenants/{tenant}/providers/{id}":                   true,
	// An organisation's custom roles: making, changing, deleting and giving one changes what people may do.
	"POST /api/admin/tenants/{tenant}/roles":                                 true,
	"PATCH /api/admin/tenants/{tenant}/roles/{id}":                           true,
	"DELETE /api/admin/tenants/{tenant}/roles/{id}":                          true,
	"PUT /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}":    true,
	"DELETE /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": true,
}

// highRiskPurpose are the routes of highRiskRoutes that ask for a verification made for them alone, every time,
// which the act uses up (auth.FreshFor): neither the sign-in nor a verification for something else is enough.
var highRiskPurpose = map[string]string{
	"POST /api/account/password": auth.ForPassword,
}

// highRiskInHandler are the routes whose handler calls requireFresh itself, after its own checks: it asks only
// for some requests (the condition said here), or only of who may act at all (a site administrator on another
// person's account is asked once found allowed, so nobody else is told anything). Pinned with the list above.
var highRiskInHandler = map[string]string{
	"PATCH /api/account":                             "the request changes the primary address",
	"POST /api/account/links/{provider}/start":       "the purpose is signin",
	"DELETE /api/account/links/{id}":                 "the link is a sign-in",
	"POST /api/oauth/consent":                        "the request approves",
	"POST /api/users/{id}/password":                  "a site administrator sets a temporary password",
	"POST /api/users/{id}/password-reset":            "a site administrator mails a reset link",
	"DELETE /api/users/{id}/passkeys/{passkey}":      "a site administrator deletes a passkey",
	"DELETE /api/users/{id}":                         "a site administrator deletes an account",
	"PATCH /api/users/{id}":                          "a site administrator changes how the person signs in: the username, the role, the address or its verification, the passkey rule, the state or the site administration",
	"PUT /api/admin/tenants/{tenant}/settings/{key}": "the key is a rule of signing in or of who may join (signin.*, registration.*), or lets people without an account edit pages (sharing.guestEdit, but for turning it off)",
	"PUT /api/admin/settings/{key}":                  "the key is a rule of signing in or of who may join (signin.*, registration.*), or lets people without an account edit pages (sharing.guestEdit, but for turning it off)",
	"DELETE /api/users/{id}/sessions":                "a site administrator ends the person's sessions",
	"DELETE /api/users/{id}/sessions/{session}":      "a site administrator ends a session of the person",
	"DELETE /api/users/{id}/links/{link}":            "a site administrator removes a linked sign-in",
	// An administrator who makes an account, or an administrator, makes a way in: the account's link sets its
	// password and proves its address, and an administrator can do all the above. Asked in the organisation the
	// request names, once found allowed there (a fresh single sign-on of it counts, as for orgHighRisk).
	"POST /api/admin/users":                          "an administrator makes an account (its link sets the password and proves the address)",
	"POST /api/invites":                              "the invitation makes an administrator, of the organisation or of the site",
	"POST /api/admin/members/batch":                  "a row invites an administrator",
	"PATCH /api/admin/tenants/{tenant}/members/{id}": "the member becomes an active administrator",
	"POST /api/admin/offline-copies/remove":          "what a device has not sent yet is lost with the copy",
	"POST /api/admin/bulk":                           "the confirmed action's single twin asks (bulkTwins)",
}

// bulkTwins is the single route each confirmed action is, done for one item: POST /api/admin/bulk asks for a fresh
// session for an action exactly when its twin asks (bulkHighRisk), so a bulk action cannot do what its twin would
// refuse. TestEveryConfirmedActionHasASingleTwin holds that every confirmed action has one, and that it is a route.
var bulkTwins = map[string]string{
	"delete_spaces":       "DELETE /api/admin/spaces/{space}",
	"disable_spaces":      "POST /api/admin/spaces/{space}/disable",
	"enable_spaces":       "POST /api/admin/spaces/{space}/enable",
	"evict":               "POST /api/admin/spaces/{space}/evict",
	"move_storage":        "POST /api/spaces/{space}/storage/move",
	"rebuild_site":        "POST /api/admin/storage/site-target/rebuild",
	"pin":                 "PUT /api/admin/spaces/{space}/storage",
	"unpin":               "PUT /api/admin/spaces/{space}/storage",
	"purge":               "DELETE /api/admin/recycle/{item}",
	"restore":             "POST /api/admin/recycle/{item}/restore",
	"export":              "POST /api/admin/exports",
	"delete_users":        "DELETE /api/users/{id}",
	"disable_users":       "PATCH /api/users/{id}", // with disabled: a change of the state asks either way
	"enable_users":        "PATCH /api/users/{id}",
	"change_capabilities": "PUT /api/admin/settings/{key}",
	"domain_join_off":     "PATCH /api/admin/tenants/{tenant}/domains/{domain}",
	"set_emergency":       "PUT /api/admin/tenants/{tenant}/members/{id}/emergency",
}

// bulkHighRisk says whether a confirmed action asks for a fresh session: whether its single twin does.
func bulkHighRisk(action string) bool {
	twin := bulkTwins[action]
	_, inHandler := highRiskInHandler[twin]
	return highRiskRoutes[twin] || inHandler
}

// orgHighRisk are the routes of highRiskRoutes of an organisation: they ask for a fresh
// session or a fresh single sign-on of the organisation (auth.FreshIn).
var orgHighRisk = map[string]bool{
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency":                 true,
	"DELETE /api/admin/tenants/{tenant}/providers/{id}":                      true,
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}":                    true,
	"POST /api/admin/tenants/{tenant}/providers":                             true,
	"PATCH /api/admin/tenants/{tenant}/providers/{id}":                       true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":            true,
	"DELETE /api/admin/tenants/{tenant}/providers/{id}/saml/rotate":          true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/saml/rotate/finish":     true,
	"POST /api/admin/tenants/{tenant}/roles":                                 true,
	"PATCH /api/admin/tenants/{tenant}/roles/{id}":                           true,
	"DELETE /api/admin/tenants/{tenant}/roles/{id}":                          true,
	"PUT /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}":    true,
	"DELETE /api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}": true,
}

// signInRule says whether a setting is a rule of signing in or of who may join: changing one is high-risk, at the
// site and in an organisation (a looser rule is a way in; a tighter one can shut people out).
func signInRule(key string) bool {
	return strings.HasPrefix(key, "signin.") || strings.HasPrefix(key, "registration.")
}

// opensToGuests says whether a change may turn on that people without an account edit pages:
// a way in for everybody, so it is high-risk. Turning it off is not.
func opensToGuests(key string, ch settings.Change) bool {
	return key == settings.SharingGuestEdit && !(ch.HasValue && ch.Value == false && !ch.HasLower && !ch.HasSiteRule)
}

// reverifyBody is the 403 reverify_required: what the person can verify with.
// With a purpose, the verification has to be made for it.
func (s *server) reverifyRequired(c *call, purpose string) {
	body := struct {
		errorBody
		Purpose string `json:"purpose,omitempty"`
	}{errorBody: errorBody{Error: "reverify_required", Message: "Verify yourself again to do this: your sign-in is more than ten minutes old."}}
	if purpose != "" {
		body.Message, body.Purpose = "Verify yourself to do this. It is asked every time.", purpose
	}
	if v, err := s.auth.ReverifyView(c.r.Context(), c.p, purpose); err == nil {
		body.Methods = v.Methods
		if len(v.SignIn) > 0 {
			body.SignIn = v.SignIn
		}
	}
	writeJSON(c.w, http.StatusForbidden, body)
}

// requireFresh is the one helper every high-risk handler calls: it answers 403
// reverify_required, with the methods the person has, and returns false unless
// the session is fresh (auth.Service.Fresh). A credential is never fresh;
// single-user mode has no accounts to protect.
func (s *server) requireFresh(c *call) bool { return s.requireFreshOf(c, "") }

// requireFreshOf is requireFresh for a purpose: the session has to have been verified for it (auth.Service.FreshFor).
func (s *server) requireFreshOf(c *call, purpose string) bool {
	if s.single || s.auth == nil || s.auth.FreshFor(c.p, purpose).Fresh {
		return true
	}
	s.reverifyRequired(c, purpose)
	return false
}

// requireFreshIn is requireFresh for an act in an organisation: a fresh single sign-on of the organisation counts too.
func (s *server) requireFreshIn(c *call, tenant string) bool {
	if s.single || s.auth == nil || s.auth.FreshIn(c.r.Context(), c.p, tenant) {
		return true
	}
	s.reverifyRequired(c, "")
	return false
}

// requireFreshFor is requireFreshIn, except for what reaches beyond the organisation (making a site
// administrator): that asks the session itself, whatever organisation the request names.
func (s *server) requireFreshFor(c *call, tenant string, site bool) bool {
	if site {
		return s.requireFresh(c)
	}
	return s.requireFreshIn(c, tenant)
}

// highRiskGate is asked by handle for the routes of highRiskRoutes, after the
// caller was found allowed to use the route (nothing is told to anyone else).
func (s *server) highRiskGate(c *call, rt route) bool {
	key := rt.method + " " + rt.pattern
	if !highRiskRoutes[key] {
		return true
	}
	if orgHighRisk[key] {
		return s.requireFreshIn(c, c.r.PathValue("tenant"))
	}
	return s.requireFreshOf(c, highRiskPurpose[key])
}

// --- the routes ---------------------------------------------------------------------------

type reverifyAnswer struct {
	Fresh     bool                `json:"fresh"`
	Until     string              `json:"until,omitempty"`
	Method    string              `json:"method,omitempty"`
	Window    int                 `json:"windowSeconds"`
	Methods   []string            `json:"methods"`
	Addresses []string            `json:"addresses"`
	SignIn    []auth.SignInOption `json:"signin"`
}

// purposeKnown answers 400 for a purpose there is no verification for.
func purposeKnown(c *call, purpose string) bool {
	if auth.KnownPurpose(purpose) {
		return true
	}
	writeError(c.w, http.StatusBadRequest, "invalid", "Purpose is password, or left out.")
	return false
}

func (s *server) reverifyAnswer(c *call, purpose string) (*reverifyAnswer, bool) {
	v, err := s.auth.ReverifyView(c.r.Context(), c.p, purpose)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	out := &reverifyAnswer{Fresh: v.Fresh, Method: v.Method, Window: int(auth.Window(purpose) / time.Second), Methods: v.Methods, Addresses: v.Addresses, SignIn: v.SignIn}
	if out.SignIn == nil {
		out.SignIn = []auth.SignInOption{}
	}
	if !v.Until.IsZero() {
		out.Until = rfc3339(v.Until)
	}
	return out, true
}

// getReverify is GET /api/session/reverify: the ways this person can verify again, and whether the session is fresh,
// for the purpose if one is named.
func (s *server) getReverify(c *call) {
	purpose := c.r.URL.Query().Get("purpose")
	if !purposeKnown(c, purpose) {
		return
	}
	s.answerReverified(c, purpose)
}

// answerReverified is the answer of every way that succeeded: the session's new state.
func (s *server) answerReverified(c *call, purpose string) {
	if out, ok := s.reverifyAnswer(c, purpose); ok {
		writeJSON(c.w, http.StatusOK, out)
	}
}

func (s *server) reverifyPassword(c *call) {
	var req struct {
		Password string `json:"password"`
		Purpose  string `json:"purpose"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) || !purposeKnown(c, req.Purpose) {
		return
	}
	if err := s.auth.ReverifyPassword(c.r.Context(), c.p, req.Password, req.Purpose, s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c, req.Purpose)
}

// answerFresh answers with the state the session has after it was made fresh. The principal of this request
// holds the proofs as they were, so the state is read again.
func (s *server) answerFresh(c *call, purpose string) {
	p, err := s.principal(c.r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.p = p
	s.answerReverified(c, purpose)
}

func (s *server) reverifyPasskeyBegin(c *call) {
	var req struct {
		Purpose string `json:"purpose"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) || !purposeKnown(c, req.Purpose) {
		return
	}
	id, as, err := s.auth.ReverifyPasskeyBegin(c.r.Context(), c.p, req.Purpose, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ceremony string `json:"ceremony"`
		Options  any    `json:"options"`
	}{id, as.Response})
}

func (s *server) reverifyPasskeyFinish(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, authBodyLimit)
	purpose, err := s.auth.ReverifyPasskeyFinish(c.r.Context(), c.p, c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c, purpose)
}

func (s *server) reverifyEmailBegin(c *call) {
	var req struct {
		Address string `json:"address"`
		Purpose string `json:"purpose"`
		Lang    string `json:"lang"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) || !purposeKnown(c, req.Purpose) {
		return
	}
	to, expires, err := s.auth.ReverifyEmailBegin(c.r.Context(), c.p, strings.TrimSpace(req.Address), req.Purpose, langOf(c, req.Lang), s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Sent    bool   `json:"sent"`
		Address string `json:"address"`
		Expires string `json:"expires"`
	}{true, to, rfc3339(expires)})
}

func (s *server) reverifyEmailFinish(c *call) {
	var req struct {
		Code string `json:"code"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	purpose, err := s.auth.ReverifyEmailFinish(c.r.Context(), c.p, req.Code, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c, purpose)
}

// reverifySignInStart begins a verification at a linked provider, for a purpose: the address to send the browser to,
// or, in the page of an app, the ticket the app begins it with, as for a link (accountLinkStart).
func (s *server) reverifySignInStart(c *call) {
	var req struct {
		Provider string `json:"provider"`
		Purpose  string `json:"purpose"`
		Return   string `json:"return"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) || !purposeKnown(c, req.Purpose) {
		return
	}
	res, err := s.auth.ReverifySignInBegin(c.r.Context(), c.p, req.Provider, req.Purpose, req.Return, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if c.p.Device != "" {
		s.linkInApp(c, res.Slug, req.Purpose)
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
