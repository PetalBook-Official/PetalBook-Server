package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// The acting scope (docs/design/3-6-c.md, section 5). Every request acts in
// one tenant, decided here and nowhere else: the person's own, or, for an
// administration route, the one the header PetalBook-Scope: tenant:<id>
// names. With the header a site administrator acts exactly as that tenant's
// administrator: their subject is cut to the tenant keys they hold there
// (authz.Subject.NarrowTo), so site keys, personal spaces, other tenants and
// accounts that hold site keys are out of reach and the tenant's features
// bind them. The header only ever narrows. Handlers ask c.tenant(), c.reach(),
// c.adminReach() and c.ownScope(); TestNoHandlerReadsThePersonsTenantDirectly
// keeps them from reading the person's tenant themselves.
//
// The request's capacity (auditlog.Capacity*) goes with it, in the context,
// and every audit row written for it records it.

// ScopeHeader names the tenant an administration request acts in.
const ScopeHeader = localapi.ScopeHeader

// TenantHeader names the organisation a request acts in (3.7): the id or the
// slug of a tenant the person is an active member of, or of the personal home.
// Without it the session's last choice is used (PUT /api/session/tenant), and
// without that the tenant the person acts in by default (authz.Subject.ActingTenant).
const TenantHeader = "X-PetalBook-Tenant"

// ScopeParam is the query parameter that stands for ScopeHeader on an
// administration route's GET.
const ScopeParam = "scope"

// actingScope is the scope of a request.
type actingScope struct {
	// tenant is the tenant the request acts in.
	tenant string
	// own is the person's personal home, the default tenant.
	own string
	// member: the header named a tenant the person is an active member of
	// (not one they entered with a site key).
	member bool
	// narrowed: the header named it, and the subject was cut to it.
	narrowed bool
	// capacity is what the person acts as on this route: site_admin,
	// tenant_admin, or "" for no administration.
	capacity string
	// entered: a site administrator entered the tenant's scope; it is
	// recorded (consoleOpened) once the route lets the request through.
	entered bool
}

