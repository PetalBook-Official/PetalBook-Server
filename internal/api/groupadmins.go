package api

import (
	"errors"
	"net/http"
	"sync"

	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Group administrators (5.10 part 4); the contract is "Group administrators" in docs/api.md.
//
// A member of a group marked admin holds authz.GroupMembersManage on that group. The key is asked here, in the
// handlers of /api/groups/{group}: it is the person's membership that holds it, so there is nothing for the route
// table to ask.

// The ways a change of a group's people is made, as the audit row says (detail "via").
const (
	viaAdmin       = "admin"
	viaGroupAdmin  = "group_admin"
	viaSCIM        = "scim"
	viaSigninSync  = "signin_sync"
	viaInvite      = "invite"
	viaSpaceMember = "member"
	viaSpaceSelf   = "self"
)

// auditGroupPeople writes the row of a change of a group's people: one row for the request, at most
// auditlog.MaxPeople of them named. user is the person the row is about when it is one.
func (s *server) auditGroupPeople(c *call, tenant, kind, user, group string, users []string, via string) {
	s.auditGroup(c, tenant, kind, user, auditlog.People(map[string]any{"group": group, "via": via}, users))
}

// groupStanding says whether the caller stands in the organisation as a person who may administer a group in
// it: an active member who is not a viewer (a viewer reads and changes nothing).
func (s *server) groupStanding(c *call, tenant string) bool {
	if m, ok := c.p.Access.Members[tenant]; ok {
		return m.State == authz.MemberActive && m.Role != authz.RoleViewer
	}
	// The personal home's people have no membership row: their role is the account's.
	return tenant == store.DefaultTenantID && !c.user().Disabled && c.user().Role != authz.RoleViewer
}

// groupAsAdmin finds the group of the path for the caller as its administrator, answering 404 for one they are not
// in (or that is not there, or is another organisation's: the same answer) and 403 for a member who is not its
// administrator (or whose standing in the organisation does not allow it). It reports false after answering.
func (s *server) groupAsAdmin(c *call) (*store.Group, bool) {
	if s.single {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such group.")
		return nil, false
	}
	if c.p.Grant != nil {
		writeError(c.w, http.StatusForbidden, "forbidden", "A group's administration needs a session, not a token.")
		return nil, false
	}
	ctx := c.r.Context()
	g, err := s.spaces.Group(ctx, store.AllTenants(), c.r.PathValue("group"))
	if errors.Is(err, spaces.ErrGroupNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such group.")
		return nil, false
	}
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	member, admin, err := store.GroupStanding(ctx, s.opt.Store.Q(), g.ID, c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	if !member || s.closed(c, g.TenantID) {
		writeError(c.w, http.StatusNotFound, "not_found", "There is no such group.")
		return nil, false
	}
	if !admin || !s.groupStanding(c, g.TenantID) {
		writeError(c.w, http.StatusForbidden, "forbidden", "You do not administer this group.")
		return nil, false
	}
	groupAdminHook(c.user().ID)
	return g, true
}

// groupAdminHooks are called (tests; see SetGroupAdminHook) by the person's id once groupAsAdmin has let them
// through, before the change that follows opens its transaction.
var groupAdminHooks sync.Map

func groupAdminHook(user string) {
	if f, ok := groupAdminHooks.Load(user); ok {
		f.(func())()
	}
}

// administeredGroup returns the group when the caller administers it as a person with a session
// (store.ErrNotFound otherwise, for a group that is not there as well).
func (s *server) administeredGroup(c *call, id string) (*store.Group, error) {
	if c.p.Grant != nil {
		return nil, store.ErrNotFound
	}
	g, err := store.GetGroup(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return nil, err
	}
	member, admin, err := store.GroupStanding(c.r.Context(), s.opt.Store.Q(), g.ID, c.user().ID)
	if err != nil {
		return nil, err
	}
	if !member || !admin || s.closed(c, g.TenantID) || !s.groupStanding(c, g.TenantID) {
		return nil, store.ErrNotFound
	}
	return g, nil
}

// mayAppoint is the organisation's setting groups.adminsAppoint for the tenant.
func (s *server) mayAppoint(c *call, tenant string) bool {
	if s.settings == nil {
		return false
	}
	key := tenant
	if key == store.DefaultTenantID {
		key = ""
	}
	e, err := s.settings.Get(c.r.Context(), key, settings.GroupsAdminsAppoint)
	if err != nil {
		return false
	}
	on, _ := e.Value.(bool)
	return on
}

func (s *server) groupAdminGet(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		groupResp
		Appoint bool `json:"appoint"`
	}{s.toGroups([]store.Group{*g})[0], s.mayAppoint(c, g.TenantID)})
}

