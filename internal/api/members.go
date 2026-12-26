package api

import (
	"context"
	"net/http"

	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

type memberResp struct {
	UserID   string `json:"userId"`
	Username string `json:"username"`
	Name     string `json:"name"`
	// Role is what is stored: a built-in role's name or the id of a space role of the organisation; Permissions
	// what it gives in the space.
	Role string `json:"role"`
	// RoleName is the name of a space role held (absent for a built-in role).
	RoleName    string   `json:"roleName,omitempty"`
	Permissions []string `json:"permissions"`
	You         bool     `json:"you"`
}

// memberListResp is a member in the list of members, which also says how the
// groups add to them: ViaGroups is whether a group of theirs is a member of
// the space too, EffectiveRole the role their own and those groups' roles give
// together ("" when no role holds exactly that) and EffectivePermissions what
// they give.
type memberListResp struct {
	memberResp
	ViaGroups            bool     `json:"viaGroups"`
	EffectiveRole        string   `json:"effectiveRole"`
	EffectiveRoleName    string   `json:"effectiveRoleName,omitempty"`
	EffectivePermissions []string `json:"effectivePermissions"`
}

// roleLabel is what a notification or an audit row says of a stored space role: a built-in role's name, a space
// role's name (the stored id is of no use to a reader), or the stored text when the role is gone.
func (s *server) roleLabel(ctx context.Context, role string) string {
	if perm.ValidRole(role) {
		return role
	}
	if r, err := store.GetRole(ctx, s.opt.Store.Q(), role); err == nil {
		return r.Name
	}
	return role
}

// nameRoles adds to an audit detail the names of the space roles among the stored roles (one for a role added or
// removed, the old and the new for a change): "roleName" only when one is a space role, so the rows of the built-in
// roles stay as they were.
func (s *server) nameRoles(ctx context.Context, detail map[string]any, roles ...string) {
	custom := false
	names := make([]string, len(roles))
	for i, r := range roles {
		names[i] = s.roleLabel(ctx, r)
		custom = custom || !perm.ValidRole(r)
	}
	switch {
	case !custom:
	case len(names) == 2:
		detail["roleName"] = map[string]string{"old": names[0], "new": names[1]}
	default:
		detail["roleName"] = names[0]
	}
}

func toMember(m store.Member, you string) memberResp {
	return memberResp{m.UserID, m.Username, m.Name, m.Role, m.RoleName, m.Perms.Names(), m.UserID == you}
}

func (s *server) listMembers(c *call) {
	l, groups, err := s.spaces.MembersView(c.r.Context(), c.sp, c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]memberListResp, len(l))
	for i, m := range l {
		out[i] = memberListResp{toMember(m.Member, c.user().ID), m.ViaGroups, m.EffectiveRole, m.EffectiveRoleName, m.EffectivePerms.Names()}
	}
	people, addresses, err := s.spaces.OpenInvites(c.r.Context(), c.sp)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	adding := s.addingOf(c.r.Context())
	invited, err := s.invitedList(c, people, addresses, adding.Mail)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Members []memberListResp  `json:"members"`
		Invited []any             `json:"invited"` // to a space of the personal home, for who manages its members
		Adding  addingResp        `json:"adding"`
		Groups  []groupMemberResp `json:"groups"`
		General *openTo           `json:"general"` // beside the people with a role
	}{out, invited, adding, toGroupMembers(groups), openToOf(c.sp.Info.OpenTo)})
}

// listSpaceRoles is GET /api/spaces/{space}/roles: what may be chosen as a member's or a group's role here, the
// built-in roles first and then the organisation's space roles, each with its permissions and whether the caller
// may give it.
func (s *server) listSpaceRoles(c *call) {
	l, err := s.spaces.SpaceRoles(c.r.Context(), c.sp)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type item struct {
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		BuiltIn     bool     `json:"builtIn"`
		Permissions []string `json:"permissions"`
		Assignable  bool     `json:"assignable"`
	}
	out := make([]item, len(l))
	for i, r := range l {
		out[i] = item{r.ID, r.Name, r.Description, r.BuiltIn, r.Perms.Names(), r.Assignable}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Roles []item `json:"roles"`
	}{out})
}

