package api

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// An organisation's custom roles (docs/design/custom-roles.md, 4; the contract is "Custom roles" in docs/api.md).
// Roles of the organisation's own level and of its spaces are made here; the second are held through a space's
// members (internal/spaces), not through the holders routes, which answer them 400 invalid_role. The rules of who may give what live in authz.Subject.Covers and run inside the
// store's transactions (store.GiveRole and the others): these handlers read the request, answer, audit and tell the
// session cache whom the change reached.

var roleRoutes = []route{
	{"GET", "/api/admin/tenants/{tenant}/roles", needs(authz.TenantUsersRead).on(settings.FeatureCustomRoles), true, false, false, (*server).adminListRoles},
	{"POST", "/api/admin/tenants/{tenant}/roles", needs(authz.TenantRolesManage), true, false, false, (*server).adminCreateRole},
	{"GET", "/api/admin/tenants/{tenant}/roles/{id}", needs(authz.TenantUsersRead).on(settings.FeatureCustomRoles), true, false, false, (*server).adminGetRole},
	{"PATCH", "/api/admin/tenants/{tenant}/roles/{id}", needs(authz.TenantRolesManage), true, false, false, (*server).adminPatchRole},
	{"DELETE", "/api/admin/tenants/{tenant}/roles/{id}", needs(authz.TenantRolesManage), true, false, false, (*server).adminDeleteRole},
	{"PUT", "/api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}", needs(authz.TenantRolesManage), true, false, false, (*server).adminGiveRole},
	{"DELETE", "/api/admin/tenants/{tenant}/roles/{id}/holders/{kind}/{subject}", needs(authz.TenantRolesManage), true, false, false, (*server).adminTakeRole},
}

func init() { routeTable = append(routeTable, roleRoutes...) }

// roleHoldersShown is how many people and how many groups GET …/roles/{id} lists.
const roleHoldersShown = 200

