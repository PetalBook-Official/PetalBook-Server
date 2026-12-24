package api

import (
	"context"
	"errors"
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Taking a person out of an organisation (3.7): the person leaving
// (DELETE /api/account/tenants/{tenant}) and an administrator removing them
// (DELETE /api/admin/tenants/{tenant}/members/{id}) are one thing, and the
// plan that goes with it is 3.5's plan of deleting a person over the
// organisation's spaces only. The steps are ordered so that a half-done one is
// harmless, as a person's deletion is: the spaces handed on, then those nobody
// else is in recycled, and last the membership itself in one transaction (the
// sole-owner check is made again there under the spaces' locks). The account is
// never touched.

// membershipRemovalResp is the plan as the routes answer it.
type membershipRemovalResp struct {
	Tenant tenantRefResp  `json:"tenant"`
	User   recycleUserRef `json:"user"`
	// Recycle: spaces nobody else is in, which go into the organisation's
	// recycle bin. Transfer: spaces handed on. Leave: spaces they leave.
	Recycle []struct {
		Space planSpaceResp `json:"space"`
		Bytes int64         `json:"bytes"`
	} `json:"recycle"`
	Transfer []struct {
		Space      planSpaceResp  `json:"space"`
		To         recycleUserRef `json:"to"`
		Why        string         `json:"why"`
		Credential string         `json:"credential"`
	} `json:"transfer"`
	Leave []struct {
		Space planSpaceResp `json:"space"`
		Role  string        `json:"role"`
	} `json:"leave"`
	Revoke struct {
		Tokens int `json:"tokens"`
		Grants int `json:"grants"`
		Groups int `json:"groups"`
	} `json:"revoke"`
	NeedsHeir   []heirSpaceResp  `json:"needsHeir"`
	Blockers    []map[string]any `json:"blockers"`
	Bytes       int64            `json:"bytes"`
	RecycleDays int              `json:"recycleDays"`
	// OnlyWayIn: the organisation's own sign-in is the only way the person signs
	// in (the plan of leaving only; false otherwise). Its link stays after they
	// leave, but no longer signs them in: they set a password or a passkey first.
	OnlyWayIn bool `json:"onlyWayIn"`
	// SpacesWithheld: asked under an emergency proof, which reads nothing of spaces: the spaces the person only takes
	// part in (which they leave) are not listed. A removal that hands on or recycles spaces is refused to it.
	SpacesWithheld bool `json:"spacesWithheld,omitempty"`
	// OpenedByLink are the pages of the organisation's spaces the person opened by a link they may still have.
	OpenedByLink openedByLinkResp `json:"openedByLink"`
}

// errEmergencySpaces: a removal that hands on or recycles spaces, asked under an emergency proof (403 emergency_scope).
var errEmergencySpaces = errors.New("api: an emergency proof does not reach spaces")

// emergencySpacesRefused answers errEmergencySpaces. It says nothing of the spaces but that there are some.
func emergencySpacesRefused(c *call) {
	writeError(c.w, http.StatusForbidden, "emergency_scope",
		"This member owns spaces of the organization, which removing them would hand on or recycle: emergency access reaches no space. Sign in through the organization's single sign-on to remove them.")
}

// ownsSpaces says whether the plan hands on or recycles a space, or needs an heir for one.
func ownsSpaces(p *store.UserPlan) bool {
	return len(p.Transfer) > 0 || len(p.Recycle) > 0 || len(p.NeedsHeir) > 0
}

// heirSpaceResp is a space that needs an heir, with the one suggested (the
// earliest editor who may inherit it), whom the person choosing may take.
type heirSpaceResp struct {
	planSpaceResp
	Suggested *recycleUserRef `json:"suggested"`
}

// removalBlockers says why the person cannot be taken out now: the last
// administrator stays, and so does the last emergency account while the
// organisation requires its single sign-on.
func (s *server) removalBlockers(ctx context.Context, tenant string, m store.Membership, keepAdmin bool) ([]map[string]any, error) {
	out := []map[string]any{}
	if !(store.IsAdminRole(m.Role) && m.State == store.MemberActive) {
		return out, nil
	}
	if keepAdmin {
		n, err := store.OtherActiveAdmins(ctx, s.opt.Store.Q(), tenant, m.UserID)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			out = append(out, map[string]any{"reason": "last_admin", "message": "an organization keeps at least one administrator"})
		}
	}
	if last, err := store.IsLastEmergency(ctx, s.opt.Store.Q(), tenant, m); err != nil {
		return nil, err
	} else if last {
		out = append(out, map[string]any{"reason": "last_emergency_account", "message": "the organization requires single sign-on: keep at least one emergency account"})
	}
	return out, nil
}

