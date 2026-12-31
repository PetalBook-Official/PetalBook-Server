package authz

import (
	"context"
	"sync"
	"time"

	"petalbook.app/server/internal/perm"
)

// Subject is what a person holds outside the content of spaces: the keys they
// hold across the site, and the keys they hold in each tenant. A tenant key in
// Site is held in every tenant. It is built when the session cache loads the
// person, and is never changed after: requests share it.
//
// It is made from the account's site-administrator flag and its memberships
// (SubjectOf): each active membership fills Tenant with the keys of its role,
// so a person holds a role per organization. Members keeps the memberships
// themselves (all of them, suspended too), for the checks that ask whether the
// person stands in a tenant at all (Active).
type Subject struct {
	Site    Set
	Tenant  map[string]Set
	Members map[string]Member
}

// The states of a membership.
const (
	MemberActive    = "active"
	MemberSuspended = "suspended"
)

// Member is one person's standing in one organization: what the session cache
// keeps of a membership.
type Member struct {
	Role      string
	State     string
	Emergency bool
	// Joined is when the membership began (zero where it was not read).
	Joined time.Time
}

// Administers reports whether this is an active membership with the built-in
// administrator role. It says who somebody is, for what is addressed to
// administrators; what a caller may do is asked with Can.
func (m Member) Administers() bool { return m.State == MemberActive && m.Role == "admin" }

// Membership is a membership as SubjectOf takes it: the tenant, and the
// person's role and standing there.
type Membership struct {
	Tenant    string
	Role      string
	State     string
	Emergency bool
	Joined    time.Time
}

// Active reports whether the subject stands in tenant: it has an active
// membership there (or acts narrowed to it, NarrowTo). A site key held across
// the site needs none; that is the caller's to ask (SiteWide).
func (s Subject) Active(tenant string) bool {
	m, ok := s.Members[tenant]
	return ok && m.State == MemberActive
}

// ActingTenant is the tenant a person acts in when nothing says which, until
// the session names its current organisation: the one place the default is
// decided, for the session's default tenant, a new space, a new OAuth grant,
// the GitHub installations and MCP alike. A site administrator acts in home
// (the personal home). Otherwise it is among the organisations where the
// person has an ACTIVE membership (never a suspended one) and, when need names
// keys, holds all of them there (a new space needs TenantSpacesCreate: a
// viewer's organisation is not one to create in): the one they administer
// (TenantSettingsRead) when exactly one candidate is, else the first by tenant
// id, and home when there is none.
func (s Subject) ActingTenant(home string, need ...Key) string {
	if !s.Site.Empty() {
		return home
	}
	first, admin, admins := "", "", 0
	for t, m := range s.Members {
		if t == home || m.State != MemberActive {
			continue
		}
		held := s.Tenant[t]
		ok := true
		for _, k := range need {
			ok = ok && held.Has(k)
		}
		if !ok {
			continue
		}
		if first == "" || t < first {
			first = t
		}
		if held.Has(TenantSettingsRead) {
			admin, admins = t, admins+1
		}
	}
	switch {
	case admins == 1:
		return admin
	case first != "":
		return first
	}
	return home
}

// Can reports whether the subject holds k in tenant (tenant is ignored for a
// site key). Space keys are never held here: a space's permissions are its
// members' (internal/perm).
func (s Subject) Can(k Key, tenant string) bool {
	switch k.Scope() {
	case ScopeSite:
		return s.Site.Has(k)
	case ScopeTenant:
		return s.Site.Has(k) || s.Tenant[tenant].Has(k)
	}
	return false
}

// SiteWide reports whether the subject holds k across the site, which is not
// bound by any tenant's features.
func (s Subject) SiteWide(k Key) bool { return s.Site.Has(k) }

// In is every key the subject holds that applies in tenant: its site keys,
// and its tenant keys there.
func (s Subject) In(tenant string) Set { return s.Site.Union(s.Tenant[tenant]) }

// NarrowTo is the subject cut to the tenant keys it holds in tenant, held
// there only: what it may do acting as that tenant's administrator. Site keys
// are set aside, and no key is held across the site, so the tenant's features
// bind it (Decide). It never holds more than s. s is not changed.
// It costs one intersection of bit sets: the tenant keys are built once.
//
// The standing is the subject's own: a person narrowed to a tenant where they
// have a membership keeps that membership (with its state), and holds keys
// there only while it is active. A person with none holds keys there only when
// the site gives them (an administrator of the server entering the tenant), and
// then stands in it as its administrator; nothing else makes a standing up.
func (s Subject) NarrowTo(tenant string) Subject {
	buildRoles()
	m, has := s.Members[tenant]
	siteKeys := s.Site.Intersect(tenantAdminSet)
	switch {
	case has && m.State == MemberActive:
	case !siteKeys.Empty():
		m, has = Member{Role: "admin", State: MemberActive}, true
	}
	out := Subject{Tenant: map[string]Set{tenant: {}}}
	if has {
		out.Members = map[string]Member{tenant: m}
		if m.State == MemberActive {
			out.Tenant[tenant] = s.In(tenant).Intersect(tenantAdminSet)
		}
	}
	return out
}