type roleResp struct {
	ID          string   `json:"id"`
	Scope       string   `json:"scope"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Keys        []string `json:"keys"`
	// Permissions are the short names of a space role's keys (read, write, members, manage); absent for an
	// organisation's role.
	Permissions []string `json:"permissions,omitempty"`
	// People and Groups are how many hold it directly (an organisation's role), or how many members and groups of
	// spaces hold it (a space role, which also says in how many Spaces).
	People  int    `json:"people"`
	Groups  int    `json:"groups"`
	Spaces  int    `json:"spaces,omitempty"`
	Created string `json:"created"`
	Updated string `json:"updated"`
}

func toRole(r store.Role, people, groups int) roleResp {
	out := roleResp{ID: r.ID, Scope: r.Scope, Name: r.Name, Description: r.Description, Keys: orEmpty(r.Keys), People: people, Groups: groups,
		Created: rfc3339(r.Created), Updated: rfc3339(r.Updated)}
	if r.Scope == store.RoleScopeSpace {
		out.Permissions = authz.SpacePerms(r.Keys).Names()
	}
	return out
}

func toSpaceRole(r store.Role, u store.SpaceRoleUse) roleResp {
	out := toRole(r, u.Members, u.Groups)
	out.Spaces = u.Spaces
	return out
}

type builtInRoleResp struct {
	Name string   `json:"name"`
	Keys []string `json:"keys"`
}

// spaceBuiltInResp is a built-in role of spaces with what it gives.
type spaceBuiltInResp struct {
	Name        string   `json:"name"`
	Keys        []string `json:"keys"`
	Permissions []string `json:"permissions"`
}

// roleTenant is the {tenant} of a role route: one the caller holds the key in, else not found.
func (s *server) roleTenant(c *call, key authz.Key) (string, bool) { return s.memberTenant(c, key) }

// roleScopeOf checks the level (a role's scope) the request names: the organisation's own or its spaces', and "" for
// the list, which then has both.
func roleScopeOf(c *call, scope string) (string, bool) {
	switch scope {
	case "", store.RoleScopeTenant, store.RoleScopeSpace:
		return scope, true
	}
	writeError(c.w, http.StatusBadRequest, "invalid_role", "Scope is tenant or space.")
	return "", false
}

// adminListRoles is GET /api/admin/tenants/{tenant}/roles[?level=tenant|space]: the organisation's roles by name (of
// both levels without level), with how many hold each, and the built-in roles of both levels with what they hold,
// which are not editable. (The level is not called scope, which is the request's acting scope everywhere.)
func (s *server) adminListRoles(c *call) {
	t, ok := s.roleTenant(c, authz.TenantUsersRead)
	if !ok {
		return
	}
	level, ok := roleScopeOf(c, c.r.URL.Query().Get("level"))
	if !ok {
		return
	}
	if held := c.r.URL.Query().Get("heldBy"); held != "" {
		s.listRolesHeldBy(c, t, level, held)
		return
	}
	ctx := c.r.Context()
	rows, err := store.ListRolesOf(ctx, s.opt.Store.Q(), t, level)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var people, groups map[string]int
	var uses map[string]store.SpaceRoleUse
	if level != store.RoleScopeSpace {
		if people, groups, err = store.RoleHolderCounts(ctx, s.opt.Store.Q(), t); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	if level != store.RoleScopeTenant {
		if uses, err = store.SpaceRoleUses(ctx, s.opt.Store.Q(), t); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	out := make([]roleResp, len(rows))
	for i, r := range rows {
		if r.Scope == store.RoleScopeSpace {
			out[i] = toSpaceRole(r, uses[r.ID])
		} else {
			out[i] = toRole(r, people[r.ID], groups[r.ID])
		}
	}
	builtIn := make([]builtInRoleResp, 0, 3)
	for _, n := range []string{"admin", "member", "viewer"} {
		builtIn = append(builtIn, builtInRoleResp{n, authz.AccountRoleKeys(n).Names()})
	}
	spaceBuiltIn := make([]spaceBuiltInResp, 0, 3)
	for _, n := range perm.RoleNames() {
		ps, _ := perm.ForRole(n)
		spaceBuiltIn = append(spaceBuiltIn, spaceBuiltInResp{n, authz.SpaceKeyNames(ps), ps.Names()})
	}
	writeJSON(c.w, http.StatusOK, struct {
		Roles        []roleResp         `json:"roles"`
		BuiltIn      []builtInRoleResp  `json:"builtIn"`
		SpaceBuiltIn []spaceBuiltInResp `json:"spaceBuiltIn"`
		Limits       roleLimitsResp     `json:"limits"`
	}{out, builtIn, spaceBuiltIn, roleLimitsResp{store.MaxRolesPerLevel, store.MaxDirectRoles, store.MaxRoleNameLen, store.MaxRoleDescriptionLen}})
}

// heldRoleResp is an organisation role in the answer of the list with heldBy: the role without its counts, whether
// the subject holds it directly, and the groups of a person that give it too.
type heldRoleResp struct {
	ID          string         `json:"id"`
	Scope       string         `json:"scope"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Keys        []string       `json:"keys"`
	Created     string         `json:"created"`
	Updated     string         `json:"updated"`
	Direct      bool           `json:"direct"`
	ViaGroups   []roleGroupRef `json:"viaGroups"`
}

type roleGroupRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// listRolesHeldBy is GET …/roles?heldBy=user:{id}|group:{id}: the organisation roles the person or the group holds,
// in one read. A subject that is not of the organisation (or does not exist) has none: the same empty list.
func (s *server) listRolesHeldBy(c *call, tenant, level, held string) {
	kind, id, ok := strings.Cut(held, ":")
	if !ok || id == "" || kind != store.GrantToUser && kind != store.GrantToGroup || level == store.RoleScopeSpace {
		writeError(c.w, http.StatusBadRequest, "invalid", "heldBy is user:{id} or group:{id}, for the roles of the organisation.")
		return
	}
	rows, err := store.RolesHeldBy(c.r.Context(), s.opt.Store.Q(), tenant, kind, id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]heldRoleResp, len(rows))
	for i, r := range rows {
		via := make([]roleGroupRef, len(r.ViaGroups))
		for j, g := range r.ViaGroups {
			via[j] = roleGroupRef{g.ID, g.Name}
		}
		out[i] = heldRoleResp{r.ID, r.Scope, r.Name, r.Description, orEmpty(r.Keys), rfc3339(r.Created), rfc3339(r.Updated), r.Direct, via}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Roles []heldRoleResp `json:"roles"`
	}{out})
}

type roleLimitsResp struct {
	Roles       int `json:"roles"`
	PerPerson   int `json:"perPerson"`
	Name        int `json:"name"`
	Description int `json:"description"`
}

type roleHolderResp struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
	// Space and SpaceName are where a space role is held (one row for each space).
	Space     string `json:"space,omitempty"`
	SpaceName string `json:"spaceName,omitempty"`
	Since     string `json:"since"`
}

func toSpaceHolders(l []store.SpaceRoleHolder) []roleHolderResp {
	out := make([]roleHolderResp, len(l))
	for i, h := range l {
		out[i] = roleHolderResp{h.Kind, h.ID, h.Name, h.Username, h.SpaceID, h.SpaceName, rfc3339(h.Since)}
	}
	return out
}

func toHolders(l []store.RoleHolder) []roleHolderResp {
	out := make([]roleHolderResp, len(l))
	for i, h := range l {
		out[i] = roleHolderResp{Kind: h.Kind, ID: h.ID, Name: h.Name, Username: h.Username, Since: rfc3339(h.Since)}
	}
	return out
}

// loadRole is the role of {id} in the tenant, or a 404 (a role of another organisation is answered as missing, as
// is one of the site).
func (s *server) loadRole(c *call, tenant string) (*store.Role, bool) {
	r, err := store.GetRole(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("id"))
	if err == nil && (r.TenantID != tenant || r.Scope != store.RoleScopeTenant && r.Scope != store.RoleScopeSpace) {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such role.")
		return nil, false
	} else if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	return r, true
}

// adminGetRole is GET …/roles/{id}: the role with who holds it (people and groups, at most 200 of each).
func (s *server) adminGetRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantUsersRead)
	if !ok {
		return
	}
	r, ok := s.loadRole(c, t)
	if !ok {
		return
	}
	ctx := c.r.Context()
	type holders struct {
		People []roleHolderResp `json:"people"`
		Groups []roleHolderResp `json:"groups"`
	}
	if r.Scope == store.RoleScopeSpace {
		people, groups, err := store.SpaceRoleHolders(ctx, s.opt.Store.Q(), r.ID, roleHoldersShown)
		if err == nil {
			var use store.SpaceRoleUse
			if use, err = store.SpaceRoleUseOf(ctx, s.opt.Store.Q(), r.ID); err == nil {
				writeJSON(c.w, http.StatusOK, struct {
					Role    roleResp `json:"role"`
					Holders holders  `json:"holders"`
				}{toSpaceRole(*r, use), holders{toSpaceHolders(people), toSpaceHolders(groups)}})
				return
			}
		}
		s.fail(c.w, err)
		return
	}
	people, groups, err := store.RoleHolders(ctx, s.opt.Store.Q(), r.ID, roleHoldersShown)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	np, ng, err := store.RoleHolderCounts(ctx, s.opt.Store.Q(), t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Role    roleResp `json:"role"`
		Holders holders  `json:"holders"`
	}{toRole(*r, np[r.ID], ng[r.ID]), holders{toHolders(people), toHolders(groups)}})
}