// enterScope sets c's acting scope from the person and the header, and
// answers and returns false on a refusal. It reads nothing but the session's
// principal, the header and the cached list of tenants.
//
// A reason to enter a tenant's scope could be asked here later (owner
// question, 3-6-c.md section 11): the header would carry it and this would
// refuse without it; nothing else would change.
func (s *server) enterScope(c *call, rt route) bool {
	if c.p == nil {
		return true
	}
	// The request acts in the current organisation: the one it names
	// (X-PetalBook-Tenant), else the session's last choice, else the tenant the
	// person administers when it is exactly one, else their primary one (the
	// first organisation they are in; their personal home when they are in
	// none). A site administrator then acts in the site's own tenant. A token
	// or a grant acts in the tenant it is bound to.
	cur, ok := s.currentTenant(c)
	if !ok {
		return false
	}
	admin := rt.access.kind == kindKey && administers(rt.access.key)
	if admin && c.p.Grant == nil && c.p.User.IsSiteAdmin() {
		// A site administrator's console is the site's until PetalBook-Scope narrows it (which is audited as
		// entering a scope): the current organisation is not a scope, so a header never stands for it.
		cur = ""
	}
	c.scope = actingScope{tenant: s.defaultScope(c.p), own: store.DefaultTenantID}
	if cur != "" {
		c.scope.tenant = cur
		if admin && c.p.Grant == nil && !c.p.Access.Can(authz.TenantSettingsRead, cur) {
			// The console is for an organisation the person administers: when the current one is not
			// that, it opens the one they do (PetalBook-Scope, below, still wins).
			c.scope.tenant = s.defaultScope(c.p)
		}
	} else if rt.access.kind == kindKey && rt.access.key == authz.TenantSpacesCreate && !c.p.User.IsSiteAdmin() {
		// A new space is made where the person may make one (a viewer of A who
		// is a member of B lands in B): the acting tenant with the requirement
		// the creation itself uses (Store.PrimaryTenant), so the permission,
		// the quota and the space agree.
		c.scope.tenant = c.p.Access.ActingTenant(store.DefaultTenantID, authz.TenantSpacesCreate)
	}
	if c.p.Grant != nil {
		// A token or an OAuth grant acts in the tenant it is bound to.
		c.scope.tenant = boundTenant(c.p)
	}
	if admin {
		c.scope.capacity = auditlog.CapacityTenantAdmin
		for _, k := range rt.access.keys() {
			if capacityFor(c.p.Access, k) == auditlog.CapacitySiteAdmin {
				c.scope.capacity = auditlog.CapacitySiteAdmin
			}
		}
	}
	vals := c.r.Header.Values(ScopeHeader)
	// What a browser fetches by its address (the audit's CSV) cannot carry a
	// header: on an administration route's GET, ?scope= is read as the header
	// is, with the same checks. A write names its scope with the header only;
	// both at once is refused. A person's own routes do not read the name.
	if q, ok := c.r.URL.Query()[ScopeParam]; ok && admin {
		if c.r.Method != http.MethodGet {
			writeError(c.w, http.StatusBadRequest, "invalid", "?"+ScopeParam+"= is for reads only; a write sends "+ScopeHeader+".")
			return false
		}
		vals = append(slices.Clone(vals), q...)
	}
	if len(vals) > 0 {
		if !admin {
			writeError(c.w, http.StatusBadRequest, "invalid", ScopeHeader+" is for administration endpoints only.")
			return false
		}
		id, ok := strings.CutPrefix(vals[0], "tenant:")
		if len(vals) > 1 || !ok || id == "" || strings.TrimSpace(id) != id {
			writeError(c.w, http.StatusBadRequest, "invalid", ScopeHeader+" (or ?"+ScopeParam+"=) is tenant:<id>, once.")
			return false
		}
		// Who may not read the tenant's settings there is told it does not
		// exist, as for an unknown one; the request never falls back to the
		// person's own scope.
		if !c.p.Access.Can(authz.TenantSettingsRead, id) || !s.knownTenant(id) {
			writeError(c.w, http.StatusNotFound, "not_found", "No such tenant.")
			return false
		}
		// A key held in the tenant itself is acted on as its administrator's;
		// one held only across the site (the narrowed subject keeps the
		// tenant keys of the site's) as a site administrator's, and that is
		// recorded as entering the scope, from the keys the route uses.
		if admin {
			c.scope.capacity = auditlog.CapacityTenantAdmin
			for _, k := range rt.access.keys() {
				if capacityIn(c.p.Access, k, id) == auditlog.CapacitySiteAdmin {
					c.scope.capacity = auditlog.CapacitySiteAdmin
				}
			}
		}
		c.scope.member = c.p.Access.Active(id)
		p := *c.p
		p.User, p.Access = narrowTo(p.User, p.Access, id)
		c.p = &p
		c.scope.tenant, c.scope.narrowed, c.scope.entered = id, true, c.scope.capacity == auditlog.CapacitySiteAdmin
	}
	if c.scope.capacity != "" {
		c.r = c.r.WithContext(auditlog.WithCapacity(c.r.Context(), c.scope.capacity))
	}
	if !s.single && !c.scope.narrowed {
		// What acts for the person without a principal of its own (a new space, a new OAuth grant, the GitHub
		// installations) follows the request's organisation.
		c.r = c.r.WithContext(store.WithActingTenant(c.r.Context(), c.scope.tenant))
	}
	return true
}

// currentTenant is the organisation a request names, "" when it names none
// and the session has not chosen one. A tenant the person is not an active
// member of (and that is not the personal home) answers 404 as one that does
// not exist, so a membership is never told. A token or a grant acts in its
// bound tenant: the header may only repeat it, and another is 404. The
// session's fallback, which may have stopped being the person's, is ignored
// then. It answers and returns false on a refusal.
func (s *server) currentTenant(c *call) (string, bool) {
	vals := c.r.Header.Values(TenantHeader)
	if s.single {
		return "", true
	}
	if len(vals) > 1 {
		writeError(c.w, http.StatusBadRequest, "invalid", TenantHeader+" is given once.")
		return "", false
	}
	asked := ""
	if len(vals) == 1 {
		asked = strings.TrimSpace(vals[0])
	}
	if g := c.p.Grant; g != nil {
		if asked != "" {
			if id, ok := s.resolveTenant(asked); !ok || id != boundTenant(c.p) {
				tenantNotFound(c)
				return "", false
			}
		}
		return boundTenant(c.p), true
	}
	if asked != "" {
		id, ok := s.resolveTenant(asked)
		if !ok || !mayAct(c.p, id) {
			tenantNotFound(c)
			return "", false
		}
		return id, true
	}
	// A session for one organisation only acts in it unless the request names
	// another (which its gate refuses).
	if only := auth.ScopedTo(c.p); only != "" {
		return only, true
	}
	// On an organisation's host the app opens in that organisation, unless the request names another.
	if t := hostTenantOf(c.r.Context()); t != "" && mayAct(c.p, t) && s.knownTenant(t) {
		return t, true
	}
	if t := c.p.CurrentTenant; t != "" && mayAct(c.p, t) && s.knownTenant(t) {
		return t, true
	}
	return "", true
}