// TenantKeys are the keys the subject holds acting in tenant (what NarrowTo keeps): the tenant keys of its site keys
// and of its roles there.
func (s Subject) TenantKeys(tenant string) Set {
	buildRoles()
	return s.In(tenant).Intersect(tenantAdminSet)
}

// TenantCovers reports whether the tenant's own roles give the subject everything it holds acting in tenant: false
// when some of it is held only across the site, which makes its acts there a site administrator's.
func (s Subject) TenantCovers(tenant string) bool {
	buildRoles()
	return s.Tenant[tenant].Intersect(tenantAdminSet) == s.TenantKeys(tenant)
}

// AsMember is the subject without anything it administers: in each organization it stands
// in, and in home, what it holds there of a member's keys, and nothing across the site. Its
// memberships stay. s is not changed.
func (s Subject) AsMember(home string) Subject {
	buildRoles()
	out := Subject{Tenant: map[string]Set{home: s.In(home).Intersect(memberSet)}, Members: s.Members}
	for t, m := range s.Members {
		if m.State == MemberActive {
			out.Tenant[t] = s.In(t).Intersect(memberSet)
		}
	}
	return out
}

// Covers reports whether the subject holds every key of keys in tenant (a site key counts in every tenant). It is the
// one rule of "nobody gives more than they hold" (docs/design/custom-roles.md, 2.4): an act that leaves someone with
// more keys in an organisation, or that changes someone who holds more than the caller does, asks it. It is two
// ANDs on memory the session cache already holds.
func (s Subject) Covers(tenant string, keys Set) bool {
	return keys.Intersect(s.In(tenant)) == keys
}

// CoversRole reports whether the subject covers the keys of an account role (admin, member or viewer, as a membership
// names it) in tenant. A name that is no role holds nothing, so is covered.
func (s Subject) CoversRole(tenant, role string) bool {
	return s.Covers(tenant, AccountRoleKeys(role))
}

// AccountRoleKeys are the tenant keys a membership's built-in role holds: the administrator's is every tenant key.
func AccountRoleKeys(role string) Set {
	if role == "admin" {
		role = RoleTenantAdmin
	}
	set, _ := RoleSet(role)
	return set
}

// BeyondMember reports whether the subject holds, in tenant, any key that the member role does not: the people the
// organisation holds to the rules it sets for its administrators (docs/design/custom-roles.md, 2.5). It is computed
// from the subject as the session cache holds it.
func (s Subject) BeyondMember(tenant string) bool {
	buildRoles()
	held := s.Tenant[tenant]
	return !Set{held[0] &^ memberSet[0], held[1] &^ memberSet[1]}.Empty()
}

// Grant is a custom role a person holds, directly or through a group, as the
// subject is built from it: the role's scope and keys, and where it is held
// (Tenant "" is across the site).
type Grant struct {
	Scope  Scope
	Keys   Set
	Tenant string
}

// WithGrants is the subject with the keys of custom roles added. s is not
// changed (a subject is shared once built). The guardrails of the scopes hold
// whatever a stored role lists:
//   - a site role held across the site adds its site and tenant keys to Site;
//     held in one tenant, only its tenant keys, there;
//   - a tenant role adds only tenant keys, in the tenant it is held in (one
//     held nowhere adds nothing): a role of a tenant never reaches the site;
//   - a space role is the space level's (reserved) and adds nothing here, and
//     no space key is ever held outside a space;
//   - a key only the built-in roles hold (BuiltInOnly) is never added.
func (s Subject) WithGrants(gs []Grant) Subject {
	if len(gs) == 0 {
		return s
	}
	grantable := GrantableKeys()
	tenantKeys := OfScope(ScopeTenant).Intersect(grantable)
	out := Subject{Site: s.Site, Tenant: make(map[string]Set, len(s.Tenant)+len(gs)), Members: s.Members}
	for t, set := range s.Tenant {
		out.Tenant[t] = set
	}
	for _, g := range gs {
		switch {
		case g.Scope == ScopeSite && g.Tenant == "":
			out.Site = out.Site.Union(g.Keys.Intersect(OfScope(ScopeSite).Intersect(grantable).Union(tenantKeys)))
		case (g.Scope == ScopeSite || g.Scope == ScopeTenant) && g.Tenant != "":
			// A role is held in a tenant by someone who stands in it: a
			// suspended or removed member holds nothing there.
			if !s.Active(g.Tenant) {
				continue
			}
			out.Tenant[g.Tenant] = out.Tenant[g.Tenant].Union(g.Keys.Intersect(tenantKeys))
		}
	}
	return out
}

