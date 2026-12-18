package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"petalbook.app/core/engine/locale"
	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// The welcome pages (Core's docs/api.md, "Welcome pages"): which space may be named as the template, what the
// console reads of it, and the one rule that says which template a person is given. The copy itself is the
// spaces package's job (internal/spaces/welcome.go).

func init() { routeTable = append(routeTable, welcomeRoutes...) }

var welcomeRoutes = []route{
	{"GET", "/api/admin/welcome", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminWelcome},
	{"GET", "/api/admin/tenants/{tenant}/welcome", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminTenantWelcome},
	{"POST", "/api/admin/welcome/builtin", needs(authz.SiteSettingsManage).always(), true, false, false, (*server).adminWelcomeBuiltin},
}

// welcomeTemplateFor is THE RULE of which space is a person's welcome template, and the one place to change it
// (it is the owner's proposal, awaiting his final yes). The value of welcome.space in effect for the organisation
// the account was made in: the site's lock if there is one, else the organisation's own value, falling back to
// the site's; for an account of no organisation, or one that is no longer an active member of the organisation it
// was made in, the site's. "" is none. Whether it is time to give it (once, at the first sign-in) is the job's and
// the person's welcome_given, not this function's.
//
// The value is checked again here against the scope it is used for, whatever wrote it: a space of the site's scope,
// or of the organisation; another organisation's is spaces.ErrWelcomeNotAllowed (nothing is given).
func (s *server) welcomeTemplateFor(ctx context.Context, userID string, w store.Welcome) (string, error) {
	tenant := w.Tenant
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	if tenant != "" {
		in, err := store.ActiveMember(ctx, s.opt.Store.Q(), tenant, userID)
		if err != nil {
			return "", err
		}
		if !in {
			tenant = ""
		}
	}
	e, err := s.settings.Get(ctx, tenant, settings.WelcomeSpace)
	if err != nil {
		return "", err
	}
	id, _ := e.Value.(string)
	if id == "" {
		return "", nil
	}
	b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return id, nil // missing: the job says so
	case err != nil:
		return "", err
	case !welcomeSpaceFits(b, tenant):
		return "", spaces.ErrWelcomeNotAllowed
	}
	return id, nil
}

// welcomeSpaceFits says whether a space may be the template of a scope: tenant is the organisation whose layer
// names it, "" for the site's own. The site takes a space of its own scope (the default tenant) only; an
// organisation that, or one of its own.
func welcomeSpaceFits(b store.SpaceBrief, tenant string) bool {
	if tenant == store.DefaultTenantID {
		tenant = ""
	}
	return b.TenantID == store.DefaultTenantID || tenant != "" && b.TenantID == tenant
}

func unknownWelcomeSpace() error {
	return &settings.Error{Code: "welcome_space_unknown", Msg: "There is no such space to use for the welcome pages."}
}

// bindWelcome checks a value of welcome.space for every layer and every writer: the space exists, is not a personal
// one, belongs where the layer may name (welcomeSpaceFits: the site's layer a space of the site's scope; an
// organisation's that or its own), and fits the caps. What only the request knows (the writer reads the space, an
// organisation's own administrator names only their organisation's) is beforeWelcome's.
func (s *server) bindWelcome() {
	s.settings.Bind(settings.WelcomeSpace, settings.SiteBinding{
		Check: func(ctx context.Context, tenant string, v any) (any, error) {
			id, _ := v.(string)
			if id == "" {
				return "", nil
			}
			if !page.ValidID(id) {
				return nil, unknownWelcomeSpace()
			}
			b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
			if errors.Is(err, store.ErrNotFound) || err == nil && (b.Personal || !welcomeSpaceFits(b, tenant)) {
				return nil, unknownWelcomeSpace()
			}
			if err != nil {
				return nil, err
			}
			if s.spaces == nil {
				return id, nil
			}
			size, err := s.spaces.MeasureWelcome(ctx, id)
			switch {
			case errors.Is(err, spaces.ErrNotFound), errors.Is(err, spaces.ErrDisabled):
				return nil, unknownWelcomeSpace()
			case err != nil:
				return nil, err
			case size.TooLarge:
				return nil, &settings.Error{Code: "welcome_too_large", Msg: fmt.Sprintf("That space has %d pages and %d bytes of attachments; each language folder of a template holds at most %d pages and %d bytes of attachments, and so does the whole template when it has no language folders.",
					size.Pages, size.Bytes, spaces.WelcomeMaxPages, spaces.WelcomeMaxBytes)}
			}
			return id, nil
		},
	})
}