// adminCreateRole is POST …/roles {"scope", "name", "description", "keys"}: 201 with the role (scope tenant, the
// default, or space, whose keys are some of the four space keys including space.read). 400 invalid_role for a
// name, a key or a scope the rules refuse, 409 role_exists, 409 role_limit, 403 forbidden (outranked) for keys the
// caller does not hold.
func (s *server) adminCreateRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantRolesManage)
	if !ok {
		return
	}
	var req struct {
		Scope       string   `json:"scope"`
		Name        string   `json:"name"`
		Description string   `json:"description"`
		Keys        []string `json:"keys"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	scope, ok := roleScopeOf(c, req.Scope)
	if !ok {
		return
	}
	if scope == "" {
		scope = store.RoleScopeTenant
	}
	now := s.now()
	r := store.Role{TenantID: t, Scope: scope, Name: req.Name, Description: req.Description, Keys: req.Keys, Created: now, Updated: now}
	// The caller's cleaned name and description are what is stored and audited.
	var err error
	if r.Name, err = store.CleanRoleName(req.Name); err == nil {
		r.Description, err = store.CleanRoleDescription(req.Description)
	}
	// A role's id has a page id's shape (a space member's role is a built-in role's name or a page-shaped id), whose
	// 20 random bits meet within a second often enough: the store reports a taken name as ErrRoleExists, so a unique
	// violation left is a taken id, and a new one is tried.
	for attempt := 0; err == nil; attempt++ {
		r.ID = page.NewID(now)
		err = s.opt.Store.CreateRole(c.r.Context(), c.p.Access, r)
		if !store.IsUnique(err) || attempt >= 4 {
			break
		}
		err = nil
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "role_created", Actor: c.user().ID, Tenant: t,
		Detail: map[string]any{"role": r.ID, "name": r.Name, "scope": r.Scope, "keys": orEmpty(r.Keys)}})
	c.w.Header().Set("Location", "/api/admin/tenants/"+url.PathEscape(t)+"/roles/"+url.PathEscape(r.ID))
	writeJSON(c.w, http.StatusCreated, struct {
		Role roleResp `json:"role"`
	}{toRole(r, 0, 0)})
}

// adminPatchRole is PATCH …/roles/{id} {"name", "description", "keys"}: what is sent changes. The keys being added
// must be ones the caller holds. A change of the keys reaches every holder at their next request. A space role that
// spaces use is not given space.manage (409 role_in_use).
func (s *server) adminPatchRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantRolesManage)
	if !ok {
		return
	}
	var req struct {
		Name        *string   `json:"name"`
		Description *string   `json:"description"`
		Keys        *[]string `json:"keys"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	if req.Name == nil && req.Description == nil && req.Keys == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Send a name, a description or keys.")
		return
	}
	if _, ok := s.loadRole(c, t); !ok {
		return
	}
	var keys []string
	if req.Keys != nil {
		keys = *req.Keys
	}
	if req.Name != nil {
		n, err := store.CleanRoleName(*req.Name)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		req.Name = &n
	}
	if req.Description != nil {
		d, err := store.CleanRoleDescription(*req.Description)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		req.Description = &d
	}
	ch, err := s.opt.Store.ChangeRole(c.r.Context(), c.p.Access, t, c.r.PathValue("id"), req.Name, req.Description, keys, req.Keys != nil, s.now())
	// The store reports a taken name as ErrRoleExists; any other unique violation (a taken id) is not one.
	if errors.Is(err, store.ErrRoleInUse) {
		// Adding space.manage to a role that spaces use would be a way round the takeover rule.
		writeError(c.w, http.StatusConflict, "role_in_use", "Spaces already use this role, so it cannot be given the management of a space. Make a new role for that.")
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if ch.After.Scope == store.RoleScopeSpace {
		s.spaces.MembershipChanged(ch.Reach...) // the access lists of the people it reaches
	} else {
		s.auth.RolesChangedFor(ch.Reach...)
	}
	detail := map[string]any{"role": ch.After.ID, "name": ch.After.Name, "scope": ch.After.Scope}
	if ch.Before.Name != ch.After.Name {
		detail["renamed"] = map[string]string{"from": ch.Before.Name, "to": ch.After.Name}
	}
	if ch.Before.Description != ch.After.Description {
		detail["description"] = true
	}
	added, removed := keyDiff(ch.Before.Keys, ch.After.Keys)
	if len(added) > 0 || len(removed) > 0 {
		detail["added"], detail["removed"] = added, removed
	}
	if len(detail) > 3 {
		s.audit(c, auth.AuditEvent{Kind: "role_changed", Actor: c.user().ID, Tenant: t, Detail: detail})
	}
	if ch.After.Scope == store.RoleScopeSpace {
		use, err := store.SpaceRoleUseOf(c.r.Context(), s.opt.Store.Q(), ch.After.ID)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		writeJSON(c.w, http.StatusOK, struct {
			Role roleResp `json:"role"`
		}{toSpaceRole(*ch.After, use)})
		return
	}
	people, groups, err := store.RoleHolderCounts(c.r.Context(), s.opt.Store.Q(), t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Role roleResp `json:"role"`
	}{toRole(*ch.After, people[ch.After.ID], groups[ch.After.ID])})
}