// The built-in roles. They are code, not rows: custom roles (a later part of
// 3.6) are stored, and these stay as they are.
const (
	// RoleSiteAdmin: every site key, and every tenant key in every tenant.
	RoleSiteAdmin = "siteAdmin"
	// RoleTenantAdmin: every tenant key in their tenant.
	RoleTenantAdmin = "tenantAdmin"
	// RoleMember and RoleViewer: a few tenant keys.
	RoleMember = "member"
	RoleViewer = "viewer"
)

var (
	rolesOnce                    sync.Once
	siteAdminSet, tenantAdminSet Set
	memberSet, viewerSet         Set
)

// memberKeys and viewerKeys are what the two roles without administration hold.
var (
	memberKeys = []*Key{&TenantSpacesCreate}
	viewerKeys = []*Key{}
)

func buildRoles() {
	rolesOnce.Do(func() {
		mu.Lock()
		frozen = true
		mu.Unlock()
		tenantAdminSet = OfScope(ScopeTenant)
		siteAdminSet = OfScope(ScopeSite).Union(tenantAdminSet)
		for _, k := range memberKeys {
			memberSet = memberSet.With(*k)
		}
		for _, k := range viewerKeys {
			viewerSet = viewerSet.With(*k)
		}
	})
}

// RoleSet is what a built-in role holds, and false for a name that is none.
func RoleSet(role string) (Set, bool) {
	buildRoles()
	switch role {
	case RoleSiteAdmin:
		return siteAdminSet, true
	case RoleTenantAdmin:
		return tenantAdminSet, true
	case RoleMember:
		return memberSet, true
	case RoleViewer:
		return viewerSet, true
	}
	return Set{}, false
}

// SubjectOf is the subject of a person from whether they administer the whole
// server and the memberships they hold. An administrator of the server holds
// the site keys, which include every tenant key in every tenant, so their
// memberships add nothing to what they hold (they stay in Members). For anyone
// else each active membership holds the keys of its role in its tenant, and a
// suspended one holds nothing; a role this build does not know holds nothing.
// A person with no membership holds nothing outside spaces.
func SubjectOf(siteAdmin bool, ms []Membership) Subject {
	buildRoles()
	var sub Subject
	if siteAdmin {
		sub.Site = siteAdminSet
	}
	if len(ms) == 0 {
		return sub
	}
	sub.Members = make(map[string]Member, len(ms))
	for _, m := range ms {
		sub.Members[m.Tenant] = Member{Role: m.Role, State: m.State, Emergency: m.Emergency, Joined: m.Joined}
		if siteAdmin || m.State != MemberActive {
			continue
		}
		role := m.Role
		if role == "admin" { // a membership's administrator is the built-in tenant administrator
			role = RoleTenantAdmin
		}
		if set, ok := RoleSet(role); ok {
			if sub.Tenant == nil {
				sub.Tenant = make(map[string]Set, len(ms))
			}
			sub.Tenant[m.Tenant] = set
		}
	}
	return sub
}

// SpaceCeiling is the most of a space's permissions an account of this role
// holds in the spaces of its organisation, whatever its members' roles, its
// groups' roles or a share give it: every permission, except for a viewer,
// who holds read. It caps what the person is given (a share as editor is kept
// and counts as read) and is applied once, where the session's space list is
// built, so a request pays nothing for it. A person's own personal space is
// not an organisation's and is outside it (internal/spaces). Custom roles
// (3.7) add their own ceilings here.
func SpaceCeiling(role string) perm.Set {
	if role == RoleViewer {
		return perm.Of(perm.Read)
	}
	return perm.All
}

// Features says whether a feature (a boolean setting, features.*) is on for a
// tenant. It is read from the cached settings (one map read); nil means every
// feature is on.
type Features interface {
	On(ctx context.Context, tenant, feature string) bool
}

// Decision is the outcome of Decide.
type Decision uint8

const (
	// Allowed: the subject may.
	Allowed Decision = iota
	// FeatureOff: the key needs a feature the tenant does not have.
	FeatureOff
	// Denied: the subject does not hold the key there.
	Denied
)

// Decide is the check of a key in a tenant, in its order: first the tenant's
// feature (a holder of the key across the site is not bound by it), then
// the key. The caller adds what comes after (the per-organization check of 3.7).
func Decide(ctx context.Context, s Subject, k Key, tenant string, feats Features) Decision {
	if c := k.Feature(); c != "" && feats != nil && !s.SiteWide(k) && !feats.On(ctx, tenant, c) {
		return FeatureOff
	}
	if !s.Can(k, tenant) {
		return Denied
	}
	return Allowed
}
