package api

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Groups (milestone 3.2); the contract is "Groups" in docs/api.md.

type groupRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
}

func toGroupRefs(l []store.GroupRef) []groupRef {
	out := make([]groupRef, len(l))
	for i, g := range l {
		out[i] = groupRef{g.ID, g.Name, g.Source}
	}
	return out
}

type groupResp struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Source      string            `json:"source"`
	People      int               `json:"people"`
	Admins      int               `json:"admins"`
	Spaces      int               `json:"spaces"`
	MappedFrom  []auth.MappedFrom `json:"mappedFrom"`
	Created     string            `json:"created"`
	Updated     string            `json:"updated"`
}

func (s *server) toGroups(l []store.Group) []groupResp {
	var ids []string
	for _, g := range l {
		if g.Source == store.GroupSynced {
			ids = append(ids, g.ID)
		}
	}
	from := s.auth.MappedFromOf(ids)
	out := make([]groupResp, len(l))
	for i, g := range l {
		mf := from[g.ID]
		if mf == nil {
			mf = []auth.MappedFrom{}
		}
		out[i] = groupResp{g.ID, g.Name, g.Description, g.Source, g.People, g.Admins, g.Spaces, mf, rfc3339(g.Created), rfc3339(g.Updated)}
	}
	return out
}

type groupMemberResp struct {
	GroupID string `json:"groupId"`
	Name    string `json:"name"`
	Source  string `json:"source"`
	// Role is what is stored: a built-in role's name or the id of a space role of the organisation;
	// Permissions what it gives in the space.
	Role        string   `json:"role"`
	RoleName    string   `json:"roleName,omitempty"`
	Permissions []string `json:"permissions"`
	People      int      `json:"people"`
	Yours       bool     `json:"yours"`
}

func toGroupMember(g store.SpaceGroup) groupMemberResp {
	return groupMemberResp{g.GroupID, g.Name, g.Source, g.Role, g.RoleName, g.Perms.Names(), g.People, g.Yours}
}

func toGroupMembers(l []store.SpaceGroup) []groupMemberResp {
	out := make([]groupMemberResp, len(l))
	for i, g := range l {
		out[i] = toGroupMember(g)
	}
	return out
}

// failGroup answers the refusals of groups; false when err is none of them.
func (s *server) failGroup(w http.ResponseWriter, err error) bool {
	var inUse *spaces.GroupInUseError
	var missing *spaces.MissingUsersError
	var via *spaces.ViaGroupError
	switch {
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, errorBody{Error: "group_in_use", Message: inUse.Error(), Spaces: &inUse.Spaces, Mappings: &inUse.Mappings})
	case errors.As(err, &missing):
		writeJSON(w, http.StatusNotFound, errorBody{Error: "user_not_found", Message: missing.Error(), Missing: missing.Missing})
	case errors.As(err, &via):
		writeError(w, http.StatusConflict, "member_via_group", via.Error())
	case errors.Is(err, spaces.ErrGroupNotFound):
		writeError(w, http.StatusNotFound, "group_not_found", "There is no such group.")
	case errors.Is(err, spaces.ErrGroupExists):
		writeError(w, http.StatusConflict, "exists", "A group with that name exists already.")
	case errors.Is(err, spaces.ErrGroupSynced):
		writeError(w, http.StatusConflict, "group_synced", err.Error())
	case errors.Is(err, spaces.ErrGroupNotSynced):
		writeError(w, http.StatusConflict, "group_not_synced", err.Error())
	case errors.Is(err, spaces.ErrGroupLimit):
		writeError(w, http.StatusConflict, "group_limit", err.Error()[len(spaces.ErrGroupLimit.Error())+2:])
	case errors.Is(err, spaces.ErrGroupNotMember):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, spaces.ErrNotInGroup):
		writeError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, spaces.ErrGroupMember):
		writeError(w, http.StatusConflict, "exists", err.Error())
	case errors.Is(err, spaces.ErrGroupAdminViewer):
		writeError(w, http.StatusConflict, "group_admin_viewer", err.Error())
	case errors.Is(err, spaces.ErrGroupAdminInactive):
		writeError(w, http.StatusConflict, "group_admin_inactive", err.Error())
	case errors.Is(err, spaces.ErrGroupRestricted):
		writeError(w, http.StatusForbidden, "group_restricted", err.Error())
	case errors.Is(err, spaces.ErrNotGroupAdmin):
		writeError(w, http.StatusForbidden, "forbidden", "You do not administer this group.")
	case errors.Is(err, spaces.ErrGroupAdminsOnly):
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
	default:
		return false
	}
	return true
}

// failAdminGroup is fail for the routes that name the group in the path: a group
// that is not there is a plain not_found (group_not_found is for a group named
// in a body).
func (s *server) failAdminGroup(w http.ResponseWriter, err error) {
	if errors.Is(err, spaces.ErrGroupNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "There is no such group.")
		return
	}
	s.fail(w, err)
}