func (s *server) addMember(c *call) {
	var req struct {
		Username *string `json:"username"`
		Email    *string `json:"email"`
		Role     string  `json:"role"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if (req.Username == nil) == (req.Email == nil) {
		writeError(c.w, http.StatusBadRequest, "invalid", "Name the person by a username or by an email address.")
		return
	}
	if req.Email != nil {
		s.inviteAddress(c, *req.Email, req.Role)
		return
	}
	m, invited, err := s.spaces.AddOrInvite(c.r.Context(), c.sp, c.user(), *req.Username, req.Role, s.budget(c, false))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if invited != nil {
		s.tellAdded(c, invited.ID, req.Role, true)
		d := map[string]any{"space": c.sp.Info.ID, "role": req.Role}
		s.nameRoles(c.r.Context(), d, req.Role)
		s.auditGroup(c, c.sp.Info.TenantID, "space_member_invited", invited.ID, d)
		writeJSON(c.w, http.StatusAccepted, struct {
			Invited bool `json:"invited"`
		}{true})
		return
	}
	s.addedMember(c, m)
}

// addedMember tells and audits a member who was added at once, and answers.
func (s *server) addedMember(c *call, m *store.Member) {
	// The person is told they were added: the space is theirs to open from now on.
	// Not when they added themselves.
	if m.UserID != c.user().ID {
		s.tellAdded(c, m.UserID, m.Role, false)
	}
	d := map[string]any{"space": c.sp.Info.ID, "role": m.Role, "via": s.spaceVia(c, m.UserID)}
	s.nameRoles(c.r.Context(), d, m.Role)
	s.auditGroup(c, c.sp.Info.TenantID, "space_member_added", m.UserID, d)
	writeJSON(c.w, http.StatusCreated, toMember(*m, c.user().ID))
}

func (s *server) patchMember(c *call) {
	var req struct {
		Role string `json:"role"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	m, err := s.spaces.SetMemberRole(c.r.Context(), c.sp, c.user().ID, c.r.PathValue("user"), req.Role)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if m.Was != m.Role {
		d := map[string]any{"space": c.sp.Info.ID, "role": map[string]string{"old": m.Was, "new": m.Role}, "via": s.spaceVia(c, m.UserID)}
		s.nameRoles(c.r.Context(), d, m.Was, m.Role)
		s.auditGroup(c, c.sp.Info.TenantID, "space_member_role_changed", m.UserID, d)
	}
	writeJSON(c.w, http.StatusOK, toMember(*m, c.user().ID))
}

func (s *server) removeMember(c *call) {
	user := c.r.PathValue("user")
	was, invited, err := s.spaces.RemoveMemberRole(c.r.Context(), c.user(), c.sp, user)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if invited {
		d := map[string]any{"space": c.sp.Info.ID, "role": was}
		s.nameRoles(c.r.Context(), d, was)
		s.auditGroup(c, c.sp.Info.TenantID, "space_invite_withdrawn", user, d)
		c.w.WriteHeader(http.StatusNoContent)
		return
	}
	d := map[string]any{"space": c.sp.Info.ID, "role": was, "via": s.spaceVia(c, user)}
	s.nameRoles(c.r.Context(), d, was)
	s.auditGroup(c, c.sp.Info.TenantID, "space_member_removed", user, d)
	c.w.WriteHeader(http.StatusNoContent)
}

// spaceVia is how a direct member of the space was added, changed or removed by the request: the person acting on
// themselves (leaving), an administrator of the organisation who is no member of the space, or a member with the
// right to.
func (s *server) spaceVia(c *call, user string) string {
	switch {
	case c.sp.Info.ViaAdmin:
		return viaAdmin
	case user == c.user().ID && c.r.Method == http.MethodDelete:
		return viaSpaceSelf
	}
	return viaSpaceMember
}