// resolveTenant is the id of the tenant a request names by id or by slug, from
// memory; ok is false for one that does not exist.
func (s *server) resolveTenant(name string) (string, bool) {
	if _, ok := s.opt.Store.TenantRefOf(name); ok {
		return name, true
	}
	return s.opt.Store.TenantIDBySlug(name)
}

// mayAct reports whether a person may act in a tenant: their personal home, or
// an organisation where they are an active member. It is the one question the
// header, the session's choice and a token's binding are asked.
func mayAct(p *auth.Principal, tenant string) bool {
	return tenant == store.DefaultTenantID || p.Access.Active(tenant)
}

// getSpaceTenant answers GET /api/spaces/{space}/tenant: the organisation a space is in, so that a link to a space
// of another organisation of the same person opens it there. It is a space route: a person who cannot read the
// space is told "No such space" exactly as for one that does not exist, and the person must also be an active
// member of the space's organisation, so the answer is something they already know. A closed organisation answers
// its verification step before this runs, as for any space route.
func (s *server) getSpaceTenant(c *call) {
	if !s.single && !mayAct(c.p, c.sp.Info.TenantID) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such space.")
		return
	}
	s.shared.GetSpaceTenant(s.localCall(c))
}

// putSessionTenant answers PUT /api/session/tenant: the session's current
// organisation, which the switcher sets and which plain links fall back to.
func (s *server) putSessionTenant(c *call) {
	var req struct {
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	name := strings.TrimSpace(req.Tenant)
	if name == "" {
		writeError(c.w, http.StatusBadRequest, "invalid", "Give the tenant: its id or its slug.")
		return
	}
	id, ok := s.resolveTenant(name)
	if !ok || !mayAct(c.p, id) || c.p.SessionID == "" {
		tenantNotFound(c)
		return
	}
	if only := auth.ScopedTo(c.p); only != "" && id != only {
		e := auth.Gate{Code: auth.GateScoped}.Error()
		writeError(c.w, e.Status, e.Code, e.Msg)
		return
	}
	if err := s.auth.SetCurrentTenant(c.r.Context(), c.p.SessionID, id); err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Current string `json:"current"`
	}{id})
}

// defaultScope is the tenant a request acts in when it names none: see
// enterScope.
func (s *server) defaultScope(p *auth.Principal) string {
	if only := auth.ScopedTo(p); only != "" {
		return only // a session for one organisation only acts in nothing else
	}
	return homeScope(p.User, p.Access)
}

// homeScope is that tenant for a person and what they hold.
func homeScope(u store.User, access authz.Subject) string {
	if u.IsSiteAdmin() {
		return store.DefaultTenantID
	}
	return access.ActingTenant(store.DefaultTenantID)
}

// narrowTo is the person as that tenant's administrator: not a site
// administrator, and holding only the tenant keys they hold there. A bulk job
// started in a tenant's scope runs with it too (with the tenant named).
func narrowTo(u store.User, access authz.Subject, tenant string) (store.User, authz.Subject) {
	u.SiteAdmin = false
	return u, access.NarrowTo(tenant)
}

// knownTenant reports whether a tenant exists, from memory (the store keeps
// the tenants' names and states cached). In single-user mode there are none
// but the default one.
func (s *server) knownTenant(id string) bool {
	if _, ok := s.opt.Store.TenantRefOf(id); ok {
		return true
	}
	return id == store.DefaultTenantID && s.single
}

// administers reports whether a key is administration: a site key, or a
// tenant key that the roles without administration do not hold.
func administers(k authz.Key) bool {
	if k.Scope() == authz.ScopeSite {
		return true
	}
	member, _ := authz.RoleSet(authz.RoleMember)
	viewer, _ := authz.RoleSet(authz.RoleViewer)
	return k.Scope() == authz.ScopeTenant && !member.Has(k) && !viewer.Has(k)
}

// capacityFor is the capacity of a holder of k: a site administrator's for a
// key held across the site, a tenant administrator's otherwise.
func capacityFor(access authz.Subject, k authz.Key) string {
	if access.SiteWide(k) {
		return auditlog.CapacitySiteAdmin
	}
	return auditlog.CapacityTenantAdmin
}