// listLimit reads limit (1 to max), answering 400 itself.
func listLimit(c *call, def, max int) (int, bool) {
	v := c.r.URL.Query().Get("limit")
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		writeError(c.w, http.StatusBadRequest, "invalid", "Limit is a number from 1 to "+strconv.Itoa(max)+".")
		return 0, false
	}
	return n, true
}

// auditGroup writes a group's event; tenant is the group's ("" takes the
// caller's, or the person's the event is about).
func (s *server) auditGroup(c *call, tenant, kind, user string, detail map[string]any) {
	s.audit(c, auth.AuditEvent{Kind: kind, Actor: c.user().ID, User: user, Detail: detail, Tenant: tenant})
}

// groupTenant is the tenant of a group the caller has just changed (or whose
// place in a space they changed: a space and its groups share a tenant), for
// its audit row. "" (the caller's) only if it is gone meanwhile.
func (s *server) groupTenant(c *call, id string) string {
	g, err := s.spaces.Group(c.r.Context(), store.AllTenants(), id)
	if err != nil {
		return ""
	}
	return g.TenantID
}

// --- administrators ------------------------------------------------------------------

func (s *server) adminListGroups(c *call) {
	q := c.r.URL.Query()
	limit, ok := listLimit(c, defaultAdminLimit, maxAdminLimit)
	if !ok {
		return
	}
	src := q.Get("source")
	if src != "" && src != store.GroupLocal && src != store.GroupSynced {
		writeError(c.w, http.StatusBadRequest, "invalid", "Source is local or synced.")
		return
	}
	sc, ok := s.adminScope(c)
	if !ok {
		return
	}
	rows, next, err := s.spaces.ListGroups(c.r.Context(), sc, store.GroupFilter{Query: q.Get("q"), Source: src, UserID: q.Get("user"), After: q.Get("cursor"), Limit: limit})
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []groupResp `json:"items"`
		Next  string      `json:"next"`
	}{s.toGroups(rows), next})
}

func (s *server) adminGetGroup(c *call) {
	g, err := s.spaces.Group(c.r.Context(), c.reach(), c.r.PathValue("group"))
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, s.toGroups([]store.Group{*g})[0])
}

func (s *server) adminCreateGroup(c *call) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Source      string `json:"source"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	tenant, ok := s.createIn(c)
	if !ok {
		return
	}
	g, err := s.spaces.CreateGroup(c.r.Context(), tenant, req.Name, req.Description, req.Source)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	s.auditGroup(c, g.TenantID, "group_created", "", map[string]any{"group": g.ID, "name": g.Name, "source": g.Source})
	writeJSON(c.w, http.StatusCreated, s.toGroups([]store.Group{*g})[0])
}

func (s *server) adminPatchGroup(c *call) {
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		Source      *string `json:"source"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Source != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "The source of a group cannot change.")
		return
	}
	g, changed, err := s.spaces.UpdateGroup(c.r.Context(), c.reach(), c.r.PathValue("group"), req.Name, req.Description)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	if len(changed) > 0 {
		d := map[string]any{"group": g.ID, "name": g.Name, "source": g.Source}
		for _, f := range changed {
			if f == "description" {
				d[f] = g.Description
			}
		}
		s.auditGroup(c, g.TenantID, "group_changed", "", d)
	}
	writeJSON(c.w, http.StatusOK, s.toGroups([]store.Group{*g})[0])
}

func (s *server) adminDeleteGroup(c *call) {
	force := false
	if q := c.r.URL.Query(); q.Has("force") {
		switch q.Get("force") {
		case "1":
			force = true
		case "0":
		default:
			writeError(c.w, http.StatusBadRequest, "invalid", "Force is 1 or 0.")
			return
		}
	}
	id := c.r.PathValue("group")
	ctx := c.r.Context()
	sc := c.reach()
	// The group is looked up in the caller's scope before its mappings are read
	// or removed: another tenant's group answers as one that does not exist.
	if _, err := s.spaces.Group(ctx, sc, id); err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	mappings := s.auth.GroupMappings(id)
	if force && mappings > 0 {
		if err := s.auth.UnmapGroup(ctx, id); err != nil {
			s.failAdminGroup(c.w, err)
			return
		}
	}
	g, err := s.spaces.DeleteGroup(ctx, sc, id, force, mappings, c.p.Access)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	s.auditGroup(c, g.TenantID, "group_deleted", "", map[string]any{"group": g.ID, "name": g.Name, "source": g.Source, "people": g.People, "spaces": g.Spaces})
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminGroupMembers(c *call) {
	s.groupPeoplePage(c, c.reach(), c.r.PathValue("group"))
}

// groupPeoplePage answers a page of a group's people, for an administrator of the organisation and for the group's
// own administrators (sc is then their group's tenant).
func (s *server) groupPeoplePage(c *call, sc store.Scope, id string) {
	limit, ok := listLimit(c, defaultAdminLimit, maxAdminLimit)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	rows, next, err := s.spaces.GroupPeople(c.r.Context(), sc, id, q.Get("q"), q.Get("cursor"), limit)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	items := make([]groupPersonResp, len(rows))
	for i, r := range rows {
		items[i] = toGroupPerson(r)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []groupPersonResp `json:"items"`
		Next  string            `json:"next"`
	}{items, next})
}

