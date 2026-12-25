package api

import (
	"errors"
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/clientinfo"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// The person's page of the administration (milestone 3.10): their sessions and
// connected accounts, which only an administrator of the whole server sees, and
// the places they belong to. A tenant's administrator is answered as for a
// person who does not exist, so nothing tells them the page is there.

// canAdministerAccount is the one check of every act on a person's account
// (password, address, name, passkeys, sessions, linked sign-ins, tokens, state,
// deletion, viewing as them): a site key, held across the site, and nothing
// else. An organisation's administrators manage memberships (role, suspend,
// remove), never the account (3.7, owner 2026-11-29: "orgs manage only org
// things; a person manages their own account"). A site administrator who
// entered an organisation's scope holds no site key there, so is refused too:
// accounts are acted on in the site's own console.
func (c *call) canAdministerAccount(target string, key authz.Key) bool {
	return c.p != nil && c.siteWide(key)
}

// heldAccount answers for a person's account an organisation's administrator
// asks about: 404 no such user for anyone outside the scope (a person only in
// another organisation is as if not there), 403 account_not_held for a member
// of the scope when the caller holds no site key for the act. It returns
// whether the act may go on. The id is the path's {id} (or {user}).
func (s *server) heldAccount(c *call, key authz.Key, missing ...string) bool {
	id := c.r.PathValue("id")
	if id == "" {
		id = c.r.PathValue("user")
	}
	code := "not_found"
	if len(missing) > 0 {
		code = missing[0] // the deletion's own code, user_not_found
	}
	if _, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), c.reach(), id); errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, code, "No such user.")
		return false
	} else if err != nil {
		s.fail(c.w, err)
		return false
	}
	if c.canAdministerAccount(id, key) {
		// An act that changes the account is not for someone who holds less than the person does in some
		// organisation of theirs (docs/design/custom-roles.md, 2.4): reading and viewing are not such acts.
		if key != authz.TenantUsersRead && key != authz.TenantUsersViewAs && s.refuseOutranked(c, id) {
			return false
		}
		return true
	}
	s.accountNotHeld(c)
	return false
}

// refuseOutranked answers 403 forbidden, reason outranked, and returns true, when the caller does not hold every
// key the person holds in each organisation they are in (store.CoverAccount: nothing is read while no custom
// role exists).
func (s *server) refuseOutranked(c *call, userID string) bool {
	if c.p == nil {
		return false
	}
	if err := store.CoverAccount(c.r.Context(), s.opt.Store.Q(), c.p.Access, userID); err != nil {
		s.fail(c.w, err)
		return true
	}
	return false
}

// heldAccountFresh is heldAccount for an act that asks the administrator to be fresh (stepup.go): asked once
// the act is found allowed, so that nobody else is told anything.
func (s *server) heldAccountFresh(c *call, key authz.Key, missing ...string) bool {
	return s.heldAccount(c, key, missing...) && s.requireFresh(c)
}

// accountsOnly is heldAccount for an act on accounts that names no one (the
// people's tokens and grants).
func (s *server) accountsOnly(c *call, key authz.Key) bool {
	if c.canAdministerAccount("", key) {
		return true
	}
	s.accountNotHeld(c)
	return false
}

func (s *server) accountNotHeld(c *call) {
	writeError(c.w, http.StatusForbidden, "account_not_held", "Only a site administrator acts on a person's account; an organization manages their membership.")
}

type sessionResp struct {
	ID        string `json:"id"`
	UserAgent string `json:"userAgent"`
	// Method is how they signed in: "password", "passkey", "sso:<provider>", "invite", "registration" or "setup" ("" when not known).
	Method   string `json:"method"`
	Created  string `json:"created"`
	LastUsed string `json:"lastUsed"`
	Held     bool   `json:"held,omitempty"`
	// Current is the session of this request: the administrator's own.
	Current bool `json:"current,omitempty"`
	// Client is what the client said it is, null when nothing is known.
	Client *clientinfo.Client `json:"client"`
}

// clientOf is a client as the API says it: null when nothing is known.
func clientOf(c clientinfo.Client) *clientinfo.Client {
	if !c.Known() {
		return nil
	}
	return &c
}