// removalPlanOf is the plan of taking the person out of the tenant. The
// caller has checked that they may ask it; ok is false once it has answered.
func (s *server) removalPlanOf(c *call, tenant, user, heir string, keepAdmin bool) (membershipRemovalResp, bool) {
	ctx := c.r.Context()
	var out membershipRemovalResp
	m, err := store.GetMembership(ctx, s.opt.Store.Q(), tenant, user)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such member.")
		return out, false
	} else if err != nil {
		s.fail(c.w, err)
		return out, false
	}
	acct, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), user)
	if err != nil {
		s.fail(c.w, err)
		return out, false
	}
	plan, err := store.PlanMembershipRemoval(ctx, s.opt.Store.Q(), tenant, user, heir, nil)
	if err != nil {
		s.fail(c.w, err)
		return out, false
	}
	blockers, err := s.removalBlockers(ctx, tenant, m, keepAdmin)
	if err != nil {
		s.fail(c.w, err)
		return out, false
	}
	// An emergency proof reads nothing of spaces: a removal that hands on or recycles some is refused to it, and the
	// spaces the person only leaves are not named.
	withheld := s.emergencyHolds(c, tenant)
	if withheld && ownsSpaces(plan) {
		emergencySpacesRefused(c)
		return out, false
	}
	if withheld {
		plan.Leave = nil
	}
	out.SpacesWithheld = withheld
	out.OpenedByLink = openedByLinkResp{Pages: []openedByLinkPage{}}
	if !withheld {
		if out.OpenedByLink, err = s.openedByLink(c, tenant, user); err != nil {
			s.fail(c.w, err)
			return out, false
		}
	}
	if ref := s.toTenantRef(tenant); ref != nil {
		out.Tenant = *ref
	}
	out.User, out.Blockers, out.RecycleDays = recycleUserRef{acct.ID, acct.Username}, blockers, s.recycleDays(c)
	out.Recycle = []struct {
		Space planSpaceResp `json:"space"`
		Bytes int64         `json:"bytes"`
	}{}
	out.Transfer = []struct {
		Space      planSpaceResp  `json:"space"`
		To         recycleUserRef `json:"to"`
		Why        string         `json:"why"`
		Credential string         `json:"credential"`
	}{}
	out.Leave = []struct {
		Space planSpaceResp `json:"space"`
		Role  string        `json:"role"`
	}{}
	for _, r := range plan.Recycle {
		out.Recycle = append(out.Recycle, struct {
			Space planSpaceResp `json:"space"`
			Bytes int64         `json:"bytes"`
		}{planSpaceOf(r), r.Bytes})
		out.Bytes += r.Bytes
	}
	for _, t := range plan.Transfer {
		out.Transfer = append(out.Transfer, struct {
			Space      planSpaceResp  `json:"space"`
			To         recycleUserRef `json:"to"`
			Why        string         `json:"why"`
			Credential string         `json:"credential"`
		}{planSpaceOf(t.Space), recycleUserRef{t.To, t.ToUsername}, t.Why, t.Credential})
	}
	for _, l := range plan.Leave {
		out.Leave = append(out.Leave, struct {
			Space planSpaceResp `json:"space"`
			Role  string        `json:"role"`
		}{planSpaceOf(l), l.Role})
	}
	out.NeedsHeir = []heirSpaceResp{}
	for _, n := range plan.NeedsHeir {
		h := heirSpaceResp{planSpaceResp: planSpaceOf(n)}
		if n.Suggested != "" {
			h.Suggested = &recycleUserRef{n.Suggested, n.SuggestedName}
		}
		out.NeedsHeir = append(out.NeedsHeir, h)
	}
	out.Revoke.Tokens, out.Revoke.Grants, out.Revoke.Groups = plan.Tokens, plan.Grants, plan.Groups
	return out, true
}

