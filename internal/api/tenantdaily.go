package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/langtag"
	"petalbook.app/server/internal/ratelimit"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// An organisation's own daily text interfaces (3.6, docs/api.md "Daily text:
// /api/admin/tenants/{tenant}/daily"): its administrators
// (tenant.daily.manage, with features.ownDaily on for the tenant) switch built-in
// interfaces on and write interfaces of their own; a site administrator does the
// same for any tenant. They have the shape of the site's (dailyapis.go), and
// are asked by the same fetcher, under an id of their own (runtime), so a
// tenant's cache, rate limit and failures are its alone, and every request that
// goes out spends its outbound share. Which interfaces a person's text comes
// from is decided in loadSiteFor, never in the routes.

var tenantDailyRoutes = []route{
	{"GET", "/api/admin/tenants/{tenant}/daily", needs(authz.TenantDailyManage), true, false, false, (*server).tenantGetDaily},
	{"PUT", "/api/admin/tenants/{tenant}/daily/apis/{id}", needs(authz.TenantDailyManage), true, false, false, (*server).tenantPutDailyAPI},
	{"DELETE", "/api/admin/tenants/{tenant}/daily/apis/{id}", needs(authz.TenantDailyManage), true, false, false, (*server).tenantDeleteDailyAPI},
	{"PUT", "/api/admin/tenants/{tenant}/daily/providers/{id}", needs(authz.TenantDailyManage), true, false, false, (*server).tenantPutDailyProvider},
	{"POST", "/api/admin/tenants/{tenant}/daily/try", needs(authz.TenantDailyManage), true, false, false, (*server).tenantTryDaily},
}

func init() { routeTable = append(routeTable, tenantDailyRoutes...) }

// maxTenantAPIs is how many interfaces of their own a tenant has (docs/api.md,
// "Everything a tenant owns is in memory").
const maxTenantAPIs = 20

// tenantTriesPerHour is how many trials of an interface a tenant makes in an hour.
const tenantTriesPerHour = 30

func maxAPIsOf(scope string) int {
	if scope == "" {
		return dailyfetch.MaxAPIs
	}
	return maxTenantAPIs
}

// tenantDaily keeps the tenants' own interfaces in memory: read once from the
// state database when first needed and again after the tenant's own change, so
// that a person asking for the daily text costs no query for them.
type tenantDaily struct {
	mu    sync.Mutex
	cache map[string]siteDaily
	// gen counts the invalidations of a tenant: a load that began before one is not kept.
	gen map[string]uint64
	// afterLoad, set by tests only, runs after a load read the database and before it is kept.
	afterLoad func(tenant string)
	// edit serialises the changes of the records (one process).
	edit  sync.Mutex
	tries *ratelimit.Window
	once  sync.Once
}

func (t *tenantDaily) forget(tenant string) {
	t.mu.Lock()
	delete(t.cache, tenant)
	if t.gen == nil {
		t.gen = map[string]uint64{}
	}
	t.gen[tenant]++
	t.mu.Unlock()
}

// get is a tenant's interfaces from memory, loading them when they are not there. What a load read is kept only if
// the tenant was not changed (forgotten) since the load began: a read that went before a change must not put the
// old interfaces, and their keys, back.
func (t *tenantDaily) get(tenant string, load func() (siteDaily, error)) (siteDaily, error) {
	t.mu.Lock()
	d, ok := t.cache[tenant]
	gen := t.gen[tenant]
	t.mu.Unlock()
	if ok {
		return d, nil
	}
	d, err := load()
	if err != nil {
		return d, err
	}
	if t.afterLoad != nil {
		t.afterLoad(tenant)
	}
	t.mu.Lock()
	if t.gen[tenant] == gen {
		if t.cache == nil {
			t.cache = map[string]siteDaily{}
		}
		t.cache[tenant] = d
	}
	t.mu.Unlock()
	return d, nil
}

// dailyTenant is the {tenant} of a daily route: one the caller may manage the
// daily text of, else not found.
func (s *server) dailyTenant(c *call) (string, bool) {
	id := c.r.PathValue("tenant")
	if !c.p.Access.Can(authz.TenantDailyManage, id) || !s.knownTenant(id) {
		tenantNotFound(c)
		return "", false
	}
	return id, true
}

// ForgetTenantDaily drops a deleted tenant's interfaces from memory.
func (s *server) forgetTenantDaily(tenant string) { s.tdaily.forget(tenant) }

