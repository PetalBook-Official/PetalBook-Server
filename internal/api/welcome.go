package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"petalbook.app/core/engine/page"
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
}

// welcomeTemplateFor is THE RULE of which space is a person's welcome template, and the one place to change it
// (it is the owner's proposal, awaiting his final yes). The value of welcome.space in effect for the organisation
// the account was made in: the site's lock if there is one, else the organisation's own value, falling back to
// the site's; for an account of no organisation, the site's. "" is none. Whether it is time to give it (once, at
// the first sign-in) is the job's and the person's welcome_given, not this function's.
func (s *server) welcomeTemplateFor(ctx context.Context, _ string, w store.Welcome) (string, error) {
	e, err := s.settings.Get(ctx, w.Tenant, settings.WelcomeSpace)
	if err != nil {
		return "", err
	}
	id, _ := e.Value.(string)
	return id, nil
}

func unknownWelcomeSpace() error {
	return &settings.Error{Code: "welcome_space_unknown", Msg: "There is no such space to use for the welcome pages."}
}

// bindWelcome checks a value of welcome.space for every layer: the space exists, is not a personal one, and fits
// the caps. Who may name which space is judged in the request (beforeWelcome), not here: the site's own writes for
// an organisation may name any.
func (s *server) bindWelcome() {
	s.settings.Bind(settings.WelcomeSpace, settings.SiteBinding{
		Check: func(ctx context.Context, _ string, v any) (any, error) {
			id, _ := v.(string)
			if id == "" {
				return "", nil
			}
			if !page.ValidID(id) {
				return nil, unknownWelcomeSpace()
			}
			b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
			if errors.Is(err, store.ErrNotFound) || err == nil && b.Personal {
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
				return nil, &settings.Error{Code: "welcome_too_large", Msg: fmt.Sprintf("That space has %d pages and %d bytes of attachments; a template holds at most %d pages and %d bytes.",
					size.Pages, size.Bytes, spaces.WelcomeMaxPages, spaces.WelcomeMaxBytes)}
			}
			return id, nil
		},
	})
}

// beforeWelcome refuses what only the request can judge: an organisation's administrator names a space of their own
// organisation only (another's, the site's and one that is not there are one answer).
func (s *server) beforeWelcome(ctx context.Context, tenant string, siteWide bool, key string, ch settings.Change) error {
	if key != settings.WelcomeSpace || siteWide || !ch.HasValue {
		return nil
	}
	id, _ := ch.Value.(string)
	if id == "" {
		return nil
	}
	b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && (b.TenantID != tenant || b.Personal) {
		return unknownWelcomeSpace()
	}
	return err
}

// welcomeTemplateView is the template as the console reads it.
type welcomeTemplateView struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	State  string         `json:"state"` // ok, missing, too_large or disabled
	Pages  int            `json:"pages"`
	Bytes  int64          `json:"bytes"`
	Tenant *tenantRefView `json:"tenant"`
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
	Own       string               `json:"own"`
	Effective welcomeEffective     `json:"effective"`
	Locked    bool                 `json:"locked"`
	Template  *welcomeTemplateView `json:"template"`
	Caps      struct {
		Pages int   `json:"pages"`
		Bytes int64 `json:"bytes"`
	} `json:"caps"`
}

func (s *server) welcomeTemplateOf(ctx context.Context, id string) (*welcomeTemplateView, error) {
	if id == "" {
		return nil, nil
	}
	v := &welcomeTemplateView{ID: id, State: "missing"}
	b, err := store.GetSpaceBrief(ctx, s.opt.Store.Q(), id)
	if errors.Is(err, store.ErrNotFound) || err == nil && b.Personal {
		return v, nil
	}
	if err != nil {
		return nil, err
	}
	v.Name = b.Name
	if b.TenantID != store.DefaultTenantID {
		t, err := store.GetTenant(ctx, s.opt.Store.Q(), b.TenantID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if t != nil {
			v.Tenant = &tenantRefView{ID: t.ID, Name: t.Name}
		}
	}
	size, err := s.spaces.MeasureWelcome(ctx, id)
	switch {
	case errors.Is(err, spaces.ErrNotFound):
		v.Name, v.Tenant = "", nil
		return v, nil
	case errors.Is(err, spaces.ErrDisabled):
		v.State = "disabled"
		return v, nil
	case err != nil:
		return nil, err
	}
	v.State, v.Pages, v.Bytes = "ok", size.Pages, size.Bytes
	if size.TooLarge {
		v.State = "too_large"
	}
	return v, nil
}

func (s *server) writeWelcome(c *call, own string, eff welcomeEffective, locked bool) {
	out := welcomeResp{Own: own, Effective: eff, Locked: locked}
	out.Caps.Pages, out.Caps.Bytes = spaces.WelcomeMaxPages, spaces.WelcomeMaxBytes
	t, err := s.welcomeTemplateOf(c.r.Context(), eff.Space)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out.Template = t
	writeJSON(c.w, http.StatusOK, out)
}

// adminWelcome is GET /api/admin/welcome: the site's own template.
func (s *server) adminWelcome(c *call) {
	e, err := s.settings.Get(c.r.Context(), "", settings.WelcomeSpace)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	own, _ := e.Site.Value.(string)
	src := "none"
	if own != "" {
		src = "site"
	}
	s.writeWelcome(c, own, welcomeEffective{Space: own, Source: src}, e.Site.Lower.Mode == settings.Lock)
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
	if e.Tenant != nil {
		own, _ = e.Tenant.Value.(string)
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
	s.writeWelcome(c, own, welcomeEffective{Space: space, Source: src}, locked)
}
