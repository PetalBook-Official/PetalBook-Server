package api

import (
	"errors"
	"net/http"
	"net/url"
	"petalbook.app/core/client/localapi"
	"strings"

	"petalbook.app/server/internal/apphost"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/oauth"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// oauthPaths are the paths of the authorization server that are not under /api
// and are not a page of the web app. HandlesPath says so to the server that
// hands the rest to the app.
func oauthPath(p string) bool {
	switch p {
	case oauth.PathMetadata, oauth.PathResource, oauth.PathResourceMCP, oauth.PathAuthorize, oauth.PathToken, oauth.PathRevoke, oauth.PathRegister:
		return true
	}
	return apphost.HandlesPath(p)
}

// HandlesPath says whether a request path is the API's: the API itself and the
// endpoints of the authorization server, as opposed to the pages of the web app
// (the consent page, /oauth/consent, among them).
func HandlesPath(p string) bool {
	return localapi.HandlesPath(p) || oauthPath(p) || p == handoffPath
}

// oauthNoCORS are the paths that a page of another site may call, or send the
// browser to: the cross-site rules of the API do not apply to them. They carry
// no cookie and no ambient credential (the authorization request only asks the
// person, who is signed in here, to approve it on a page of this server).
func oauthCrossSite(r *http.Request) bool {
	switch r.URL.Path {
	case oauth.PathMetadata, oauth.PathResource, oauth.PathResourceMCP, oauth.PathToken, oauth.PathRevoke, oauth.PathRegister:
		return true
	case oauth.PathAuthorize:
		return r.Method == http.MethodGet
	}
	// The files the systems of phones read, and where a provider's answer goes back to the app.
	return apphost.HandlesPath(r.URL.Path) && r.Method == http.MethodGet
}

// oauthRefuse answers a refusal of the checks in front of the handlers in the
// OAuth error shape when the request is for /oauth/*, as docs/api.md promises
// there, and reports whether it did.
func oauthRefuse(w http.ResponseWriter, r *http.Request, status int, code, desc string) bool {
	if !strings.HasPrefix(r.URL.Path, "/oauth/") {
		return false
	}
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
	return true
}

// oauthForm: these are the POSTs of the API whose body is a form.
func oauthForm(r *http.Request) bool {
	return r.URL.Path == oauth.PathToken || r.URL.Path == oauth.PathRevoke
}

// mountOAuth registers the endpoints of the authorization server on the mux.
func (s *server) mountOAuth(mux *http.ServeMux) {
	if s.oauth == nil {
		return
	}
	apps := s.opt.Apps.Handler(strings.TrimRight(s.opt.PublicURL, "/"))
	for _, p := range []string{apphost.PathApple, apphost.PathAndroid, apphost.PathCallback, apphost.PathClients} {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
			if hostTenantOf(r.Context()) != "" {
				// The apps belong to the one host they were built for.
				writeError(w, http.StatusNotFound, "not_found", "No such endpoint.")
				return
			}
			if r.URL.Path == apphost.PathCallback+apphost.IOS {
				s.appCodeLost(w, r, apps)
				return
			}
			apps.ServeHTTP(w, r)
		})
	}
	for p, h := range s.oauth.Public() {
		mux.Handle(p, h)
	}
	mcp := s.oauth.Gate(http.HandlerFunc(s.oauthAuthorize))
	mux.HandleFunc("GET "+oauth.PathAuthorize, func(w http.ResponseWriter, r *http.Request) {
		if !s.appAuthorize(w, r) {
			mcp.ServeHTTP(w, r)
		}
	})
	mux.HandleFunc("POST "+oauth.PathAuthorize, s.appAsked)
}