// loadTenantDailyQ reads a tenant's record. A record that cannot be read is an
// error, never taken as not set: a save would write over it.
func loadTenantDailyQ(ctx context.Context, q store.Q, tenant string) (siteDaily, error) {
	d := siteDaily{scope: tenant}
	r, err := store.GetIntegration(ctx, q, tenant, store.IntegrationDaily, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return d, err
	}
	if err == nil {
		if err := json.Unmarshal([]byte(r.Config), &d); err != nil {
			return siteDaily{}, fmt.Errorf("the daily text interfaces of tenant %s cannot be read: %w", tenant, err)
		}
	}
	d.scope = tenant
	d.fill()
	return d, nil
}

// tenantDailyOf is a tenant's own interfaces, from memory.
func (s *server) tenantDailyOf(ctx context.Context, tenant string) (siteDaily, error) {
	return s.tdaily.get(tenant, func() (siteDaily, error) { return loadTenantDailyQ(ctx, s.opt.Store.Q(), tenant) })
}

// loadDaily is the interfaces of the site (scope "") or of one tenant.
func (s *server) loadDaily(ctx context.Context, scope string) (siteDaily, error) {
	if scope == "" {
		return s.loadSite(ctx)
	}
	return s.tenantDailyOf(ctx, scope)
}

// editDaily changes the interfaces of the site or of one tenant. The tenant's
// are read and written in one transaction that touches no setting.
func (s *server) editDaily(c *call, scope string, change func(d *siteDaily) error) error {
	ctx := c.r.Context()
	if scope == "" {
		return s.editSite(ctx, func(_ store.Q, d *siteDaily) error { return change(d) })
	}
	s.tdaily.edit.Lock()
	defer s.tdaily.edit.Unlock()
	err := s.opt.Store.Tx(ctx, func(q store.Q) error {
		d, err := loadTenantDailyQ(ctx, q, scope)
		if err != nil {
			return err
		}
		if err := change(&d); err != nil {
			return err
		}
		d.fill()
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		return store.PutIntegration(ctx, q, store.IntegrationRow{TenantID: scope, Kind: store.IntegrationDaily, Config: string(b), UpdatedBy: c.user().ID, Updated: s.now()})
	})
	s.tdaily.forget(scope)
	if err == nil {
		s.audit(c, auth.AuditEvent{Kind: "tenant_daily_changed", Actor: c.user().ID, Tenant: scope, Detail: map[string]any{"method": c.r.Method, "path": c.r.URL.Path}})
	}
	return err
}

// answerDaily answers a change of the interfaces with what they are now.
func (s *server) answerDaily(c *call, scope string) {
	if scope == "" {
		s.adminAnswerDaily(c)
		return
	}
	out, err := s.tenantDailyView(c.r.Context(), scope)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	writeJSON(c.w, http.StatusOK, out)
}

type tenantDailyResp struct {
	KnownLanguages []langtag.Language `json:"knownLanguages"`
	// Languages are the languages the settings pages have a tab for (daily.languages, the site's).
	Languages []string       `json:"languages"`
	APIs      []apiView      `json:"apis"`
	Providers []providerView `json:"providers"`
	// Source is whose interfaces the organisation's people get now: "own" (its
	// own, because it has one switched on), "site" (the site's, because
	// daily.useSiteApis is on) or "none".
	Source string `json:"source"`
	// UseSiteAPIs is daily.useSiteApis as it is in effect for the tenant.
	UseSiteAPIs bool `json:"useSiteApis"`
	MaxAPIs     int  `json:"maxApis"`
}

func (s *server) tenantDailyView(ctx context.Context, tenant string) (tenantDailyResp, error) {
	d, err := s.tenantDailyOf(ctx, tenant)
	if err != nil {
		return tenantDailyResp{}, err
	}
	all := d.all()
	apis := make([]apiView, len(all))
	for i, a := range all {
		apis[i] = viewOfAPI(a)
	}
	providers := make([]providerView, 0, 8)
	for _, p := range dailyfetch.Providers() {
		st := d.Providers[p.ID]
		b := builtinAPI(p, st)
		providers = append(providers, providerView{p.ID, p.Name, p.Languages, p.Site, p.Note, st.Enabled, b.Refresh, b.RefreshMinutes, b.RPS, p.RPS, b.SkipNew, optionsOf(p)})
	}
	_, source, err := s.dailySourceOf(ctx, tenant, siteDaily{})
	if err != nil {
		return tenantDailyResp{}, err
	}
	use, err := s.useSiteAPIs(ctx, tenant)
	if err != nil {
		return tenantDailyResp{}, err
	}
	langs := defaultLanguages
	if e, err := s.settings.Get(ctx, "", settings.DailyLanguages); err == nil {
		if l, ok := e.Value.([]string); ok {
			langs = l
		}
	}
	return tenantDailyResp{langtag.Known(), append([]string(nil), langs...), apis, providers, source, use, maxTenantAPIs}, nil
}