// removeMemberIn is a request to take a person out of a tenant.
type removeMemberIn struct {
	Tenant, User string
	Actor        store.User
	Heir         string
	Transfers    map[string]string
	Reason       string
	// KeepAdmin refuses taking the last active administrator out.
	KeepAdmin bool
	// Emergency: asked under an emergency proof, which refuses a removal that hands on or recycles spaces
	// (errEmergencySpaces).
	Emergency bool
	// By is the administrator who removes them (nil when the person leaves): refused, with store.ErrOutranked, unless
	// they hold every key the person holds in the organisation (docs/design/custom-roles.md, 2.4).
	By *authz.Subject
}

// removedMember is what taking them out did.
type removedMember struct {
	Transfers []store.UserTransfer
	Recycled  []string
}

// removeFromTenant takes a person out of an organisation: see the top of the
// file. The refusals before anything is done are the last administrator
// (store.ErrLastAdmin), the last emergency account under single sign-on, and
// spaces that need an heir (*heirRequiredError).
func (s *server) removeFromTenant(ctx context.Context, in removeMemberIn) (*removedMember, error) {
	q := s.opt.Store.Q()
	m, err := store.GetMembership(ctx, q, in.Tenant, in.User)
	if err != nil {
		return nil, err
	}
	acct, err := store.GetUser(ctx, q, store.AllTenants(), in.User)
	if err != nil {
		return nil, err
	}
	// Before the spaces are handed on or recycled: the removal itself asks again in its transaction.
	if in.By != nil {
		if err := store.CoverMember(ctx, q, *in.By, in.Tenant, in.User); err != nil {
			return nil, err
		}
	}
	blockers, err := s.removalBlockers(ctx, in.Tenant, m, in.KeepAdmin)
	if err != nil {
		return nil, err
	}
	for _, b := range blockers {
		if b["reason"] == "last_admin" {
			return nil, store.ErrLastAdmin
		}
		return nil, store.ErrLastEmergency
	}
	plan, err := store.PlanMembershipRemoval(ctx, q, in.Tenant, in.User, in.Heir, in.Transfers)
	if err != nil {
		return nil, err
	}
	if in.Emergency && ownsSpaces(plan) {
		return nil, errEmergencySpaces
	}
	if len(plan.NeedsHeir) > 0 {
		return nil, &heirRequiredError{Spaces: plan.NeedsHeir, Unnamed: true}
	}
	sc := store.InTenant(in.Tenant)
	out := &removedMember{}
	for _, t := range plan.Transfer {
		if _, err := s.spaces.Transfer(ctx, sc, t.Space.ID, t.To); err != nil {
			return nil, err
		}
		out.Transfers = append(out.Transfers, store.UserTransfer{Space: t.Space.ID, Name: t.Space.Name, To: t.To, ToUsername: t.ToUsername})
		if err := s.spaces.StepHook("remove-member:transferred"); err != nil {
			return nil, err
		}
	}
	for _, r := range plan.Recycle {
		if _, err := s.spaces.RecycleSpace(ctx, sc, r.ID, spaces.RecycleOptions{By: in.Actor.ID, ByName: in.Actor.Username, Reason: "left by " + acct.Username}); err != nil {
			return nil, err
		}
		out.Recycled = append(out.Recycled, r.ID)
		if err := s.spaces.StepHook("remove-member:recycled"); err != nil {
			return nil, err
		}
	}
	var by []authz.Subject
	if in.By != nil {
		by = []authz.Subject{*in.By}
	}
	res, err := s.auth.RemoveMemberFull(ctx, in.Tenant, in.User, in.KeepAdmin, by...)
	if err != nil {
		var hr *heirRequiredError
		if errors.Is(err, store.ErrHeirRequired) && !errors.As(err, &hr) {
			// A space changed hands while the person was being taken out: asked
			// again, the plan names it.
			return nil, &auth.Error{Kind: auth.Conflict, Msg: "A space they own changed while they were being removed: try again."}
		}
		return nil, err
	}
	if s.tokens != nil {
		s.tokens.Ended(res.Tokens)
	}
	if s.oauth != nil {
		s.oauth.Ended(res.Grants, "the person left the organization")
	}
	return out, nil
}