// capacityIn is the capacity of a holder of k acting in tenant: a key held in
// the tenant itself is a tenant administrator's, one held only across the site
// a site administrator's.
func capacityIn(access authz.Subject, k authz.Key, tenant string) string {
	if access.Tenant[tenant].Has(k) {
		return auditlog.CapacityTenantAdmin
	}
	return capacityFor(access, k)
}

// scopeResp is one place the console may act: the whole site, or a tenant.
type scopeResp struct {
	// Kind is "site" or "tenant"; ID and Name are the tenant's, empty for the site.
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// Capacity is what the person acts as there: tenant_admin when the tenant's own roles give them everything they
	// hold in it, site_admin when some of it is held only across the site (authz.Subject.TenantCovers).
	Capacity string `json:"capacity"`
	// Permissions are the keys they hold in that scope, as a request in it is held to (a tenant's: its tenant keys).
	Permissions []string `json:"permissions"`
}

// adminScopes answers GET /api/admin/scopes: where the person may act in the
// console, from the subject the session cache holds and the cached tenants'
// names, with no query. The site first, for whoever holds the tenant keys
// across it; then every tenant they administer (hold tenant.settings.read in,
// the key the header needs), by name. It asks for no key of the person's own
// tenant: someone who is a member of theirs and administers another one has
// the console for that. It is a person's own route (it never takes the scope
// header), and answers 403 when the list would be empty: no console.
func (s *server) adminScopes(c *call) {
	out := []scopeResp{}
	acc := c.p.Access
	if acc.SiteWide(authz.TenantSettingsRead) {
		out = append(out, scopeResp{Kind: "site", Capacity: auditlog.CapacitySiteAdmin, Permissions: acc.Site.Names()})
	}
	var tenants []scopeResp
	add := func(id string) {
		ref, ok := s.opt.Store.TenantRefOf(id)
		if !ok {
			return
		}
		capacity := auditlog.CapacityTenantAdmin
		if !acc.TenantCovers(id) {
			capacity = auditlog.CapacitySiteAdmin
		}
		tenants = append(tenants, scopeResp{Kind: "tenant", ID: id, Name: ref.Name, Capacity: capacity, Permissions: acc.TenantKeys(id).Names()})
	}
	for id, set := range acc.Tenant {
		if set.Has(authz.TenantSettingsRead) {
			add(id)
		}
	}
	// The default organisation, the server's own, is a place of its own beside the whole site: whoever holds the
	// tenant keys across the site administers it (the header accepts its id for them), so it is listed for them too.
	if !s.single && acc.SiteWide(authz.TenantSettingsRead) && !acc.Tenant[store.DefaultTenantID].Has(authz.TenantSettingsRead) {
		add(store.DefaultTenantID)
	}
	slices.SortFunc(tenants, func(a, b scopeResp) int {
		// The default organisation first, as the list of tenants has it; then by name.
		if ad, bd := a.ID == store.DefaultTenantID, b.ID == store.DefaultTenantID; ad != bd {
			if ad {
				return -1
			}
			return 1
		}
		if n := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	out = append(out, tenants...)
	if len(out) == 0 {
		writeError(c.w, http.StatusForbidden, "forbidden", "Only an administrator may do that.")
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"scopes": out})
}

// maxConsoleAudit bounds the console-open throttle's table.
const maxConsoleAudit = 10000

// consoleOpened records that a site administrator entered a tenant's scope,
// for a request the route's key and feature let through (a refused one opened
// nothing): at most one row an hour for each session and tenant, in a bounded
// table of its own (the views' audit table is cleared at its cap, which would
// reset this one too). It opens no content, so it asks for no reason.
func (s *server) consoleOpened(c *call) {
	if !c.scope.entered {
		return
	}
	tenant := c.scope.tenant
	who := c.p.SessionID
	if who == "" {
		who = c.p.User.ID
	}
	if !s.consoles.first(who+"\x00"+tenant, s.now()) {
		return
	}
	// The tenant's name is read from memory (knownTenant read it for the same request), as the slug is.
	detail := map[string]any{"tenant": tenant}
	if ref, ok := s.opt.Store.TenantRefOf(tenant); ok {
		detail["slug"], detail["name"] = ref.Slug, ref.Name
	}
	s.audit(c, auth.AuditEvent{Kind: "tenant_console_opened", Actor: c.p.User.ID, Tenant: tenant, Capacity: c.scope.capacity,
		Detail: detail})
}

// tenant is the tenant the request acts in.
func (c *call) tenant() string { return c.scope.tenant }

// homeIsFull reports that the request acts in the personal home for a person who has one only for their personal
// space: one of organisations (the home admits to its shared spaces only people of none, and the server's
// administrators), so a new space is not made there.
func (c *call) homeIsFull() bool {
	return c.tenant() == store.DefaultTenantID && !c.user().IsSiteAdmin() && inOrganisations(c.p.Access)
}

// inOtherTenant reports whether the request acts, narrowed, in another tenant
// than the person's own: what only a site key allows (becoming a member
// across tenants) is not done there, but in the site's scope.
func (c *call) inOtherTenant() bool { return c.scope.narrowed && !c.scope.member }

// tenant is the tenant an MCP call acts in: its owner's (MCP has no scope).
func (c *mcpCall) tenant() string { return boundTenant(c.p) }

// boundTenant is the tenant a bearer credential (an API token, an OAuth grant)
// is bound to: what its requests act in. A person's own request (a session)
// acts in the scope's (c.tenant()), never this. The sign-in of an app is bound to none,
// unless it was made for one organisation only.
func boundTenant(p *auth.Principal) string {
	if p != nil && p.Grant != nil {
		if only := auth.ScopedTo(p); only != "" {
			return only
		}
	}
	if p != nil && p.Grant != nil && p.Grant.Tenant != "" {
		return p.Grant.Tenant
	}
	return store.DefaultTenantID
}

// reach is what an administrator's request reaches of people and of things
// that hang under them: every tenant for a site administrator in the site's
// scope, else the acting tenant.
func (c *call) reach() store.Scope { return store.ScopeIn(c.user(), c.tenant()) }

// adminReach is reach for spaces: in a tenant, personal spaces are left out
// (store.AdminScopeOf).
func (c *call) adminReach() store.Scope { return store.AdminScopeIn(c.user(), c.tenant()) }

// can reports whether the caller holds k in the acting tenant (a site key:
// across the site). A handler asks this for what it does beyond the key of
// its route; in single-user mode the one user holds every key.
func (c *call) can(k authz.Key) bool {
	return c.p != nil && c.p.Access.Can(k, c.tenant())
}

// siteWide reports whether the caller holds k across the site: a tenant key
// in every tenant, which is what reaches beyond their own (what a site
// administrator holds, and never one in a tenant's scope).
func (c *call) siteWide(k authz.Key) bool {
	return c.p != nil && c.p.Access.SiteWide(k)
}

// siteAdminView reports whether the request acts as a site administrator (the audit's
// capacity site_admin): also when one looks at a single tenant in the console, never for a
// tenant's administrator. What only the site's capacity may see (an export's progress) asks this.
func (c *call) siteAdminView() bool { return c.scope.capacity == auditlog.CapacitySiteAdmin }

// ownScope is the acting tenant: what a person sees of anything that is not
// an administrator's view (their groups, their tokens).
func (c *call) ownScope() store.Scope { return store.InTenant(c.tenant()) }

// adminScope is what an administrator's request covers: every tenant for a
// site administrator, the acting one otherwise, narrowed by ?tenant={id}.
// Another tenant than that is answered as an id that does not exist, for a
// tenant administrator, and so is a tenant that does not exist. It answers
// and returns false on such a refusal.
func (s *server) adminScope(c *call) (store.Scope, bool) {
	sc := c.adminReach()
	id := c.r.URL.Query().Get("tenant")
	if id == "" {
		return sc, true
	}
	if !sc.All() && id != sc.Tenant() {
		writeError(c.w, http.StatusNotFound, "not_found", "No such tenant.")
		return sc, false
	}
	if sc.All() && !s.tenantExists(c, id) {
		return sc, false
	}
	return sc.Narrow(id), true
}

func (s *server) tenantExists(c *call, id string) bool {
	_, err := store.GetTenant(c.r.Context(), s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such tenant.")
		return false
	}
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	return true
}

// createIn is the tenant something an administrator makes belongs to:
// the one ?tenant= names, else the acting one.
func (s *server) createIn(c *call) (string, bool) {
	sc, ok := s.adminScope(c)
	if !ok {
		return "", false
	}
	if sc.All() {
		return c.tenant(), true
	}
	return sc.Tenant(), true
}