// keyDiff is the keys in after and not in before, and in before and not in after, in order.
func keyDiff(before, after []string) (added, removed []string) {
	added, removed = []string{}, []string{}
	for _, k := range after {
		if !slices.Contains(before, k) {
			added = append(added, k)
		}
	}
	for _, k := range before {
		if !slices.Contains(after, k) {
			removed = append(removed, k)
		}
	}
	return added, removed
}

// adminDeleteRole is DELETE …/roles/{id}[?replaceWith=viewer|editor]: the role and its grants go in one transaction,
// and the people it reached are read again at their next request. A space role that members or groups of spaces
// hold is deleted with replaceWith, which they are given in its place in the same transaction; without it the
// answer is 409 role_in_use with the counts (members, groups, spaces). 204.
func (s *server) adminDeleteRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantRolesManage)
	if !ok {
		return
	}
	if _, ok := s.loadRole(c, t); !ok {
		return
	}
	with := c.r.URL.Query().Get("replaceWith")
	rm, err := s.opt.Store.RemoveRole(c.r.Context(), c.p.Access, t, c.r.PathValue("id"), with)
	var inUse *store.RoleInUseError
	switch {
	case errors.As(err, &inUse):
		writeJSON(c.w, http.StatusConflict, struct {
			errorBody
			Members int `json:"members"`
			Groups  int `json:"groups"`
			Spaces  int `json:"spaces"`
		}{errorBody{Error: "role_in_use", Message: "Members or groups of spaces hold this role: name replaceWith (viewer or editor) to give them in its place.", Request: localapi.RequestNumber(c.w)},
			inUse.Use.Members, inUse.Use.Groups, inUse.Use.Spaces})
		return
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such role.")
		return
	case err != nil:
		s.fail(c.w, err)
		return
	}
	detail := map[string]any{"role": rm.Role.ID, "name": rm.Role.Name, "scope": rm.Role.Scope, "keys": orEmpty(rm.Role.Keys), "people": rm.People, "groups": rm.Groups}
	if rm.Role.Scope == store.RoleScopeSpace {
		detail["spaces"] = rm.Spaces
		if len(rm.Reach) > 0 {
			detail["replacedWith"] = with
		}
		s.spaces.MembershipChanged(rm.Reach...)
	} else {
		s.auth.RolesChangedFor(rm.Reach...)
	}
	s.audit(c, auth.AuditEvent{Kind: "role_deleted", Actor: c.user().ID, Tenant: t, Detail: detail})
	c.w.WriteHeader(http.StatusNoContent)
}

