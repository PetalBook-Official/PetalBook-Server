package api

import (
	"net/http"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Joining an organisation as a person who has an account (3.7): accepting an
// invitation, asking to join by a verified domain, and the organisations an
// address makes joinable. Every one of them adds a membership and changes
// nothing of the account.

// acceptInviteAsAccount is POST /api/account/invites/accept with {"token"}: the
// signed-in person accepts an invitation and is put in its organisation with its
// role. 201 with {"tenant": {id, slug, name}, "role"}.
func (s *server) acceptInviteAsAccount(c *call) {
	var req struct {
		Token string `json:"token"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	res, err := s.auth.AcceptInviteAs(c.r.Context(), c.user(), req.Token, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := struct {
		Tenant *tenantRefResp `json:"tenant"`
		Role   string         `json:"role"`
	}{s.toTenantRef(res.Tenant), res.Role}
	writeJSON(c.w, http.StatusCreated, out)
}

// accountJoinRequestResp is a request an account made, as the person sees it.
type accountJoinRequestResp struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Created string `json:"created"`
	Expires string `json:"expires"`
}

func accountJoinOf(j *auth.JoinStatus) *accountJoinRequestResp {
	if j == nil {
		return nil
	}
	return &accountJoinRequestResp{j.ID, j.State, rfc3339(j.Created), rfc3339(j.Expires)}
}

// joinable is GET /api/account/joinable: the organisations whose verified
// domains match a verified address of the signed-in person and take people that
// way, with how ("auto", "request", or "sso": signing in through the
// organisation's own single sign-on) and the person's pending request. Ones they
// are in already, disabled ones and ones whose registration is closed are not
// listed. It is the person's own: nothing is told of an address they do not hold.
func (s *server) joinable(c *call) {
	list, err := s.auth.Joinable(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	type item struct {
		Tenant  tenantRefResp           `json:"tenant"`
		Domain  string                  `json:"domain"`
		Join    string                  `json:"join"`
		Request *accountJoinRequestResp `json:"request"`
	}
	out := make([]item, len(list))
	for i, j := range list {
		out[i] = item{tenantRefResp{j.Tenant.ID, j.Tenant.Slug, j.Tenant.Name, nil}, j.Domain, j.Join, accountJoinOf(j.Request)}
	}
	can, err := s.auth.OrgCreationFor(c.r.Context(), c.user())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Organizations []item `json:"organizations"`
		// CanCreate: the site lets people make organizations and this person is under their cap.
		CanCreate bool `json:"canCreate"`
	}{out, can})
}

// createOrganisation is POST /api/tenants {"name", "slug"}: the signed-in person
// makes an organization and is its administrator (features.orgCreation). 201
// with the organization; the refusals are CreateOrganisation's.
func (s *server) createOrganisation(c *call) {
	var req struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	t, err := s.auth.CreateOrganisation(c.r.Context(), c.user(), auth.OrgParams{Name: req.Name, Slug: req.Slug}, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusCreated, struct {
		Tenant tenantRefResp `json:"tenant"`
		Role   string        `json:"role"`
	}{tenantRefResp{t.ID, t.Slug, t.Name, nil}, "admin"})
}

// requestJoin is POST /api/join-requests {"tenant": id or slug}: the signed-in
// person asks to join an organisation by a verified address of theirs on one of
// its domains. 201 {"joined": true, "tenant"} when the domain joins at once
// (auto); 202 {"request"} when its administrators decide.
func (s *server) requestJoin(c *call) {
	var req struct {
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	id, ok := s.resolveTenant(strings.TrimSpace(req.Tenant))
	if !ok {
		// An organisation that does not exist is one whose domains take nobody: the same answer.
		id = store.DefaultTenantID
	}
	res, err := s.auth.RequestJoinAs(c.r.Context(), c.user(), id, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if res.Joined {
		writeJSON(c.w, http.StatusCreated, struct {
			Joined bool          `json:"joined"`
			Tenant tenantRefResp `json:"tenant"`
		}{true, tenantRefResp{res.Tenant.ID, res.Tenant.Slug, res.Tenant.Name, nil}})
		return
	}
	writeJSON(c.w, http.StatusAccepted, struct {
		Request *accountJoinRequestResp `json:"request"`
		Tenant  tenantRefResp           `json:"tenant"`
	}{accountJoinOf(res.Request), tenantRefResp{res.Tenant.ID, res.Tenant.Slug, res.Tenant.Name, nil}})
}

// withdrawJoin is DELETE /api/account/join-requests/{id}: the person withdraws
// their own pending request. 204; 404 for one that is not theirs, 409
// join_decided when it is not waiting.
func (s *server) withdrawJoin(c *call) {
	if _, err := s.auth.WithdrawJoinAs(c.r.Context(), c.user(), c.r.PathValue("id"), s.auth.ClientAddr(c.r)); err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// inviteTenant is the organisation an invitation is for, as the check shows it
// to the holder of the link (nil for the personal home).
func (s *server) inviteTenant(inv *store.Invite) *tenantRefResp {
	if inv.TenantID == "" || inv.TenantID == store.DefaultTenantID {
		return nil
	}
	return s.toTenantRef(inv.TenantID)
}
