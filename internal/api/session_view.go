package api

import (
	"slices"
	"strings"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/store"
)

// sessionUser is the user of GET /api/session and of every sign-in answer: the
// account, and the permission keys it holds in its own tenant.
type sessionUser struct {
	userResp
	Permissions []string `json:"permissions"`
	// Tenants are the organisations the person is in (3.7): their memberships, a suspended one with its state. The
	// account itself has none of its own: its home, "tenant", is always the default tenant.
	Tenants []userTenantResp `json:"tenants"`
	// Current is the tenant a request acts in when it names none, and the one Permissions are held in: the organisation
	// they administer when exactly one, else the first they are in, else the personal home (3.7 PR 5 lets the session
	// choose).
	Current string `json:"current"`
	// ReadOnly: the account's role caps it to reading the spaces of its
	// organisation (a viewer); a client offers it no write token or grant.
	// Absent otherwise.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// userTenantResp is one membership as the session shows it.
type userTenantResp struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	State string `json:"state"`
}

// newSessionUser is the session's user: the account, the keys they hold where they act and their memberships. A
// viewer where they act (their role in the organisation, or at home) is read only.
func (s *server) newSessionUser(u store.User, access authz.Subject, perms []string) sessionUser {
	tenants := []userTenantResp{}
	for id, m := range access.Members {
		if id == store.DefaultTenantID {
			continue
		}
		if ref := s.toTenantRef(id); ref != nil {
			tenants = append(tenants, userTenantResp{ref.ID, ref.Slug, ref.Name, m.Role, m.State})
		}
	}
	slices.SortFunc(tenants, func(a, b userTenantResp) int {
		return strings.Compare(strings.ToLower(a.Name)+a.ID, strings.ToLower(b.Name)+b.ID)
	})
	role := u.Role
	if here := homeScope(u, access); here != store.DefaultTenantID {
		role = access.Members[here].Role
	}
	return sessionUser{userResp: s.toUser(u), Permissions: perms, Tenants: tenants, Current: homeScope(u, access),
		ReadOnly: role == authz.RoleViewer || !u.SpaceCeiling().Has(perm.Write)}
}

// signInAnswer is what a JSON sign-in answers: the shape of GET /api/session's
// user and hold.
type signInAnswer struct {
	User sessionUser `json:"user"`
	Hold *string     `json:"hold"`
}

// holdName is a session's hold as the API says it: null, "passkey" (the person
// must register one) or "password" (they must choose a new one).
func holdName(held bool, by string) *string {
	if !held {
		return nil
	}
	h := "passkey"
	if by == auth.HoldPassword {
		h = "password"
	}
	return &h
}

// signedIn is the answer's user and hold of a sign-in: the same as
// GET /api/session gives the new session. The keys are the person's in their
// home tenant (the session's current tenant, to which the acting scope does
// not apply). They come from the cache entry the next request reads, so a
// sign-in adds no query. It answers the error itself and reports false.
func (s *server) signedIn(c *call, u store.User, held bool, by string) (sessionUser, *string, bool) {
	_, access, err := s.auth.CachedAccess(c.r.Context(), u.ID)
	if err != nil {
		s.fail(c.w, err)
		return sessionUser{}, nil, false
	}
	return s.newSessionUser(u, access, access.In(homeScope(u, access)).Names()), holdName(held, by), true
}