// sessionsViewed records that an administrator looked at another person's sessions, at most once an hour for
// each of the two.
func (s *server) sessionsViewed(c *call, userID string) {
	if c.p.User.ID == userID || !s.sessionViews.first(c.p.User.ID+"\x00"+userID, s.now()) {
		return
	}
	u, err := store.GetUser(c.r.Context(), s.opt.Store.Q(), store.AllTenants(), userID)
	if err != nil {
		s.log.Warn("could not record a look at a person's sessions", "error", err)
		return
	}
	s.auth.AuditIn(c.r.Context(), auth.AuditEvent{Kind: "sessions_viewed", Actor: c.p.User.ID, User: userID, Username: u.Username, IP: s.auth.ClientAddr(c.r)})
}

func (s *server) userSessions(c *call) {
	if !s.heldAccount(c, authz.TenantUsersRead) {
		return
	}
	rows, err := s.auth.UserSessions(c.r.Context(), c.p, c.r.PathValue("id"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.sessionsViewed(c, c.r.PathValue("id"))
	items := make([]sessionResp, len(rows))
	for i, r := range rows {
		items[i] = sessionResp{r.ID, r.UserAgent, r.Method, rfc3339(r.Created), rfc3339(r.LastUsed), r.Held, r.Current, clientOf(r.Client)}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Sessions []sessionResp `json:"sessions"`
	}{items})
}

func (s *server) endUserSession(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersManage) {
		return
	}
	if err := s.auth.EndUserSession(c.r.Context(), c.p, c.r.PathValue("id"), c.r.PathValue("session"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) endUserSessions(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersManage) {
		return
	}
	n, err := s.auth.EndUserSessions(c.r.Context(), c.p, c.r.PathValue("id"), s.auth.ClientAddr(c.r))
	if err == nil {
		err = s.endApps(c, c.r.PathValue("id"), "admin")
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Ended int `json:"ended"`
	}{n})
}

func (s *server) userLinks(c *call) {
	if !s.heldAccount(c, authz.TenantUsersRead) {
		return
	}
	rows, err := s.auth.UserLinks(c.r.Context(), c.p, c.r.PathValue("id"))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Links []signinLinkResp `json:"links"`
	}{toLinks(rows)})
}

func (s *server) disconnectUserLink(c *call) {
	if !s.heldAccountFresh(c, authz.TenantUsersManage) {
		return
	}
	if err := s.auth.DisconnectLink(c.r.Context(), c.p, c.r.PathValue("id"), c.r.PathValue("link"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// maxMemberships is the most spaces (and groups) the person's page lists.
const maxMemberships = 200

// userMemberships is the spaces a person is a member of and the groups they are in. A
// tenant administrator's answer leaves the person's personal space out.
func (s *server) userMemberships(c *call) {
	ctx := c.r.Context()
	id := c.r.PathValue("id")
	if _, err := store.GetUser(ctx, s.opt.Store.Q(), c.adminReach(), id); errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such user.")
		return
	} else if err != nil {
		s.fail(c.w, err)
		return
	}
	spaces, err := store.ListUserSpacesIn(ctx, s.opt.Store.Q(), c.adminReach(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	groups, err := store.UserGroupsIn(ctx, s.opt.Store.Q(), c.reach(), id)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type spaceItem struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		// Role is what is stored (a built-in role's name or the id of a space role); RoleName the space role's name.
		Role     string `json:"role"`
		RoleName string `json:"roleName,omitempty"`
		Personal bool   `json:"personal"`
	}
	type groupItem struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	out := struct {
		Spaces []spaceItem `json:"spaces"`
		Groups []groupItem `json:"groups"`
	}{[]spaceItem{}, []groupItem{}}
	for _, sp := range spaces {
		if sp.Personal && !c.can(authz.SiteSpacesPersonalMeta) {
			continue
		}
		if len(out.Spaces) < maxMemberships {
			it := spaceItem{ID: sp.ID, Name: sp.Name, Role: sp.Role, Personal: sp.Personal}
			if !perm.ValidRole(sp.Role) {
				it.RoleName = s.roleLabel(ctx, sp.Role)
			}
			out.Spaces = append(out.Spaces, it)
		}
	}
	for _, g := range groups {
		if len(out.Groups) < maxMemberships {
			out.Groups = append(out.Groups, groupItem{g.ID, g.Name, g.Source})
		}
	}
	writeJSON(c.w, http.StatusOK, out)
}
