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
	// Current is the tenant the request acts in, and the one Permissions are held in: the one it names
	// (X-PetalBook-Tenant), else the session's last choice (PUT /api/session/tenant), else the organisation they
	// administer when exactly one, else the first they are in, else the personal home. A token's is its own.
	Current string `json:"current"`
	// ReadOnly: the account's role caps it to reading the spaces of its
	// organisation (a viewer); a client offers it no write token or grant.
	// Absent otherwise.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Scoped is the one organisation a session made by its single sign-on by the domain rule is for (3.7): the
	// session lists it alone and shows no address of the account. Absent for a session of the account's own way in.
	Scoped string `json:"scoped,omitempty"`
	// StorageDue is present while a space of the person's own has a last day by which it must be in a repository of
	// theirs. GET /api/session alone says it: no sign-in answer does.
	StorageDue *storageDueResp `json:"storageDue,omitempty"`
}

// storageDueResp is what the rule requires: "any" or a provider's id.
type storageDueResp struct {
	Required string `json:"required"`
}

// scopedTo narrows the session's user to the one organisation a scoped session is for: nothing of the account
// beyond it (its other memberships, its address).
func (u *sessionUser) scopedTo(only string) {
	u.Scoped = only
	u.Email, u.EmailVerified = "", false
	keep := u.Tenants[:0]
	for _, t := range u.Tenants {
		if t.ID == only {
			keep = append(keep, t)
		}
	}
	u.Tenants = keep
}

// inOrganisations reports whether the person has a membership of an organisation (of any state).
func inOrganisations(access authz.Subject) bool {
	for id := range access.Members {
		if id != store.DefaultTenantID {
			return true
		}
	}
	return false
}

// userTenantResp is one membership as the session shows it.
type userTenantResp struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Role  string `json:"role"`
	State string `json:"state"`
	// Logo is the organisation's logo, absent when it has none.
	Logo *logoResp `json:"logo,omitempty"`
	// Verify is what the organisation asks of this session before it is entered (3.7): absent when the session
	// may act there, and for a suspended membership (which reaches nothing).
	Verify *verifyResp `json:"verify,omitempty"`
	// Host is the host the organisation is served at (5.14), absent when it has
	// none: a context switch to it goes there (POST /api/session/handoff).
	Host string `json:"host,omitempty"`
}

// sessionHostResp is GET /api/session's "host": present only on an
// organisation's host.
type sessionHostResp struct {
	Tenant string `json:"tenant"`
	Slug   string `json:"slug"`
	Name   string `json:"name"`
	// App is the app's host (the personal home's, and where an organisation
	// without a host of its own is).
	App string `json:"app"`
}

// newSessionUser is the session's user: the account, the keys they hold where they act and their memberships. A
// viewer where they act (their role in the organisation, or at home) is read only.
//
// gate says what each organisation asks of the session (nil: nothing is said, as for a token).
func (s *server) newSessionUser(u store.User, access authz.Subject, current string, perms []string, gate func(tenant string) auth.Gate) sessionUser {
	tenants := []userTenantResp{}
	for id, m := range access.Members {
		if id == store.DefaultTenantID {
			continue
		}
		if ref := s.toTenantRef(id); ref != nil {
			e := userTenantResp{ID: ref.ID, Slug: ref.Slug, Name: ref.Name, Role: m.Role, State: m.State, Logo: ref.Logo}
			if s.hosts != nil {
				e.Host = s.hosts.HostOf(id)
			}
			if gate != nil {
				e.Verify = toVerify(gate(id))
			}
			tenants = append(tenants, e)
		}
	}
	slices.SortFunc(tenants, func(a, b userTenantResp) int {
		return strings.Compare(strings.ToLower(a.Name)+a.ID, strings.ToLower(b.Name)+b.ID)
	})
	role := u.Role
	if current != store.DefaultTenantID {
		role = access.Members[current].Role
	}
	return sessionUser{userResp: s.toUser(u), Permissions: perms, Tenants: tenants, Current: current,
		ReadOnly: role == authz.RoleViewer || !u.SpaceCeiling().Has(perm.Write)}
}

// signInAnswer is what a JSON sign-in answers: the shape of GET /api/session's
// user and hold.
type signInAnswer struct {
	User sessionUser `json:"user"`
	Hold *string     `json:"hold"`
	// Restricted is present (true) for the sign-in of an account a site administrator disabled, which gets a
	// restricted session (restricted.go); absent for every other.
	Restricted bool `json:"restricted,omitempty"`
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
	here := homeScope(u, access)
	// What each organisation asks of the session just started, as GET /api/session will say it.
	var gate func(string) auth.Gate
	if c.started != "" {
		if p, err := s.auth.Started(c.r.Context(), c.started); err == nil {
			u.Lang = p.User.Lang // the first sign-in may have just filled it
			gate = func(tenant string) auth.Gate { return s.auth.GateOf(c.r.Context(), p, tenant) }
		}
	}
	su := s.newSessionUser(u, access, here, access.In(here).Names(), gate)
	if t := hostTenantOf(c.r.Context()); t != "" {
		// A session made on an organisation's host is for that organisation only.
		su.scopedTo(t)
		if access.Active(t) {
			su.Current = t
		}
	}
	return su, holdName(held, by), true
}