// oauthAuthorize is GET /oauth/authorize. The person must have a session; if
// they have none the sign-in page sends them back here.
func (s *server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// The browser of a person: the session cookie decides, never a token.
	p, err := s.principal(r)
	if err != nil {
		var ae *auth.Error
		if errors.As(err, &ae) {
			back := r.URL.RequestURI()
			http.Redirect(w, r, "/login?return="+url.QueryEscape(back), http.StatusFound)
			return
		}
		s.fail(w, err)
		return
	}
	if p.Restricted {
		// A restricted session (restricted.go) makes no token, and an authorization makes one.
		refuseRestricted(w)
		return
	}
	dest, problem := s.oauth.Begin(r, p.User.ID)
	if problem != nil {
		s.oauth.WriteProblem(w, r, problem)
		return
	}
	http.Redirect(w, r, dest, http.StatusFound)
}

// oauthThere answers 404 unless there is an authorization server. The grants
// can be listed and revoked while an administrator has MCP switched off: they
// are kept, and a person may want one gone.
func (s *server) oauthThere(c *call) bool {
	if s.oauth != nil {
		return true
	}
	writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
	return false
}

// oauthOn answers 404 unless the authorization server is there and switched on.
func (s *server) oauthOn(c *call) bool {
	if s.oauth != nil {
		on, err := s.oauth.On(c.r.Context())
		if err != nil {
			s.fail(c.w, err)
			return false
		}
		if on {
			return true
		}
	}
	writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
	return false
}

// oauthPrincipal is who a request with an OAuth access token acts for: the
// owner of the grant, narrowed to its spaces and access. It is the way /mcp
// takes such a token; the routes of /api refuse it (see handle).
func (s *server) oauthPrincipal(r *http.Request, raw string) (*auth.Principal, error) {
	ip := auth.ClientAddr(r, nil)
	if s.auth != nil {
		ip = s.auth.ClientAddr(r)
	}
	p, err := s.oauth.Authenticate(r.Context(), raw, ip)
	if err != nil {
		return nil, err
	}
	if err := s.gateGrant(r.Context(), p); err != nil {
		return nil, err
	}
	if err := s.narrowToExports(r.Context(), p); err != nil {
		return nil, err
	}
	return p, nil
}

// --- consent -------------------------------------------------------------------

type consentSpace struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Permissions []string `json:"permissions"`
	Personal    bool     `json:"personal"`
	// Tenant is the tenant the space is in: a grant bound to a tenant reaches only its spaces.
	Tenant string `json:"tenant"`
	// CanExport: as for the space itself. One that is false cannot be chosen.
	CanExport bool `json:"canExport"`
	// Access is the most that can be approved for it, and Reason why that is not all.
	Access string `json:"access"`
	Reason string `json:"reason,omitempty"`
}

