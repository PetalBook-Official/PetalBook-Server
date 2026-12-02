package api

import (
	"errors"
	"net/http"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// Emergency accounts (3.7, docs/api.md "Emergency accounts"): designating one
// (a membership's flag), and using one (emergency entry to an organisation that
// requires its single sign-on).

// emergencyRoutes are the routes an emergency proof reaches, and no others: an
// organisation's administration (its settings, members, invitations, domains,
// sign-in providers and audit log). Nothing that reads or writes a space, a
// page, sync, search, a token or a grant, an MCP call, the organisation's
// people and groups lists, its storage, exports or recycle bin, or an account is
// here: a route added later is refused to an emergency proof until it is listed,
// and TestAnEmergencyProofReachesAdministrationOnly pins the list.
var emergencyRoutes = map[string]bool{
	"GET /api/admin/tenants/{tenant}":                             true,
	"PATCH /api/admin/tenants/{tenant}":                           true,
	"GET /api/admin/tenants/{tenant}/overview":                    true,
	"GET /api/admin/tenants/{tenant}/settings":                    true,
	"PUT /api/admin/tenants/{tenant}/settings/{key}":              true,
	"GET /api/admin/tenants/{tenant}/secrets":                     true,
	"PUT /api/admin/tenants/{tenant}/secrets/{name}":              true,
	"DELETE /api/admin/tenants/{tenant}/secrets/{name}":           true,
	"GET /api/admin/tenants/{tenant}/domains":                     true,
	"POST /api/admin/tenants/{tenant}/domains":                    true,
	"POST /api/admin/tenants/{tenant}/domains/{domain}/verify":    true,
	"POST /api/admin/tenants/{tenant}/domains/{domain}/code":      true,
	"PATCH /api/admin/tenants/{tenant}/domains/{domain}":          true,
	"DELETE /api/admin/tenants/{tenant}/domains/{domain}":         true,
	"GET /api/admin/tenants/{tenant}/join-requests":               true,
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/approve": true,
	"POST /api/admin/tenants/{tenant}/join-requests/{id}/deny":    true,
	"GET /api/admin/tenants/{tenant}/members":                     true,
	"PATCH /api/admin/tenants/{tenant}/members/{id}":              true,
	"DELETE /api/admin/tenants/{tenant}/members/{id}":             true,
	"GET /api/admin/tenants/{tenant}/members/{id}/removal":        true,
	"PUT /api/admin/tenants/{tenant}/members/{id}/emergency":      true,
	"GET /api/invites":                                      true,
	"POST /api/invites":                                     true,
	"DELETE /api/invites/{id}":                              true,
	"POST /api/admin/members/batch":                         true,
	"GET /api/admin/tenants/{tenant}/providers":             true,
	"POST /api/admin/tenants/{tenant}/providers":            true,
	"GET /api/admin/tenants/{tenant}/providers/{id}":        true,
	"PATCH /api/admin/tenants/{tenant}/providers/{id}":      true,
	"DELETE /api/admin/tenants/{tenant}/providers/{id}":     true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/check": true,
	"POST /api/admin/tenants/{tenant}/providers/{id}/test":  true,
	"GET /api/admin/tenants/{tenant}/providers/{id}/test":   true,
	"GET /api/admin/audit":                                  true,
	"GET /api/admin/audit/kinds":                            true,
	"GET /api/admin/audit/download":                         true,
	// The confirmation of the actions above (set_emergency, domain_join_off, change_capabilities); the plans
	// of the other actions read spaces and people and are refused to an emergency proof (adminConfirm).
	"POST /api/admin/confirm": true,
}

// emergencyConfirm are the actions of POST /api/admin/confirm an emergency proof may plan: the ones about the
// organisation itself.
var emergencyConfirm = map[string]bool{"set_emergency": true, "domain_join_off": true, "change_capabilities": true}

// emergencyScopeRefused answers 403 emergency_scope.
func emergencyScopeRefused(c *call, tenant string) {
	e := auth.Gate{Code: auth.GateEmergency}.Error()
	writeJSON(c.w, e.Status, errorBody{Error: e.Code, Message: e.Msg, Tenant: tenant})
}

// emergencyHolds says whether the request's session holds the organisation by an emergency proof.
func (s *server) emergencyHolds(c *call, tenant string) bool {
	return tenant != "" && s.gateOf(c, tenant).Code == auth.GateEmergency
}

// emergencyEnded runs after the handler of every request: when the request was let into an organisation by an
// emergency proof, wrote, and the organisation is open to the same session afterwards, the write ended the proof's
// limit (one hour, administration only), whatever it was: the rule turned off, the last provider that could sign in
// disabled or deleted, the domains its providers stand on removed, or a way added later. The other administrators
// are told once. The handlers that know what they did (the rule, a provider) have told already.
func (s *server) emergencyEnded(c *call) {
	if c.emergencyIn == "" || c.emergencyTold || c.p == nil || s.auth == nil {
		return
	}
	switch c.r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return
	}
	if !s.gateOf(c, c.emergencyIn).Open() {
		return
	}
	c.emergencyTold = true
	s.auth.NoticeEmergencyAction(c.r.Context(), c.p, c.emergencyIn, auth.EmergencySignInOff, s.auth.ClientAddr(c.r), c.r.Header.Get("Accept-Language"))
}