// holderOf is the {kind} and {subject} of a holders route.
func holderOf(c *call) (kind, subject string, ok bool) {
	switch c.r.PathValue("kind") {
	case "user", "users":
		kind = store.GrantToUser
	case "group", "groups":
		kind = store.GrantToGroup
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", "A role is held by a user or a group.")
		return "", "", false
	}
	return kind, c.r.PathValue("subject"), true
}

// tenantLevelRole is false, with the answer written, for a role of the spaces' level: it is held through a space's
// members and not through the holders routes (400 invalid_role). A role that does not exist is left to the act.
func (s *server) tenantLevelRole(c *call, tenant string) bool {
	r, err := store.GetRole(c.r.Context(), s.opt.Store.Q(), c.r.PathValue("id"))
	if err == nil && r.TenantID == tenant && r.Scope == store.RoleScopeSpace {
		writeError(c.w, http.StatusBadRequest, "invalid_role", "A space role is held through the members of a space, not through grants.")
		return false
	}
	return true
}

// failRole answers the refusals of giving or taking a role.
func (s *server) failRole(c *call, err error) {
	switch {
	case errors.Is(err, store.ErrNotMember):
		writeError(c.w, http.StatusNotFound, "not_found", "That person is not a member of this organization.")
	case errors.Is(err, store.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", "No such role, or nobody of this organization holds it.")
	default:
		s.fail(c.w, err)
	}
}

// adminGiveRole is PUT …/roles/{id}/holders/{kind}/{subject} (kind user or group): the role is given to a member of
// the organisation or to one of its groups; one the caller does not hold every key of is 403 forbidden (outranked),
// a person who is not a member 404, a person who holds 20 roles already 409 role_limit. Giving it again is 204 and
// changes nothing.
func (s *server) adminGiveRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantRolesManage)
	if !ok {
		return
	}
	kind, subject, ok := holderOf(c)
	if !ok || !s.tenantLevelRole(c, t) {
		return
	}
	g, err := s.opt.Store.GiveRole(c.r.Context(), c.p.Access, t, c.r.PathValue("id"), kind, subject, s.now())
	if store.IsUnique(err) {
		err, g.Changed = nil, false // given at the same moment by another request
	}
	if err != nil {
		s.failRole(c, err)
		return
	}
	if g.Changed {
		s.auth.RolesChangedFor(g.Reach...)
		s.auditHolder(c, auth.AuditEvent{Kind: "role_granted", Actor: c.user().ID, Tenant: t}, g.Role, kind, subject)
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// adminTakeRole is DELETE …/roles/{id}/holders/{kind}/{subject}: the role is taken back. 204; 404 when it was not held.
func (s *server) adminTakeRole(c *call) {
	t, ok := s.roleTenant(c, authz.TenantRolesManage)
	if !ok {
		return
	}
	kind, subject, ok := holderOf(c)
	if !ok || !s.tenantLevelRole(c, t) {
		return
	}
	g, err := s.opt.Store.TakeRole(c.r.Context(), c.p.Access, t, c.r.PathValue("id"), kind, subject)
	if err != nil {
		s.failRole(c, err)
		return
	}
	s.auth.RolesChangedFor(g.Reach...)
	s.auditHolder(c, auth.AuditEvent{Kind: "role_revoked", Actor: c.user().ID, Tenant: t}, g.Role, kind, subject)
	c.w.WriteHeader(http.StatusNoContent)
}

// auditHolder completes role_granted and role_revoked with the role's id and name and the subject.
func (s *server) auditHolder(c *call, ev auth.AuditEvent, r *store.Role, holder, id string) {
	ev.Detail = map[string]any{"role": r.ID, "name": r.Name, "subject": map[string]string{"kind": holder, "id": id}}
	if holder == store.GrantToUser {
		ev.User = id
		if u, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), id); err == nil {
			ev.Username = u.Username
		}
	}
	s.audit(c, ev)
}
