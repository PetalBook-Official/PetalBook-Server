package api

import (
	"errors"
	"net/http"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// An organisation's administrators manage its memberships: who is in it, with
// what role, and whether they are suspended or removed (3.7). The account of
// the person is never theirs to act on (canAdministerAccount): the answers
// carry the name and address a members list shows and nothing more of it.

// orgMember is one membership as the members list shows it.
type orgMember struct {
	UserID    string `json:"userId"`
	Username  string `json:"username"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	Via       string `json:"via"`
	State     string `json:"state"`
	Emergency bool   `json:"emergency"`
	// Ready: an active administrator with a password and a passkey, who can be an emergency account.
	Ready    bool   `json:"ready"`
	Joined   string `json:"joined"`
	Disabled bool   `json:"disabled"`
	You      bool   `json:"you"`
}

// memberTenant is the {tenant} of a members route: one the caller holds the key
// in (an active membership of its administrators, or a site key), else not
// found. The default tenant has no memberships (404).
func (s *server) memberTenant(c *call, key authz.Key) (string, bool) {
	id := c.r.PathValue("tenant")
	if id == store.DefaultTenantID || !c.p.Access.Can(key, id) || !s.knownTenant(id) {
		tenantNotFound(c)
		return "", false
	}
	return id, true
}

// adminListMembers is GET /api/admin/tenants/{tenant}/members?q=&role=&state=&via=&sort=&cursor=&limit=:
// one query over the memberships joined to the accounts, by keyset over the
// index of the sort ("joined", "name").
func (s *server) adminListMembers(c *call) {
	t, ok := s.memberTenant(c, authz.TenantUsersRead)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	limit, present, ok := intParam(c, "limit", 1, maxAdminLimit)
	if !ok {
		return
	}
	if !present {
		limit = defaultAdminLimit
	}
	f := store.MemberQuery{Limit: limit, Sort: q.Get("sort"), Role: q.Get("role"), State: q.Get("state"), Via: q.Get("via"), Query: strings.TrimSpace(q.Get("q"))}
	if f.Sort != "" && f.Sort != store.MembersByJoined && f.Sort != store.MembersByName {
		writeError(c.w, http.StatusBadRequest, "invalid", "Sort is joined or name.")
		return
	}
	if f.Role != "" && !store.IsMemberRole(f.Role) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Role is admin, member or viewer.")
		return
	}
	if f.State != "" && f.State != store.MemberActive && f.State != store.MemberSuspended {
		writeError(c.w, http.StatusBadRequest, "invalid", "State is active or suspended.")
		return
	}
	if cur := q.Get("cursor"); cur != "" {
		after, err := store.ParseMemberCursor(f.Sort, cur)
		if err != nil {
			writeError(c.w, http.StatusBadRequest, "invalid", "The cursor is not one this server gave.")
			return
		}
		f.After = after
	}
	rows, next, err := store.ListTenantMemberRows(c.r.Context(), s.opt.Store.Q(), t, f)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]orgMember, len(rows))
	for i, r := range rows {
		out[i] = s.toOrgMember(c, r)
	}
	nextCur := ""
	if next != nil {
		nextCur = store.MemberCursorString(f.Sort, *next)
	}
	warn, err := s.emergencyWarning(c, t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Members []orgMember `json:"members"`
		Next    string      `json:"next"`
		// EmergencyWarning: the organisation requires single sign-on and has no ready emergency account.
		EmergencyWarning bool `json:"emergencyWarning"`
	}{out, nextCur, warn})
}

func (s *server) toOrgMember(c *call, r store.MemberRow) orgMember {
	return orgMember{UserID: r.UserID, Username: r.Username, Name: r.Name, Email: r.Email, Role: r.Role, Via: r.Via, State: r.State,
		Emergency: r.Emergency, Ready: r.Ready, Joined: rfc3339(r.Joined), Disabled: r.Disabled, You: r.UserID == c.user().ID}
}

// adminPatchMember is PATCH /api/admin/tenants/{tenant}/members/{id} with
// {"role"} or {"state": "active"|"suspended"}: what the membership holds, never
// the account. The last administrator of an organisation is never taken away
// by this (409 last_admin), nor is the last emergency account while its single
// sign-on is required (409 last_emergency_account); demoting or suspending an
// emergency account releases it.
func (s *server) adminPatchMember(c *call) {
	t, ok := s.memberTenant(c, authz.TenantUsersManage)
	if !ok {
		return
	}
	var req struct {
		Role  *string `json:"role"`
		State *string `json:"state"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Role == nil && req.State == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Send a role or a state.")
		return
	}
	if req.Role != nil && !store.IsMemberRole(*req.Role) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Role is admin, member or viewer.")
		return
	}
	if req.State != nil && *req.State != store.MemberActive && *req.State != store.MemberSuspended {
		writeError(c.w, http.StatusBadRequest, "invalid", "State is active or suspended.")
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
	acct, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	// Nobody gives a role that holds more than they do, or changes a person who holds more: asked first, so that
	// nothing else is told to someone who may not (the change asks again in its transaction).
	if req.Role != nil && !c.p.Access.CoversRole(t, *req.Role) {
		s.fail(c.w, store.ErrOutranked)
		return
	}
	if err := store.CoverMember(ctx, s.opt.Store.Q(), c.p.Access, t, id); err != nil {
		s.fail(c.w, err)
		return
	}
	newRole, newState := mem.Role, mem.State
	if req.Role != nil {
		newRole = *req.Role
	}
	if req.State != nil {
		newState = *req.State
	}
	// Becoming an active administrator (made one, or one suspended taken back) is asked of the caller again.
	wasAdmin := store.IsAdminRole(mem.Role) && mem.State == store.MemberActive
	if store.IsAdminRole(newRole) && newState == store.MemberActive && !wasAdmin && !s.requireFreshIn(c, t) {
		return
	}
	// Losing an administrator: by demoting or suspending, the last one stays.
	losesAdmin := store.IsAdminRole(mem.Role) && mem.State == store.MemberActive && (!store.IsAdminRole(newRole) || newState != store.MemberActive)
	if losesAdmin {
		if id == c.user().ID && !c.siteWide(authz.TenantUsersManage) {
			writeError(c.w, http.StatusConflict, "conflict", "You cannot take your own administrator role away; another administrator does it.")
			return
		}
	}
	// A viewer owns no space of their organisation: they are made one when what
	// they own has been handed to someone else.
	if newRole == authz.RoleViewer && mem.Role != authz.RoleViewer {
		owned, err := store.OwnedSharedSpaces(ctx, s.opt.Store.Q(), id, t)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if len(owned) > 0 {
			writeError(c.w, http.StatusConflict, "owns_spaces", "They own spaces of this organization, which a viewer cannot: transfer them first ("+strings.Join(owned, ", ")+").")
			return
		}
	}
	changed := map[string]any{}
	// By: the change is refused in its transaction when it gives a role that holds more than the caller does, or
	// when the person holds more than they do (docs/design/custom-roles.md, 2.4).
	by := c.p.Access
	ch := store.MembershipChange{KeepAdmin: !c.siteWide(authz.TenantUsersManage), By: &by}
	// Saying an administrator is one makes it theirs: an identity provider that gave the role no longer takes it back.
	if newRole != mem.Role || req.Role != nil && mem.RoleSource != "" && store.IsAdminRole(newRole) {
		ch.Role = &newRole
		if newRole != mem.Role {
			changed["role"] = map[string]string{"from": mem.Role, "to": newRole}
		}
	}
	if newState != mem.State {
		ch.State = &newState
		changed["state"] = map[string]string{"from": mem.State, "to": newState}
	}
	// The last administrator is counted in the transaction of the write, under the tenant's lock, so that two
	// administrators demoting each other at once cannot both succeed.
	if ch.Role != nil || ch.State != nil {
		if err := s.auth.ChangeMember(ctx, t, id, ch); err != nil {
			s.failMember(c, err)
			return
		}
	}
	if len(changed) > 0 {
		s.audit(c, auth.AuditEvent{Kind: "member_changed", Actor: c.user().ID, User: id, Username: acct.Username, Tenant: t, Detail: changed})
	}
	got, err := store.GetMembership(ctx, s.opt.Store.Q(), t, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Member orgMember `json:"member"`
	}{s.toOrgMember(c, store.MemberRow{Membership: got, Username: acct.Username, Name: acct.Name, Email: acct.Email, Disabled: acct.Disabled})})
}