// emergencyWarning is auth.Service.EmergencyWarning; none in single-user mode.
func (s *server) emergencyWarning(c *call, tenant string) (bool, error) {
	if s.single || s.auth == nil {
		return false, nil
	}
	return s.auth.EmergencyWarning(c.r.Context(), tenant)
}

// emergencyBegin answers POST /api/session/emergency/begin {"tenant"}: the
// signed-in person, an emergency account of the organisation whose password
// signed this session in, starts presenting a passkey for emergency entry.
// Nothing here is implied by an ordinary passkey verification.
func (s *server) emergencyBegin(c *call) {
	var req struct {
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	id, ok := s.resolveTenant(strings.TrimSpace(req.Tenant))
	if !ok || id == store.DefaultTenantID || !mayAct(c.p, id) {
		tenantNotFound(c)
		return
	}
	ceremony, as, err := s.auth.EmergencyBegin(c.r.Context(), c.p, id, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ceremony string `json:"ceremony"`
		Options  any    `json:"options"`
	}{ceremony, as.Response})
}

// emergencyFinish answers POST /api/session/emergency/finish?ceremony=: 204,
// and the session holds the emergency proof of the organisation the ceremony
// named, for an hour.
func (s *server) emergencyFinish(c *call) {
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, authBodyLimit)
	if err := s.auth.EmergencyFinish(c.r.Context(), c.p, c.r.URL.Query().Get("ceremony"), s.auth.ClientAddr(c.r), c.r); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// emergencyItem is the line of set_emergency's plan.
type emergencyItem struct {
	Tenant    string `json:"tenant"`
	User      string `json:"user"`
	Username  string `json:"username"`
	Name      string `json:"name"`
	Emergency bool   `json:"emergency"`
	Current   bool   `json:"current"`
	Ready     bool   `json:"ready"`
	Count     int    `json:"count"`
	SSOOnly   bool   `json:"ssoOnly"`
}