// beforeWelcome refuses what only the request can judge, for every space the change names (its value, a siteLock's
// value, a site rule's value):
//   - the writer reads the space themselves, through their own access to it (a member, directly or by a group, with a
//     role that reads): its pages go to every new person, so a key of the console (tenant.settings.write, which a
//     custom role may hold, or the audited tenant.data.view) is not enough. Every writer, the site's included;
//   - an organisation's own administrator names a space of their own organisation only.
//
// Every refusal is the one answer, so that nothing tells a space one may not read from one that is not there.
func (s *server) beforeWelcome(c *call, tenant string, siteWide bool, key string, ch settings.Change) error {
	if key != settings.WelcomeSpace {
		return nil
	}
	var ids []string
	if ch.HasValue {
		if id, _ := ch.Value.(string); id != "" {
			ids = append(ids, id)
		}
	}
	if ch.HasSiteRule && ch.SiteRule != nil {
		if id, _ := ch.SiteRule.Value.(string); id != "" {
			ids = append(ids, id)
		}
	}
	ctx := c.r.Context()
	for _, id := range ids {
		if !page.ValidID(id) {
			return unknownWelcomeSpace()
		}
		b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (b.Personal || !siteWide && b.TenantID != tenant) {
			return unknownWelcomeSpace()
		}
		if err != nil {
			return err
		}
		if s.spaces == nil {
			continue
		}
		reads, err := s.spaces.CanRead(ctx, c.user().ID, id)
		if err != nil {
			return err
		}
		if !reads {
			return unknownWelcomeSpace()
		}
	}
	return nil
}

// welcomeTemplateView is the template as the console reads it.
type welcomeTemplateView struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	State  string         `json:"state"` // ok, missing, too_large, disabled, not_allowed, evicted or archived
	Pages  int            `json:"pages"`
	Bytes  int64          `json:"bytes"`
	Tenant *tenantRefView `json:"tenant"`
	// Builtin: the space is the one the server made from its built-in welcome pages.
	Builtin bool `json:"builtin"`
	// Languages are the language folders of a per-language template, in the registry's order, with their pages ([]
	// for a template copied whole); Outside the pages no one is given.
	Languages []spaces.WelcomeLanguage `json:"languages"`
	Outside   int                      `json:"outside"`
}

type tenantRefView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type welcomeEffective struct {
	Space  string `json:"space"`
	Source string `json:"source"` // site, tenant or none
}

type welcomeResp struct {
	Own string `json:"own"`
	// Follows: the layer holds no value of its own (an organisation that follows the site's template). Own is then
	// "" as for none, which this tells apart. Always false in the site's console.
	Follows   bool                 `json:"follows"`
	Effective welcomeEffective     `json:"effective"`
	Locked    bool                 `json:"locked"`
	Template  *welcomeTemplateView `json:"template"`
	Caps      struct {
		Pages int   `json:"pages"`
		Bytes int64 `json:"bytes"`
	} `json:"caps"`
}

