package api

import (
	"net/http"
	"strings"
	"time"

	"petalbook.app/server/internal/auth"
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
}

func init() { routeTable = append(routeTable, reverifyRoutes...) }

// highRiskRoutes are the routes that always ask for a fresh session, enforced
// in one place (handle): a person's own account and the organisations' protected
// administration. TestHighRiskRoutesArePinned holds the list: a route joins it
// on purpose.
var highRiskRoutes = map[string]bool{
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
	"PUT /api/admin/tenants/{tenant}/settings/{key}": "the key is a rule of signing in or of who may join (signin.*, registration.*)",
	"PUT /api/admin/settings/{key}":                  "the key is a rule of signing in or of who may join (signin.*, registration.*)",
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

// reverifyBody is the 403 reverify_required: what the person can verify with.
func (s *server) reverifyRequired(c *call) {
	body := errorBody{Error: "reverify_required", Message: "Verify yourself again to do this: your sign-in is more than ten minutes old."}
	if v, err := s.auth.ReverifyView(c.r.Context(), c.p); err == nil {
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
func (s *server) requireFresh(c *call) bool {
	if s.single || s.auth == nil || s.auth.Fresh(c.p).Fresh {
		return true
	}
	s.reverifyRequired(c)
	return false
}

// requireFreshIn is requireFresh for an act in an organisation: a fresh single sign-on of the organisation counts too.
func (s *server) requireFreshIn(c *call, tenant string) bool {
	if s.single || s.auth == nil || s.auth.FreshIn(c.r.Context(), c.p, tenant) {
		return true
	}
	s.reverifyRequired(c)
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
	return s.requireFresh(c)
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

func (s *server) reverifyAnswer(c *call) (*reverifyAnswer, bool) {
	v, err := s.auth.ReverifyView(c.r.Context(), c.p)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	out := &reverifyAnswer{Fresh: v.Fresh, Method: v.Method, Window: int(auth.StepUpWindow / time.Second), Methods: v.Methods, Addresses: v.Addresses, SignIn: v.SignIn}
	if out.SignIn == nil {
		out.SignIn = []auth.SignInOption{}
	}
	if !v.Until.IsZero() {
		out.Until = rfc3339(v.Until)
	}
	return out, true
}

// getReverify is GET /api/session/reverify: the ways this person can verify again, and whether the session is fresh.
func (s *server) getReverify(c *call) {
	if out, ok := s.reverifyAnswer(c); ok {
		writeJSON(c.w, http.StatusOK, out)
	}
}

// answerReverified is the answer of every way that succeeded: the session's new state.
func (s *server) answerReverified(c *call) {
	if out, ok := s.reverifyAnswer(c); ok {
		writeJSON(c.w, http.StatusOK, out)
	}
}

func (s *server) reverifyPassword(c *call) {
	var req struct {
		Password string `json:"password"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if err := s.auth.ReverifyPassword(c.r.Context(), c.p, req.Password, s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c)
}

// answerFresh answers with the state the session has after it was made fresh. The principal of this request
// holds the proofs as they were, so the state is read again.
func (s *server) answerFresh(c *call) {
	p, err := s.principal(c.r)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.p = p
	s.answerReverified(c)
}

func (s *server) reverifyPasskeyBegin(c *call) {
	id, as, err := s.auth.ReverifyPasskeyBegin(c.r.Context(), c.p, s.auth.ClientAddr(c.r))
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
	if err := s.auth.ReverifyPasskeyFinish(c.r.Context(), c.p, c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r); err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c)
}

func (s *server) reverifyEmailBegin(c *call) {
	var req struct {
		Address string `json:"address"`
		Lang    string `json:"lang"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	to, expires, err := s.auth.ReverifyEmailBegin(c.r.Context(), c.p, strings.TrimSpace(req.Address), langOf(c, req.Lang), s.auth.ClientAddr(c.r))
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
	if err := s.auth.ReverifyEmailFinish(c.r.Context(), c.p, req.Code, s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	s.answerFresh(c)
}