// consentTenant is one place a grant may be bound to: the personal home or an organisation the person is an
// active member of. Access is the most that can be approved there, Reason why that is not all, and Enabled
// whether anything can.
type consentTenant struct {
	ID      string `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Home    bool   `json:"home"`
	Enabled bool   `json:"enabled"`
	Access  string `json:"access"`
	Reason  string `json:"reason,omitempty"`
	MaxDays *int64 `json:"maxDays"`
}

// consentThere answers the refusals that come before the consent page has
// anything to say: no authorization server, or none that anybody can use.
func (s *server) consentThere(c *call) bool {
	if s.oauth == nil {
		writeError(c.w, http.StatusNotFound, "not_found", "No such endpoint.")
		return false
	}
	on, err := s.oauth.On(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if !on {
		s.refuseMCPOff(c.w)
	}
	return on
}

// consentTenants are the places the person may bind a grant of app to, and what may be approved in each. Every
// one is listed: the page says of one where nothing can be approved why that is.
func (s *server) consentTenants(c *call, app string) ([]consentTenant, bool) {
	ctx := c.r.Context()
	ids, err := s.oauth.BindableTenants(ctx, c.user().ID)
	if err != nil {
		s.fail(c.w, err)
		return nil, false
	}
	out := make([]consentTenant, 0, len(ids))
	for _, id := range ids {
		ref := s.toTenantRef(id)
		if ref == nil {
			continue
		}
		l := level{access: settings.MachineOff, reason: reasonSSO}
		if !s.closed(c, id) {
			if l, err = s.placeLevel(ctx, id, app); err != nil {
				s.fail(c.w, err)
				return nil, false
			}
		}
		t := consentTenant{ID: id, Slug: ref.Slug, Name: ref.Name, Home: id == store.DefaultTenantID, Enabled: l.access != settings.MachineOff, Access: l.access, Reason: l.reason}
		days, err := s.settings.MaxDays(ctx, id, settings.ThirdPartyMaxDays)
		if err != nil {
			s.fail(c.w, err)
			return nil, false
		}
		if days > 0 {
			t.MaxDays = &days
		}
		out = append(out, t)
	}
	return out, true
}

const noSuchRequest = "This authorization request has expired, was decided already or is not yours; start again from the client."

func (s *server) oauthConsentInfo(c *call) {
	if !s.consentThere(c) {
		return
	}
	ctx := c.r.Context()
	u := c.user()
	info, err := s.oauth.Consent(u.ID, c.r.URL.Query().Get("req"))
	if errors.Is(err, oauth.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", noSuchRequest)
		return
	}
	if err != nil {
		s.fail(c.w, err)
		return
	}
	tenants, ok := s.consentTenants(c, info.App)
	if !ok {
		return
	}
	places := map[string]consentTenant{}
	for _, t := range tenants {
		places[t.ID] = t
	}
	l, err := s.spaces.List(ctx, u.ID)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	sp := make([]consentSpace, 0, len(l))
	for _, in := range l {
		t, ok := places[in.TenantID]
		if in.Disabled || !ok || t.Reason == reasonSSO {
			continue // nothing of an organisation is listed without its proof
		}
		may := level{t.Access, t.Reason}
		own, err := s.settings.SpaceAccess(ctx, in.TenantID, in.ID)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		switch own.Effective {
		case settings.MachineOff:
			may = may.cap(own.Effective, reasonThirdPartyOff)
		case settings.MachineRead:
			may = may.cap(own.Effective, reasonThirdPartyRead)
		}
		export := s.canExport(ctx, in)
		if !export {
			may = level{settings.MachineOff, reasonExport}
		}
		sp = append(sp, consentSpace{in.ID, in.Name, in.Perms.Names(), in.Personal, in.TenantID, export, may.access, may.reason})
	}
	// The place the grant is bound to unless the person chooses another: the current one when something can be
	// approved there, else the first organisation where it can, and the personal home only when no organisation can.
	chosen := ""
	for _, t := range tenants {
		switch {
		case !t.Enabled:
		case t.ID == c.tenant():
			chosen = t.ID
		case chosen == "" || (tenantHome(tenants, chosen) && !t.Home):
			if chosen != c.tenant() {
				chosen = t.ID
			}
		}
	}
	type client struct {
		Name string `json:"name"`
		ID   string `json:"id"`
		Host string `json:"host"`
	}
	type user struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	at := chosen
	if at == "" {
		at = c.tenant()
	}
	writeJSON(c.w, http.StatusOK, struct {
		Client       client          `json:"client"`
		App          string          `json:"app"`
		MaxDays      *int64          `json:"maxDays"`
		RedirectHost string          `json:"redirectHost"`
		Punycode     bool            `json:"punycode"`
		Scopes       []string        `json:"scopes"`
		Spaces       []consentSpace  `json:"spaces"`
		Tenant       string          `json:"tenant"`
		Tenants      []consentTenant `json:"tenants"`
		User         user            `json:"user"`
	}{client{info.ClientName, info.ClientID, info.ClientHost}, info.App, places[at].MaxDays, info.RedirectHost, info.Punycode, info.Scopes, sp, chosen, tenants, user{u.ID, u.Name}})
}

// mayConnect refuses to approve a grant of app in a tenant, naming spaces,
// where the settings allow it nothing.
func (s *server) mayConnect(c *call, tenant, app string, ids []string) bool {
	ctx := c.r.Context()
	place, err := s.placeLevel(ctx, tenant, app)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	switch place.reason {
	case reasonThirdPartyOff:
		s.refuseMCPOff(c.w)
		return false
	case reasonApp:
		e := tokens.NotAllowed(app)
		s.failToken(c.w, e)
		return false
	}
	for _, id := range ids {
		own, err := s.settings.SpaceAccess(ctx, tenant, id)
		if err != nil {
			s.fail(c.w, err)
			return false
		}
		if own.Effective == settings.MachineOff {
			writeError(c.w, http.StatusBadRequest, "invalid", "Third-party apps are turned off for the space "+clipID(id)+".")
			return false
		}
	}
	return true
}

func (s *server) oauthConsentDecide(c *call) {
	if !s.consentThere(c) {
		return
	}
	var req struct {
		Req     string   `json:"req"`
		Approve bool     `json:"approve"`
		Spaces  []string `json:"spaces"`
		Access  string   `json:"access"`
		// Tenant is the organisation (id or slug) or the personal home the grant is bound to; absent, the current one.
		Tenant string `json:"tenant"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	u := c.user()
	tenant := c.tenant()
	if asked := strings.TrimSpace(req.Tenant); asked != "" {
		id, ok := s.resolveTenant(asked)
		if !ok || !mayAct(c.p, id) {
			tenantNotFound(c)
			return
		}
		tenant = id
	}
	// A grant bound to an organisation is authorised by the organisation's proof in the session that approves it.
	if req.Approve && !s.enter(c, tenant) {
		return
	}
	d := oauth.Decision{Req: req.Req, Approve: req.Approve, Spaces: req.Spaces, Access: req.Access, Tenant: tenant, Proof: s.proofFor(c, tenant)}
	if req.Approve && req.Access == "write" && !u.SpaceCeiling().Has(perm.Write) {
		writeError(c.w, http.StatusForbidden, "forbidden", viewerCredentialsMsg)
		return
	}
	if req.Approve {
		// Only spaces the person is a member of now may be named.
		l, err := s.spaces.List(c.r.Context(), u.ID)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		member := make(map[string]bool, len(l))
		for _, in := range l {
			member[in.ID] = !in.Disabled && in.TenantID == tenant
		}
		for _, id := range req.Spaces {
			if !member[id] {
				// A request that is gone is 404 whatever else is wrong with the answer.
				if _, err := s.oauth.Consent(u.ID, req.Req); err != nil {
					break
				}
				writeError(c.w, http.StatusBadRequest, "invalid", "You are not a member of the space "+clipID(id)+".")
				return
			}
		}
		if info, err := s.oauth.Consent(u.ID, req.Req); err == nil {
			if !s.mayConnect(c, tenant, info.App, req.Spaces) || s.refuseUnexported(c, l, req.Spaces) {
				return
			}
		}
	}
	// Giving an application access is asked of a fresh session (a refusal needs none).
	// A request that is gone is 404 whatever else is wrong, so it is looked for first.
	if req.Approve {
		if _, err := s.oauth.Consent(u.ID, req.Req); err == nil && !s.requireFresh(c) {
			return
		}
	}
	dest, err := s.oauth.Decide(c.r.Context(), u.ID, d)
	var inv *oauth.Invalid
	switch {
	case errors.Is(err, oauth.ErrNotFound):
		writeError(c.w, http.StatusNotFound, "not_found", noSuchRequest)
	case errors.As(err, &inv):
		writeError(c.w, http.StatusBadRequest, "invalid", inv.Msg)
	case err != nil:
		s.fail(c.w, err)
	default:
		if req.Approve {
			s.auth.NoteAccount(c.r.Context(), u, mail.NoticeGrantApproved, langOf(c, ""))
		}
		writeJSON(c.w, http.StatusOK, struct {
			Redirect string `json:"redirect"`
		}{dest})
	}
}

// --- grants --------------------------------------------------------------------

// tenantHome reports whether id is the personal home among places.
func tenantHome(places []consentTenant, id string) bool {
	for _, p := range places {
		if p.ID == id {
			return p.Home
		}
	}
	return false
}