// adminRemoveMember is DELETE /api/admin/tenants/{tenant}/members/{id} with
// {"heir", "transfers", "reason"} (all optional): the person is taken out of the
// organisation (removeFromTenant: spaces handed on or recycled, their places,
// groups, custom roles, tokens, grants and proofs there end; their account and
// what is theirs elsewhere stay). 409 heir_required with the spaces that need
// one, 409 last_admin for its last administrator. An administrator cannot
// remove themself this way; they leave from their account.
func (s *server) adminRemoveMember(c *call) {
	t, ok := s.memberTenant(c, authz.TenantUsersManage)
	if !ok {
		return
	}
	req, ok := s.readRemovalBody(c)
	if !ok {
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
	if id == c.user().ID && !c.siteWide(authz.TenantUsersManage) && store.IsAdminRole(mem.Role) && mem.State == store.MemberActive {
		writeError(c.w, http.StatusConflict, "conflict", "You cannot remove yourself from the organization this way; leave it from your account.")
		return
	}
	acct, _ := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	res, err := s.removeFromTenant(ctx, removeMemberIn{Tenant: t, User: id, Actor: c.user(), Heir: req.Heir, Transfers: req.Transfers, Reason: req.Reason, KeepAdmin: !c.siteWide(authz.TenantUsersManage), Emergency: s.emergencyHolds(c, t), By: &c.p.Access})
	if err != nil {
		s.failMember(c, err)
		return
	}
	name := ""
	if acct != nil {
		name = acct.Username
	}
	s.audit(c, auth.AuditEvent{Kind: "member_removed", Actor: c.user().ID, User: id, Username: name, Tenant: t,
		Detail: map[string]any{"role": mem.Role, "state": mem.State, "transfers": transfersDetail(res.Transfers), "recycled": orEmpty(res.Recycled), "reason": req.Reason}})
	c.w.WriteHeader(http.StatusNoContent)
}

// failMember answers the errors of the membership writes.
func (s *server) failMember(c *call, err error) {
	switch {
	case errors.Is(err, errEmergencySpaces):
		emergencySpacesRefused(c)
	case errors.Is(err, store.ErrLastAdmin):
		writeError(c.w, http.StatusConflict, "last_admin", "An organization keeps at least one administrator.")
	case errors.Is(err, store.ErrLastEmergency):
		s.fail(c.w, auth.EmergencyErr(err))
	case errors.Is(err, store.ErrHeirRequired):
		writeError(c.w, http.StatusConflict, "heir_required", "They are the only owner of a space of this organization: hand it to someone first.")
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such member.")
	case errors.Is(err, store.ErrDefaultTenantMembership):
		writeError(c.w, http.StatusNotFound, "not_found", "No such tenant.")
	default:
		s.fail(c.w, err)
	}
}