// removalBody is what a DELETE of a membership may carry.
type removalBody struct {
	Heir      string            `json:"heir"`
	Transfers map[string]string `json:"transfers"`
	Reason    string            `json:"reason"`
}

func (s *server) readRemovalBody(c *call) (removalBody, bool) {
	var req removalBody
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return req, false
	}
	if len(req.Reason) > 500 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Reason is at most 500 characters.")
		return req, false
	}
	return req, true
}

// accountTenant is the {tenant} of an account route about the caller's own
// membership: an organisation they are in (any state: a suspended member may
// leave), else not found. The default tenant has no membership.
func (s *server) accountTenant(c *call) (string, bool) {
	id, ok := s.resolveTenant(c.r.PathValue("tenant"))
	if !ok || id == store.DefaultTenantID {
		tenantNotFound(c)
		return "", false
	}
	if _, err := store.GetMembership(c.r.Context(), s.opt.Store.Q(), id, c.user().ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			tenantNotFound(c)
		} else {
			s.fail(c.w, err)
		}
		return "", false
	}
	return id, true
}

// leavePlan is GET /api/account/tenants/{tenant}/leave?heir=: what leaving the
// organisation would do, for the person who asks, and whether its sign-in is
// their only way in (onlyWayIn).
func (s *server) leavePlan(c *call) {
	t, ok := s.accountTenant(c)
	if !ok {
		return
	}
	out, ok := s.removalPlanOf(c, t, c.user().ID, c.r.URL.Query().Get("heir"), true)
	if !ok {
		return
	}
	only, err := s.auth.OnlyWayInIs(c.r.Context(), c.user().ID, t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out.OnlyWayIn = only
	writeJSON(c.w, http.StatusOK, out)
}

// leaveTenant is DELETE /api/account/tenants/{tenant} with {"heir",
// "transfers"} (all optional): the person leaves the organisation. 409
// last_admin for its last administrator, 409 heir_required with the spaces
// they own alone that others are in and no heir who may inherit them was named
// for (an editor is suggested by the plan, never taken unnamed).
func (s *server) leaveTenant(c *call) {
	t, ok := s.accountTenant(c)
	if !ok {
		return
	}
	req, ok := s.readRemovalBody(c)
	if !ok {
		return
	}
	me := c.user()
	mem, _ := store.GetMembership(c.r.Context(), s.opt.Store.Q(), t, me.ID)
	res, err := s.removeFromTenant(c.r.Context(), removeMemberIn{Tenant: t, User: me.ID, Actor: me, Heir: req.Heir, Transfers: req.Transfers, Reason: req.Reason, KeepAdmin: true})
	if err != nil {
		s.failMember(c, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "member_left", Actor: me.ID, User: me.ID, Username: me.Username, Tenant: t,
		Detail: map[string]any{"role": mem.Role, "state": mem.State, "via": mem.Via, "transfers": transfersDetail(res.Transfers), "recycled": orEmpty(res.Recycled)}})
	c.w.WriteHeader(http.StatusNoContent)
}

func orEmpty(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// adminRemovalPlan is GET /api/admin/tenants/{tenant}/members/{id}/removal?heir=.
func (s *server) adminRemovalPlan(c *call) {
	t, ok := s.memberTenant(c, authz.TenantUsersManage)
	if !ok {
		return
	}
	out, ok := s.removalPlanOf(c, t, c.r.PathValue("id"), c.r.URL.Query().Get("heir"), !c.siteWide(authz.TenantUsersManage))
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}