func (s *server) useSiteAPIs(ctx context.Context, tenant string) (bool, error) {
	e, err := s.settings.Get(ctx, tenant, settings.DailyUseSiteAPIs)
	if err != nil {
		return false, err
	}
	v, _ := e.Value.(bool)
	return v, nil
}

// Which interfaces a tenant's people get. A person of tenant T gets T's own
// when T has one switched on (and features.ownDaily is on for it); else the
// site's, when T's daily.useSiteApis is in effect; else none. The default
// tenant (personal accounts) always gets the site's.
const (
	sourceOwn  = "own"
	sourceSite = "site"
	sourceNone = "none"
)

// dailySourceOf is the interfaces a tenant's people get on top of site (the
// site's interfaces and settings), and whose they are.
func (s *server) dailySourceOf(ctx context.Context, tenant string, site siteDaily) (siteDaily, string, error) {
	if tenant == "" || tenant == store.DefaultTenantID {
		return site, sourceSite, nil
	}
	if s.settings.On(ctx, tenant, settings.FeatureOwnDaily) {
		own, err := s.tenantDailyOf(ctx, tenant)
		if err != nil {
			return site, "", err
		}
		for _, a := range own.all() {
			if a.Enabled {
				out := site
				out.APIs, out.Providers, out.scope = own.APIs, own.Providers, tenant
				return out, sourceOwn, nil
			}
		}
	}
	use, err := s.useSiteAPIs(ctx, tenant)
	if err != nil {
		return site, "", err
	}
	if use {
		return site, sourceSite, nil
	}
	out := site
	out.APIs, out.Providers = nil, nil
	return out, sourceNone, nil
}

// loadSiteFor is the daily text's settings for the people of a tenant: the
// site's, with the interfaces they get (dailySourceOf).
func (s *server) loadSiteFor(ctx context.Context, tenant string) (siteDaily, error) {
	site, err := s.loadSite(ctx)
	if err != nil {
		return site, err
	}
	out, _, err := s.dailySourceOf(ctx, tenant, site)
	return out, err
}

// tenantTryAllowed spends a trial of an interface of a tenant: its hour's few
// and its outbound share. A refused trial costs nothing: the hour is only asked
// first, then the share is spent, and the hour's slot after it. wait is how long
// until a slot is free when the hour refuses.
func (s *server) tenantTryAllowed(ctx context.Context, tenant string) (wait time.Duration, ok bool) {
	s.tdaily.once.Do(func() { s.tdaily.tries = ratelimit.NewWindow(2000, time.Hour, ratelimit.KeepLive, s.now) })
	hour := ratelimit.Cost{Key: tenant, Limit: tenantTriesPerHour}
	if wait, ok := s.tdaily.tries.Allows(hour); !ok {
		return wait, false
	}
	if !s.domains.TakeOutbound(ctx, tenant) {
		return time.Minute, false
	}
	if wait, ok := s.tdaily.tries.TakeAll(hour); !ok {
		return wait, false
	}
	return 0, true
}

// --- the routes ---------------------------------------------------------------------

// dailyWritable is the tenant of a route that changes the interfaces: not the
// default tenant, whose people use the site's.
func (s *server) dailyWritable(c *call) (string, bool) {
	t, ok := s.dailyTenant(c)
	if !ok {
		return "", false
	}
	if t == store.DefaultTenantID {
		writeError(c.w, http.StatusBadRequest, "invalid", "Personal accounts use the site's daily text interfaces.")
		return "", false
	}
	return t, true
}

func (s *server) tenantGetDaily(c *call) {
	t, ok := s.dailyTenant(c)
	if !ok {
		return
	}
	s.answerDaily(c, t)
}

func (s *server) tenantPutDailyAPI(c *call) {
	if t, ok := s.dailyWritable(c); ok {
		s.putDailyAPI(c, t)
	}
}

func (s *server) tenantDeleteDailyAPI(c *call) {
	if t, ok := s.dailyWritable(c); ok {
		s.deleteDailyAPI(c, t)
	}
}

func (s *server) tenantPutDailyProvider(c *call) {
	if t, ok := s.dailyWritable(c); ok {
		s.putDailyProvider(c, t)
	}
}

func (s *server) tenantTryDaily(c *call) {
	if t, ok := s.dailyWritable(c); ok {
		s.tryDailyAPI(c, t)
	}
}
