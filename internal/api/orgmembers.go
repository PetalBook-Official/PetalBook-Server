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
	Joined    string `json:"joined"`
	Disabled  bool   `json:"disabled"`
	You       bool   `json:"you"`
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
	if f.Role != "" && f.Role != "admin" && f.Role != "member" && f.Role != "viewer" {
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
	writeJSON(c.w, http.StatusOK, struct {
		Members []orgMember `json:"members"`
		Next    string      `json:"next"`
	}{out, nextCur})
}

func (s *server) toOrgMember(c *call, r store.MemberRow) orgMember {
	return orgMember{UserID: r.UserID, Username: r.Username, Name: r.Name, Email: r.Email, Role: r.Role, Via: r.Via, State: r.State,
		Emergency: r.Emergency, Joined: rfc3339(r.Joined), Disabled: r.Disabled, You: r.UserID == c.user().ID}
}

// adminPatchMember is PATCH /api/admin/tenants/{tenant}/members/{id} with
// {"role"} or {"state": "active"|"suspended"}: what the membership holds, never
// the account. The last administrator of an organisation is never taken away
// by this (409 last_admin), nor is the last one who can sign in with a
// password while its single sign-on is required (409 last_local_admin).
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
	if req.Role != nil && *req.Role != "admin" && *req.Role != "member" && *req.Role != "viewer" {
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
	newRole, newState := mem.Role, mem.State
	if req.Role != nil {
		newRole = *req.Role
	}
	if req.State != nil {
		newState = *req.State
	}
	// Losing an administrator: by demoting or suspending, the last one stays.
	losesAdmin := mem.Role == "admin" && mem.State == store.MemberActive && (newRole != "admin" || newState != store.MemberActive)
	if losesAdmin {
		if id == c.user().ID && !c.siteWide(authz.TenantUsersManage) {
			writeError(c.w, http.StatusConflict, "conflict", "You cannot take your own administrator role away; another administrator does it.")
			return
		}
		admins, total, err := store.TenantAdmins(ctx, s.opt.Store.Q(), store.InTenant(t), 2)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if total <= 1 && len(admins) <= 1 && !c.siteWide(authz.TenantUsersManage) {
			writeError(c.w, http.StatusConflict, "last_admin", "An organization keeps at least one administrator.")
			return
		}
		if last, err := s.auth.LastLocalAdminIn(ctx, s.opt.Store.Q(), t, *acct, true); err != nil {
			s.fail(c.w, err)
			return
		} else if last {
			s.fail(c.w, auth.ErrLastLocalAdmin())
			return
		}
	}
	// A viewer owns no space of their organisation: they are made one when what
	// they own has been handed to someone else.
	if newRole == "viewer" && mem.Role != "viewer" {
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
	// Saying an administrator is one makes it theirs: an identity provider that gave the role no longer takes it back.
	if newRole != mem.Role || req.Role != nil && mem.RoleSource != "" && store.IsAdminRole(newRole) {
		if err := s.auth.SetMemberRole(ctx, t, id, newRole); err != nil {
			s.failMember(c, err)
			return
		}
		if newRole != mem.Role {
			changed["role"] = map[string]string{"from": mem.Role, "to": newRole}
		}
	}
	if newState != mem.State {
		if err := s.auth.SetMemberState(ctx, t, id, newState); err != nil {
			s.failMember(c, err)
			return
		}
		changed["state"] = map[string]string{"from": mem.State, "to": newState}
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

// adminRemoveMember is DELETE /api/admin/tenants/{tenant}/members/{id}: the
// person leaves the organisation (auth.Service.RemoveMember: their places in
// its spaces and groups and their custom roles of it go; their account and
// what is theirs elsewhere stay). 409 heir_required when they are the only
// owner of one of its spaces, 409 last_admin for its last administrator.
func (s *server) adminRemoveMember(c *call) {
	t, ok := s.memberTenant(c, authz.TenantUsersManage)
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
	if mem.Role == "admin" && mem.State == store.MemberActive {
		if id == c.user().ID && !c.siteWide(authz.TenantUsersManage) {
			writeError(c.w, http.StatusConflict, "conflict", "You cannot remove yourself from the organization this way; leave it from your account.")
			return
		}
		admins, total, err := store.TenantAdmins(ctx, s.opt.Store.Q(), store.InTenant(t), 2)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if total <= 1 && len(admins) <= 1 && !c.siteWide(authz.TenantUsersManage) {
			writeError(c.w, http.StatusConflict, "last_admin", "An organization keeps at least one administrator.")
			return
		}
		acct, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if last, err := s.auth.LastLocalAdminIn(ctx, s.opt.Store.Q(), t, *acct, true); err != nil {
			s.fail(c.w, err)
			return
		} else if last {
			s.fail(c.w, auth.ErrLastLocalAdmin())
			return
		}
	}
	acct, _ := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err := s.auth.RemoveMember(ctx, t, id); err != nil {
		s.failMember(c, err)
		return
	}
	name := ""
	if acct != nil {
		name = acct.Username
	}
	s.audit(c, auth.AuditEvent{Kind: "member_removed", Actor: c.user().ID, User: id, Username: name, Tenant: t,
		Detail: map[string]any{"role": mem.Role, "state": mem.State}})
	c.w.WriteHeader(http.StatusNoContent)
}

// failMember answers the errors of the membership writes.
func (s *server) failMember(c *call, err error) {
	switch {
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
