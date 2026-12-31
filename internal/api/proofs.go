package api

import (
	"net/http"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// An organisation's sign-in rules gate entering it (3.7, docs/api.md "Security
// rules per organisation"): auth.GateOf says whether the request's session
// proved itself to a tenant, from memory, and this file is where the API asks
// it. handle asks for every route that needs a session, of the tenant the
// request acts in, the tenant its path names and the tenant of its space; a
// handler that binds something to a tenant the request names in its body (a
// token, an OAuth grant) asks with enter, and one that lists across tenants
// leaves out what closed tells it to.

// proofFree are the routes a session uses whatever organisation the request
// names and whatever that organisation asks of it: what the app needs to show
// the verification step and to take it (the account, its passkeys, the
// session's choice of organisation, the verification itself). Everything else
// that needs a session is gated. (Public routes are not gated: the session,
// the sign-in and the start of a single sign-on are among them, and
// GET /api/meta lists no space of an organisation that is closed.)
var proofFree = map[string]bool{
	"PUT /api/session/tenant": true,
	// The pages a person opened by a link are their own list, whatever organisation they are in.
	"GET /api/shared":                    true,
	"DELETE /api/shared/{space}/{id}/me": true,
	"DELETE /api/shared/{space}/me":      true,
	// Carrying the session to another host (5.14) is the session's own; what an organisation asks is asked on the other side.
	"POST /api/session/handoff": true,
	// Agreeing to changed terms needs no organisation's proof, whichever the request acts in (terms.go).
	"POST /api/account/terms": true,
	// Leaving an organisation needs none of its proofs: nobody is kept in by what they cannot verify.
	"GET /api/account/tenants/{tenant}/leave": true,
	"POST /api/account/invites/accept":        true,
	"GET /api/account/joinable":               true,
	"POST /api/join-requests":                 true,
	"POST /api/tenants":                       true,
	"DELETE /api/account/join-requests/{id}":  true,
	"DELETE /api/account/tenants/{tenant}":    true,
	"GET /api/account":                        true,
	"GET /api/account/passkeys":               true,
	"POST /api/account/passkeys/begin":        true,
	"POST /api/account/passkeys/finish":       true,
	"PATCH /api/account/passkeys/{id}":        true,
	"DELETE /api/account/passkeys/{id}":       true,
	"POST /api/session/verify/passkey/begin":  true,
	"POST /api/session/verify/passkey/finish": true,
	// The person verifies themselves again, whatever organisation they are in.
	"GET /api/session/reverify":                 true,
	"POST /api/session/reverify/password":       true,
	"POST /api/session/reverify/passkey/begin":  true,
	"POST /api/session/reverify/passkey/finish": true,
	"POST /api/session/reverify/email/begin":    true,
	"POST /api/session/reverify/email/finish":   true,
	"POST /api/session/reverify/signin/start":   true,
	// Asked from an organisation that closes the way in: the person has no proof of it yet.
	"POST /api/session/emergency/begin":  true,
	"POST /api/session/emergency/finish": true,
}

// scopedRoutes are the routes outside a space and outside an organisation's
// administration that a session for one organisation only (auth.ScopedTo) may
// use: what entering and working in that organisation needs (its spaces, its
// people and groups, its settings, the person's notifications there, choosing
// it as the current one), reading the session (which then lists that
// organisation alone), signing out, and starting a sign-in or a verification
// (the person signs in properly by these). Nothing of the account (its page,
// addresses, passkeys, sign-ins, tokens, grants, preferences, connections,
// usage), no other organisation and no personal home: the person's own way in
// opens those, and whoever controls the organisation's identity provider
// reaches none of them.
var scopedRoutes = map[string]bool{
	// What is read in the organisation is reported from there.
	"POST /api/reports": true,
	// An app that signs in with it, and the routes of its device (below).
	"POST /api/app/signin": true, appFinishRoute: true,
	"GET /api/meta": true, "GET /api/session": true, "POST /api/login": true, "POST /api/logout": true,
	// A session on the organisation's host agrees to its terms there.
	"POST /api/account/terms": true,
	"PUT /api/session/tenant": true, "GET /api/spaces": true, "GET /api/search": true,
	"GET /api/groups": true, "GET /api/people": true, "GET /api/settings": true,
	"GET /api/notifications": true, "GET /api/notifications/unread": true, "POST /api/notifications/read": true,
	"GET /api/auth/providers": true, "POST /api/auth/discover": true, "GET /api/captcha": true,
	"GET /api/auth/{kind}/{slug}/start": true, "POST /api/auth/{kind}/{slug}/start": true,
	"GET /api/auth/oidc/{slug}/callback": true, "POST /api/auth/oidc/{slug}/callback": true,
	"GET /api/auth/github/{slug}/callback": true, "GET /api/auth/oauth2/{slug}/callback": true,
	"POST /api/auth/saml/{slug}/acs": true, "GET /api/auth/saml/{slug}/metadata": true,
	"GET /api/auth/saml/{slug}/slo": true, "POST /api/auth/saml/{slug}/slo": true,
	"POST /api/auth/passkey/begin": true, "POST /api/auth/passkey/finish": true,
	"POST /api/session/verify/passkey/begin": true, "POST /api/session/verify/passkey/finish": true,
}

// scopedRouteAllowed says whether a session that is for one organisation only
// (auth.ScopedTo) may use a route at all. It is an allow-list: scopedRoutes,
// the routes of a space (each entered by its space's organisation, which the
// gate lets be that one only), those of a device (which leave out and refuse what the
// gate closes), and an organisation's administration (a tenant
// key, acting in the organisation the gate lets in; never a write to an
// account by its id). A route added later is refused until it is let in here.
// What acts in an organisation is then the gate's (auth.GateOf).
func scopedRouteAllowed(rt route) bool {
	switch {
	case scopedRoutes[rt.method+" "+rt.pattern], rt.access.kind == kindSpace, rt.access.device:
		return true
	case rt.access.kind != kindKey:
		return false
	case strings.HasPrefix(rt.pattern, "/api/users/") && rt.method != http.MethodGet:
		return false
	}
	// A route that a site key also admits is still the organisation's (a scoped
	// session never holds one).
	return rt.access.key.Scope() == authz.ScopeTenant
}

// verifyResp is what an organisation asks of a session that has not proved
// itself to it: the code a request into it answers with, the ways to lift it
// in this session ("sso", "passkey"; none for a disabled organisation), and,
// for its single sign-on, where it starts and the provider's name.
type verifyResp struct {
	Code     string   `json:"code"`
	Methods  []string `json:"methods"`
	Start    string   `json:"start,omitempty"`
	Provider string   `json:"provider,omitempty"`
	// Emergency: the person is an emergency account of the organisation and may ask for emergency entry.
	Emergency bool `json:"emergency,omitempty"`
	// EmergencyPassword: the person is an emergency account of the organisation, but emergency entry starts from a
	// session signed in with their password, and this one was not.
	EmergencyPassword bool `json:"emergencyPassword,omitempty"`
	// Until is when the emergency proof the session holds ends (code emergency_scope).
	Until string `json:"until,omitempty"`
}

func toVerify(g auth.Gate) *verifyResp {
	if g.Open() {
		return nil
	}
	m := g.Methods
	if m == nil {
		m = []string{}
	}
	v := &verifyResp{Code: g.Code, Methods: m, Start: g.Start, Provider: g.Provider, Emergency: g.Emergency, EmergencyPassword: g.EmergencyPassword}
	if !g.Until.IsZero() {
		v.Until = rfc3339(g.Until)
	}
	return v
}

// gateOf is the gate of a tenant for the request's own session.
func (s *server) gateOf(c *call, tenant string) auth.Gate {
	if s.single || s.auth == nil || c.self == nil {
		return auth.Gate{}
	}
	return s.auth.GateOf(c.r.Context(), c.self, tenant)
}

// proofFor is how the request's own session stands to a tenant, for the token or the grant it makes there
// (auth.Service.ProofFor); none in single-user mode.
func (s *server) proofFor(c *call, tenant string) store.Proof {
	if s.single || s.auth == nil || c.self == nil {
		return store.Proof{}
	}
	return s.auth.ProofFor(c.r.Context(), c.self, tenant)
}

// closed reports that the request's session may not act in the tenant now.
func (s *server) closed(c *call, tenant string) bool {
	if !s.gateOf(c, tenant).Open() {
		return true
	}
	// A context whose terms the person has not agreed to lists nothing either (terms.go).
	if s.single || s.auth == nil || c.self == nil {
		return false
	}
	due, err := s.auth.TermsDue(c.r.Context(), c.self.User.ID, tenant)
	return err != nil || due != nil
}

// enter reports whether the request's session may act in the tenant; it
// answers the refusal otherwise: 403 tenant_sso_required with start, 403
// passkey_required, 401 session_expired_for_tenant or 403 tenant_disabled,
// each with the tenant and what lifts it.
func (s *server) enter(c *call, tenant string) bool {
	g := s.gateOf(c, tenant)
	if g.Open() {
		// Open to the session: then to the person, who has agreed to its terms (terms.go).
		return s.termsGate(c, tenant)
	}
	// An emergency proof reaches the routes emergencyRoutes lists, and no other.
	if g.Code == auth.GateEmergency && c.emergencyOK {
		c.emergencyIn = tenant
		// An emergency proof is a way into the organisation, not out of its terms (terms.go).
		return s.termsGate(c, tenant)
	}
	refuseGate(c, g)
	return false
}

// refuseGate answers what a closed gate refuses. A device is never told so with 401: its
// credential is good, and would be given up.
func refuseGate(c *call, g auth.Gate) {
	e := g.Error()
	if isApp(c.p) && e.Status == http.StatusUnauthorized {
		e.Status = http.StatusForbidden
	}
	body := errorBody{Error: e.Code, Message: e.Msg, Tenant: g.Tenant, Start: g.Start}
	if v := toVerify(g); v != nil {
		body.Verify = v
	}
	writeJSON(c.w, e.Status, body)
}

// verifyPasskeyBegin answers POST /api/session/verify/passkey/begin: the
// signed-in person presents one of their passkeys to this session, for the
// organisation they name (tenant, an id or a slug; none: the passkey is only
// recorded as presented).
func (s *server) verifyPasskeyBegin(c *call) {
	var req struct {
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	tenant := ""
	if name := strings.TrimSpace(req.Tenant); name != "" {
		id, ok := s.resolveTenant(name)
		if !ok || id == store.DefaultTenantID || !mayAct(c.p, id) {
			tenantNotFound(c)
			return
		}
		tenant = id
	}
	id, as, err := s.auth.VerifyPasskeyBegin(c.r.Context(), c.p, tenant)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ceremony string `json:"ceremony"`
		Options  any    `json:"options"`
	}{id, as.Response})
}

// verifyPasskeyFinish answers POST /api/session/verify/passkey/finish?ceremony=:
// 204, and the session has presented a passkey (and the organisation's proof
// by it).
func (s *server) verifyPasskeyFinish(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, authBodyLimit)
	if err := s.auth.VerifyPasskeyFinish(c.r.Context(), c.p, c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}