type groupPersonResp struct {
	UserID   string         `json:"userId"`
	Username string         `json:"username"`
	Name     string         `json:"name"`
	Disabled bool           `json:"disabled"`
	Admin    bool           `json:"admin"`
	From     []groupFromRes `json:"from"`
	Added    string         `json:"added"`
}

type groupFromRes struct {
	Provider string `json:"provider"`
	Value    string `json:"value"`
}

func toGroupPerson(r store.GroupPerson) groupPersonResp {
	f := make([]groupFromRes, len(r.From))
	for j, x := range r.From {
		f[j] = groupFromRes{x.Provider, x.Value}
	}
	return groupPersonResp{r.UserID, r.Username, r.Name, r.Disabled, r.Admin, f, rfc3339(r.Added)}
}

func (s *server) adminAddGroupMembers(c *call) {
	var req struct {
		UserIDs []string `json:"userIds"`
		// Reason makes adding oneself to a group that reaches spaces one does
		// not an explicit, audited takeover of what it reaches.
		Reason *string `json:"reason"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, 64<<10) {
		return
	}
	id := c.r.PathValue("group")
	caller := c.p.Access
	join := spaces.GroupJoin{By: c.user().ID, Caller: &caller}
	reason := ""
	if req.Reason != nil {
		reason = strings.TrimSpace(*req.Reason)
		if n := len([]rune(reason)); n < 1 || n > 500 {
			writeError(c.w, http.StatusBadRequest, "invalid", "Reason is from 1 to 500 characters: why you are joining the spaces this group is in.")
			return
		}
		// The takeover key, in the group's tenant (a group the caller does not
		// see is answered as missing by AddGroupPeople).
		if slices.Contains(req.UserIDs, c.user().ID) {
			if g, err := s.spaces.Group(c.r.Context(), c.reach(), id); err == nil {
				if err := s.allow(c, authz.TenantSpacesTakeover, g.TenantID); err != nil {
					s.refuse(c.w, err)
					return
				}
				join.Explicit = true
			}
		}
	}
	added, already, ids, gained, err := s.spaces.AddGroupPeople(c.r.Context(), c.reach(), id, req.UserIDs, join)
	if errors.Is(err, spaces.ErrTakeover) {
		writeError(c.w, http.StatusForbidden, "takeover_required", "Adding yourself to this group gives you a role in spaces you are not a member of: send a reason to do it as an audited takeover.")
		return
	}
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	if added > 0 {
		tenant := s.groupTenant(c, id)
		s.auditGroupPeople(c, tenant, "group_member_added", "", id, ids, viaAdmin)
		if !gained.Empty() {
			s.auditGroup(c, tenant, "group_self_added", c.user().ID, map[string]any{"group": id, "spaces": nonNil(gained.Spaces), "roles": nonNil(gained.Roles), "reason": reason})
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Added   int `json:"added"`
		Already int `json:"already"`
	}{added, already})
}

func (s *server) adminRemoveGroupMember(c *call) {
	id, user := c.r.PathValue("group"), c.r.PathValue("user")
	if err := s.spaces.RemoveGroupPerson(c.r.Context(), c.reach(), id, user, c.p.Access); err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	s.auditGroupPeople(c, s.groupTenant(c, id), "group_member_removed", user, id, []string{user}, viaAdmin)
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) adminGroupSpaces(c *call) {
	s.groupSpacesPage(c, c.reach(), c.r.PathValue("group"))
}

// groupSpacesPage answers a page of the spaces a group is a member of (see groupPeoplePage).
func (s *server) groupSpacesPage(c *call, sc store.Scope, id string) {
	limit, ok := listLimit(c, defaultAdminLimit, maxAdminLimit)
	if !ok {
		return
	}
	rows, next, err := s.spaces.GroupSpaces(c.r.Context(), sc, id, c.r.URL.Query().Get("cursor"), limit)
	if s.badList(c, err) {
		return
	}
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	type item struct {
		ID          string   `json:"id"`
		Name        string   `json:"name"`
		Role        string   `json:"role"`
		RoleName    string   `json:"roleName,omitempty"`
		Permissions []string `json:"permissions"`
	}
	sets, err := s.spaces.RoleSets(c.r.Context(), s.groupTenant(c, id))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]item, len(rows))
	for i, r := range rows {
		items[i] = item{r.ID, r.Name, r.Role, spaces.RoleNameOf(sets, r.Role), spaces.PermsOfRole(sets, r.Role).Names()}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items []item `json:"items"`
		Next  string `json:"next"`
	}{items, next})
}

// --- everyone signed in --------------------------------------------------------------

func (s *server) findGroups(c *call) {
	q := c.r.URL.Query().Get("q")
	if n := utf8.RuneCountInString(q); n < 1 || n > 80 {
		writeError(c.w, http.StatusBadRequest, "invalid", "Q is 1 to 80 characters.")
		return
	}
	limit, ok := listLimit(c, 20, 20)
	if !ok {
		return
	}
	l, err := s.spaces.FindGroups(c.r.Context(), c.ownScope(), q, limit)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Groups []groupRef `json:"groups"`
	}{toGroupRefs(l)})
}

// --- groups in a space ---------------------------------------------------------------

func (s *server) effectiveMembers(c *call) {
	limit, ok := listLimit(c, defaultAdminLimit, maxAdminLimit)
	if !ok {
		return
	}
	q := c.r.URL.Query()
	rows, next, err := s.spaces.EffectiveMembers(c.r.Context(), c.sp, q.Get("q"), q.Get("cursor"), limit)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type via struct {
		GroupID  string `json:"groupId"`
		Name     string `json:"name"`
		Role     string `json:"role"`
		RoleName string `json:"roleName,omitempty"`
	}
	type item struct {
		UserID   string `json:"userId"`
		Username string `json:"username"`
		Name     string `json:"name"`
		// Role names what the person may do together (spaces.EffectiveRole), "" when no role holds exactly that;
		// Permissions are those; DirectRole is their own stored role.
		Role           string   `json:"role"`
		RoleName       string   `json:"roleName,omitempty"`
		Permissions    []string `json:"permissions"`
		DirectRole     string   `json:"directRole"`
		DirectRoleName string   `json:"directRoleName,omitempty"`
		Groups         []via    `json:"groups"`
		You            bool     `json:"you"`
	}
	sets, err := s.spaces.RoleSets(c.r.Context(), c.sp.Info.TenantID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	items := make([]item, len(rows))
	for i, r := range rows {
		g := make([]via, len(r.Groups))
		for j, x := range r.Groups {
			g[j] = via{x.GroupID, x.Name, x.Role, spaces.RoleNameOf(sets, x.Role)}
		}
		role, ps := spaces.EffectiveRole(sets, r.DirectRole, r.Groups)
		items[i] = item{r.UserID, r.Username, r.Name, role, spaces.RoleNameOf(sets, role), ps.Names(), r.DirectRole, spaces.RoleNameOf(sets, r.DirectRole), g, r.UserID == c.user().ID}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Items        []item         `json:"items"`
		Next         string         `json:"next"`
		Organization *orgAccessResp `json:"organization"`
	}{items, next, orgAccessOf(c.sp.Info)})
}

func (s *server) addSpaceGroup(c *call) {
	var req struct {
		GroupID string `json:"groupId"`
		Role    string `json:"role"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	g, err := s.spaces.AddSpaceGroup(c.r.Context(), c.sp, c.user().ID, req.GroupID, req.Role)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	d := map[string]any{"space": c.sp.Info.ID, "group": g.GroupID, "role": g.Role}
	s.nameRoles(c.r.Context(), d, g.Role)
	s.auditGroup(c, s.groupTenant(c, g.GroupID), "space_group_added", "", d)
	writeJSON(c.w, http.StatusCreated, toGroupMember(*g))
}

func (s *server) patchSpaceGroup(c *call) {
	var req struct {
		Role string `json:"role"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	g, old, err := s.spaces.SetSpaceGroupRole(c.r.Context(), c.sp, c.user().ID, c.r.PathValue("group"), req.Role)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if old != g.Role {
		d := map[string]any{"space": c.sp.Info.ID, "group": g.GroupID, "role": map[string]string{"old": old, "new": g.Role}}
		s.nameRoles(c.r.Context(), d, old, g.Role)
		s.auditGroup(c, s.groupTenant(c, g.GroupID), "space_group_changed", "", d)
	}
	writeJSON(c.w, http.StatusOK, toGroupMember(*g))
}

func (s *server) deleteSpaceGroup(c *call) {
	id := c.r.PathValue("group")
	old, err := s.spaces.RemoveSpaceGroup(c.r.Context(), c.sp, c.user().ID, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	d := map[string]any{"space": c.sp.Info.ID, "group": id, "role": old}
	s.nameRoles(c.r.Context(), d, old)
	s.auditGroup(c, s.groupTenant(c, id), "space_group_removed", "", d)
	c.w.WriteHeader(http.StatusNoContent)
}