// emergencyPlan is the confirmation's plan of set_emergency: the person, whether they are one now and what they
// would be, whether the account is ready and how many the organisation has, with what would refuse it. The caller
// needs tenant.settings.write in the organisation (404 otherwise).
func (s *server) emergencyPlan(c *call, req confirmRequest) (confirmPlan, bool) {
	t := req.Tenant
	if t == "" || t == store.DefaultTenantID || len(req.Users) != 1 || !c.p.Access.Can(authz.TenantSettingsWrite, t) || !s.knownTenant(t) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such member.")
		return confirmPlan{}, false
	}
	if !s.enter(c, t) {
		return confirmPlan{}, false
	}
	ctx, q := c.r.Context(), s.opt.Store.Q()
	mem, err := store.GetMembership(ctx, q, t, req.Users[0])
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such member.")
		return confirmPlan{}, false
	} else if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	acct, err := store.GetUser(ctx, q, store.AllTenants(), mem.UserID)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	ready, err := store.EmergencyReady(ctx, q, mem.UserID)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	count, err := store.EmergencyCount(ctx, q, t)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	last, err := store.IsLastEmergency(ctx, q, t, mem)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	sso, err := store.SSOOnlyStored(ctx, q, t)
	if err != nil {
		s.fail(c.w, err)
		return confirmPlan{}, false
	}
	item := emergencyItem{Tenant: t, User: mem.UserID, Username: acct.Username, Name: acct.Name, Emergency: req.Emergency, Current: mem.Emergency, Ready: ready, Count: count, SSOOnly: sso}
	blockers := []any{}
	switch {
	case req.Emergency && !mem.Emergency && (!store.IsAdminRole(mem.Role) || mem.State != store.MemberActive):
		blockers = append(blockers, map[string]any{"reason": "emergency_not_ready", "message": "an emergency account is an active administrator"})
	case req.Emergency && !mem.Emergency && !ready:
		blockers = append(blockers, map[string]any{"reason": "emergency_not_ready", "message": "an emergency account has a password and a passkey"})
	case req.Emergency && !mem.Emergency && count >= store.MaxEmergency:
		blockers = append(blockers, map[string]any{"reason": "emergency_limit", "message": "an organization has at most two emergency accounts"})
	case !req.Emergency && last:
		blockers = append(blockers, map[string]any{"reason": "last_emergency_account", "message": "the organization requires single sign-on: keep at least one emergency account"})
	}
	hash := hashOf(t, mem.UserID, boolWord(req.Emergency), boolWord(mem.Emergency), mem.Role, mem.State, boolWord(ready), itoa(count), boolWord(sso))
	return confirmPlan{Plan: []any{item}, Blockers: blockers, Hash: hash}, true
}

func boolWord(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// adminSetEmergency is PUT /api/admin/tenants/{tenant}/members/{id}/emergency
// with {"emergency": true|false, "confirm"}: designating an administrator as one
// of the organisation's one or two emergency accounts, or releasing them. It
// needs tenant.settings.write and the confirmation of POST /api/admin/confirm
// (action set_emergency; 409 confirm_required with the plan without one). The
// membership is changed, never the account: the person's password and passkeys
// are theirs.
func (s *server) adminSetEmergency(c *call) {
	t, ok := s.memberTenant(c, authz.TenantSettingsWrite)
	if !ok {
		return
	}
	var req struct {
		Emergency *bool  `json:"emergency"`
		Confirm   string `json:"confirm"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Emergency == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Send emergency as true or false.")
		return
	}
	id := c.r.PathValue("id")
	ctx := c.r.Context()
	mem, err := store.GetMembership(ctx, s.opt.Store.Q(), t, id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such member.")
		return
	} else if err != nil {
		s.fail(c.w, err)
		return
	}
	creq := confirmRequest{Action: "set_emergency", Tenant: t, Users: []string{id}, Emergency: *req.Emergency}
	if req.Confirm == "" {
		p, ok := s.emergencyPlan(c, creq)
		if !ok {
			return
		}
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "confirm_required", Plan: p.Plan,
			Message: "Designating an emergency account changes how the organization is entered: ask POST /api/admin/confirm (set_emergency) for the plan, and send its confirm."})
		return
	}
	if !s.useConfirm(c, req.Confirm, creq) {
		return
	}
	acct, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if mem.Emergency != *req.Emergency {
		if err := s.auth.SetEmergency(ctx, t, id, *req.Emergency, c.p.Access); err != nil {
			s.failMember(c, err)
			return
		}
		kind := "emergency_cleared"
		if *req.Emergency {
			kind = "emergency_set"
		}
		s.audit(c, auth.AuditEvent{Kind: kind, Actor: c.user().ID, User: id, Username: acct.Username, Tenant: t, Detail: map[string]any{"tenant": t, "user": id}})
	}
	got, err := store.GetMembership(ctx, s.opt.Store.Q(), t, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	ready, err := store.EmergencyReady(ctx, s.opt.Store.Q(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	row := s.toOrgMember(c, store.MemberRow{Membership: got, Username: acct.Username, Name: acct.Name, Email: acct.Email, Disabled: acct.Disabled, Ready: ready})
	writeJSON(c.w, http.StatusOK, struct {
		Member orgMember `json:"member"`
	}{row})
}