func (s *server) groupAdminMembers(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	s.groupPeoplePage(c, store.InTenant(g.TenantID), g.ID)
}

func (s *server) groupAdminSpaces(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	s.groupSpacesPage(c, store.InTenant(g.TenantID), g.ID)
}

func (s *server) groupAdminAddMembers(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	var req struct {
		UserIDs []string `json:"userIds"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, 64<<10) {
		return
	}
	join := spaces.GroupJoin{By: c.user().ID, GroupAdmin: true}
	added, already, ids, _, err := s.spaces.AddGroupPeople(c.r.Context(), store.InTenant(g.TenantID), g.ID, req.UserIDs, join)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	if added > 0 {
		s.auditGroupPeople(c, g.TenantID, "group_member_added", "", g.ID, ids, viaGroupAdmin)
	}
	writeJSON(c.w, http.StatusOK, struct {
		Added   int `json:"added"`
		Already int `json:"already"`
	}{added, already})
}

func (s *server) groupAdminRemoveMember(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	user := c.r.PathValue("user")
	rule := spaces.GroupAdminRule{Actor: c.user().ID, CanAppoint: s.mayAppoint(c, g.TenantID)}
	if err := s.spaces.RemoveGroupPersonAs(c.r.Context(), store.InTenant(g.TenantID), g.ID, user, rule); err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	s.auditGroupPeople(c, g.TenantID, "group_member_removed", user, g.ID, []string{user}, viaGroupAdmin)
	c.w.WriteHeader(http.StatusNoContent)
}

// groupAdminPatchMember marks and unmarks, for the group's administrator: only when the organisation lets them
// appoint, except that anyone may step down.
func (s *server) groupAdminPatchMember(c *call) {
	g, ok := s.groupAsAdmin(c)
	if !ok {
		return
	}
	var req struct {
		Admin *bool `json:"admin"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Admin == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Admin is true or false.")
		return
	}
	user := c.r.PathValue("user")
	self := user == c.user().ID
	switch {
	case self && *req.Admin:
		// Nobody marks themselves; an administrator is one already.
		writeError(c.w, http.StatusForbidden, "forbidden", "You cannot appoint yourself.")
		return
	case !self && !s.mayAppoint(c, g.TenantID):
		writeError(c.w, http.StatusForbidden, "forbidden", "Only the organisation's administrators appoint a group's administrators.")
		return
	}
	s.setGroupAdmin(c, g.TenantID, g.ID, user, *req.Admin, viaGroupAdmin)
}

// adminPatchGroupMember marks and unmarks, for the organisation's administrators.
func (s *server) adminPatchGroupMember(c *call) {
	var req struct {
		Admin *bool `json:"admin"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Admin == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Admin is true or false.")
		return
	}
	id := c.r.PathValue("group")
	g, err := s.spaces.Group(c.r.Context(), c.reach(), id)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	s.setGroupAdmin(c, g.TenantID, g.ID, c.r.PathValue("user"), *req.Admin, viaAdmin)
}

func (s *server) setGroupAdmin(c *call, tenant, group, user string, admin bool, via string) {
	sc := store.InTenant(tenant)
	changed, err := s.spaces.SetGroupAdmin(c.r.Context(), sc, group, user, admin)
	if errors.Is(err, spaces.ErrNotInGroup) {
		writeError(c.w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	if changed {
		s.auditGroup(c, tenant, "group_admin_changed", user, map[string]any{"group": group, "admin": admin, "via": via})
	}
	p, err := s.spaces.GroupPerson(c.r.Context(), sc, group, user)
	if err != nil {
		s.failAdminGroup(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, toGroupPerson(*p))
}

// accountGroups is the caller's groups as their account lists them: admin says they hold
// group.members.manage on it now.
func (s *server) accountGroups(c *call, l []store.GroupRef) []accountGroup {
	out := make([]accountGroup, len(l))
	standing := map[string]bool{}
	for i, g := range l {
		ok, seen := standing[g.Tenant]
		if !seen {
			ok = s.groupStanding(c, g.Tenant)
			standing[g.Tenant] = ok
		}
		out[i] = accountGroup{g.ID, g.Name, g.Source, g.Admin && ok}
	}
	return out
}

type accountGroup struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
	Admin  bool   `json:"admin"`
}