// welcomeTemplateOf is the template as a console reads it. console is the organisation of an organisation's console,
// "" for the site's. An organisation's console never shows another organisation: a space of the site's scope is the
// site's template, with its name; one of another organisation is not_allowed with no id, name or counts. The site's
// console names the organisation of a space that is not allowed there. The counts come from MeasureWelcomeCached: an
// evicted or archived template is not restored for them.
func (s *server) welcomeTemplateOf(ctx context.Context, id, console string) (*welcomeTemplateView, error) {
	if id == "" {
		return nil, nil
	}
	v := &welcomeTemplateView{ID: id, State: "missing", Languages: []spaces.WelcomeLanguage{}}
	if made, err := s.spaces.BuiltinWelcomeID(ctx); err != nil {
		return nil, err
	} else {
		v.Builtin = made == id
	}
	b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && b.Personal {
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	if !welcomeSpaceFits(b, console) {
		if console != "" {
			return &welcomeTemplateView{State: "not_allowed", Languages: []spaces.WelcomeLanguage{}}, nil
		}
		v.State, v.Name = "not_allowed", b.Name
		t, err := store.GetTenant(ctx, s.opt.Store.Q(), b.TenantID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if t != nil {
			v.Tenant = &tenantRefView{ID: t.ID, Name: t.Name}
		}
		return v, nil
	}
	v.Name = b.Name
	size, away, err := s.spaces.MeasureWelcomeCached(ctx, id)
	switch {
	case errors.Is(err, spaces.ErrNotFound):
		v.Name = ""
		return v, nil
	case errors.Is(err, spaces.ErrDisabled):
		v.State = "disabled"
		return v, nil
	case err != nil:
		return nil, err
	case away != "":
		v.State = string(away)
		return v, nil
	}
	v.State, v.Pages, v.Bytes = "ok", size.Pages, size.Bytes
	v.Languages, v.Outside = size.Languages, size.Outside
	if size.TooLarge {
		v.State = "too_large"
	}
	if v.Languages == nil {
		v.Languages = []spaces.WelcomeLanguage{}
	}
	return v, nil
}

// adminWelcomeBuiltin is POST /api/admin/welcome/builtin: the built-in welcome pages as a space of the site's scope,
// made once, and the site's welcome.space set to it (as PUT …/settings/welcome.space would, with the same checks and
// the audit row; the lock is left alone). 201 when the space was made, 200 when it was there already.
func (s *server) adminWelcomeBuiltin(c *call) {
	ctx := c.r.Context()
	s.builtinWelcomeMu.Lock()
	defer s.builtinWelcomeMu.Unlock()
	var qe *spaces.QuotaError
	in, created, err := s.spaces.MakeBuiltinWelcome(ctx, c.user().ID, s.callerLanguage(c))
	switch {
	case errors.Is(err, spaces.ErrWelcomeNotMade):
		writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The built-in welcome pages could not be written now: try again in a moment.")
		return
	case errors.As(err, &qe), errors.Is(err, spaces.ErrLimit):
		// The site's space limits refuse a new space: 409 here (POST /api/spaces says 403), with the same body.
		body := errorBody{Error: "quota_exceeded", Message: strings.TrimPrefix(err.Error(), spaces.ErrLimit.Error()+": ")}
		if qe != nil {
			body.Message = strings.TrimPrefix(qe.Error(), spaces.ErrLimit.Error()+": ")
			body.Quota, body.Limit, body.Used = qe.Quota, &qe.Limit, &qe.Used
		}
		writeJSON(c.w, http.StatusConflict, body)
		return
	case err != nil:
		if !s.failServer(c.w, err) {
			s.log.Error("could not make the built-in welcome space", "error", err)
			writeError(c.w, http.StatusServiceUnavailable, "unavailable", "The built-in welcome space cannot be made now: try again in a moment.")
		}
		return
	}
	ch := settings.Change{HasValue: true, Value: in.ID, By: c.user().ID}
	before, err := s.settings.Get(ctx, "", settings.WelcomeSpace)
	if err != nil {
		s.failSetting(c, err)
		return
	}
	if now, _ := before.Site.Value.(string); now != in.ID {
		// No beforeWelcome here: the space is the one the server made from its own pages, so the caller
		// need not be a member of it (a second site administrator is not). The setting's own check still
		// holds: it exists, is of the site's scope, and is within the caps.
		if _, err := s.settings.SetSite(ctx, settings.WelcomeSpace, ch); err != nil {
			s.failSetting(c, err)
			return
		}
		after, err := s.settings.Get(ctx, "", settings.WelcomeSpace)
		if err != nil {
			s.failSetting(c, err)
			return
		}
		s.audit(c, auth.AuditEvent{Kind: "setting_changed", Actor: c.user().ID, Tenant: "-",
			Detail: map[string]any{"key": settings.WelcomeSpace, "layer": "site", "source": "manual", "from": before.Site, "to": after.Site}})
	}
	out := struct {
		Space   map[string]string `json:"space"`
		Created bool              `json:"created"`
		Welcome welcomeResp       `json:"welcome"`
	}{Space: map[string]string{"id": in.ID, "name": in.Name}, Created: created}
	if out.Welcome, err = s.siteWelcome(ctx); err != nil {
		s.fail(c.w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(c.w, status, out)
}

// callerLanguage is the language of the person asking: their own, else the request's, else the site's default.
func (s *server) callerLanguage(c *call) string {
	if l := locale.Resolve(c.user().Lang); l != "" {
		return l
	}
	if l := locale.ResolveAcceptLanguage(c.r.Header.Get("Accept-Language")); l != "" {
		return l
	}
	return s.auth.DefaultLanguage(c.r.Context(), "")
}

func (s *server) buildWelcome(ctx context.Context, console, own string, follows bool, eff welcomeEffective, locked bool) (welcomeResp, error) {
	out := welcomeResp{Own: own, Follows: follows, Effective: eff, Locked: locked}
	out.Caps.Pages, out.Caps.Bytes = spaces.WelcomeMaxPages, spaces.WelcomeMaxBytes
	t, err := s.welcomeTemplateOf(ctx, eff.Space, console)
	if err != nil {
		return out, err
	}
	out.Template = t
	return out, nil
}

func (s *server) writeWelcome(c *call, console, own string, follows bool, eff welcomeEffective, locked bool) {
	out, err := s.buildWelcome(c.r.Context(), console, own, follows, eff, locked)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// siteWelcome is the site's own template as the site's console reads it.
func (s *server) siteWelcome(ctx context.Context) (welcomeResp, error) {
	e, err := s.settings.Get(ctx, "", settings.WelcomeSpace)
	if err != nil {
		return welcomeResp{}, err
	}
	own, _ := e.Site.Value.(string)
	src := "none"
	if own != "" {
		src = "site"
	}
	return s.buildWelcome(ctx, "", own, false, welcomeEffective{Space: own, Source: src}, e.Site.Lower.Mode == settings.Lock)
}

// adminWelcome is GET /api/admin/welcome: the site's own template.
func (s *server) adminWelcome(c *call) {
	out, err := s.siteWelcome(c.r.Context())
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, out)
}

// adminTenantWelcome is GET /api/admin/tenants/{tenant}/welcome: the template an organisation's people get.
func (s *server) adminTenantWelcome(c *call) {
	t, ok := s.visibleTenant(c)
	if !ok {
		return
	}
	e, err := s.settings.Get(c.r.Context(), t.ID, settings.WelcomeSpace)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	var own string
	locked := e.Site.Lower.Mode == settings.Lock
	follows := true
	if e.Tenant != nil {
		own, _ = e.Tenant.Value.(string)
		follows = e.Tenant.Value == nil
		locked = locked || e.Tenant.SiteLocked
	}
	space, _ := e.Value.(string)
	src := "none"
	if space != "" {
		src = string(e.Source)
		if src == "" {
			src = "site"
		}
	}
	s.writeWelcome(c, t.ID, own, follows, welcomeEffective{Space: space, Source: src}, locked)
}
