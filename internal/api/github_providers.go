package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// An organisation's own GitHub provider (docs/api.md, "Identity additions",
// "GitHub"): its administrators (tenant.github.manage) add an App on their own
// GitHub Enterprise Server while the site allows it (features.ownGithub; off
// by default). The provider is the organisation's only: its people see it, only
// the organisation connects installations of it, and no space but the
// organisation's syncs through it. Removing one stays allowed when the feature
// is off again, so an organisation can clean up.
var githubProviderRoutes = []route{
	{"GET", "/api/admin/github/providers", needs(authz.TenantGitHubManage).always(), true, false, false, (*server).orgGitHubProviders},
	{"POST", "/api/admin/github/providers", needs(authz.TenantGitHubManage).on(settings.FeatureOwnGitHub), true, false, false, (*server).orgCreateGitHubProvider},
	{"GET", "/api/admin/github/providers/{id}", needs(authz.TenantGitHubManage).always(), true, false, false, (*server).orgGetGitHubProvider},
	{"PUT", "/api/admin/github/providers/{id}", needs(authz.TenantGitHubManage).on(settings.FeatureOwnGitHub), true, false, false, (*server).orgPutGitHubProvider},
	{"DELETE", "/api/admin/github/providers/{id}", needs(authz.TenantGitHubManage).always(), true, false, false, (*server).orgDeleteGitHubProvider},
	{"POST", "/api/admin/github/providers/{id}/check", needs(authz.TenantGitHubManage).on(settings.FeatureOwnGitHub), true, false, false, (*server).orgCheckGitHubProvider},
	{"POST", "/api/admin/github/providers/{id}/manifest", needs(authz.TenantGitHubManage).on(settings.FeatureOwnGitHub), true, false, false, (*server).orgGitHubManifest},
	{"POST", "/api/admin/github/providers/{id}/manifest/retry", needs(authz.TenantGitHubManage).on(settings.FeatureOwnGitHub), true, false, false, (*server).orgGitHubManifestRetry},
}

func init() { routeTable = append(routeTable, githubProviderRoutes...) }

// orgProviderTenant is the acting tenant, which must be an organisation: the
// default tenant has none (its people's spaces are their own).
func (s *server) orgProviderTenant(c *call) (string, bool) {
	if c.tenant() == store.DefaultTenantID {
		s.connError(c, "", http.StatusForbidden, connections.CodeForbidden, "The default tenant has no organisation providers.")
		return "", false
	}
	return c.tenant(), true
}

// orgOwnProvider is the {id} of the path as a GitHub provider the acting
// tenant owns; another tenant's or the site's is not found.
func (s *server) orgOwnProvider(c *call) (*github.Service, bool) {
	tenant, ok := s.orgProviderTenant(c)
	if !ok {
		return nil, false
	}
	id := c.r.PathValue("id")
	if p, found := s.registry().GetFor(id, tenant); found {
		if svc, ok := p.(*github.Service); ok && svc.Owner() == tenant {
			return svc, true
		}
	}
	s.connError(c, id, http.StatusNotFound, connections.CodeNotFound, "No such GitHub provider of this organization.")
	return nil, false
}

// orgProviderItem is a provider of the organisation's list: the site's with
// what an organisation may know of it, its own with the administrator's view.
func (s *server) orgProviderItem(c *call, svc *github.Service, own bool) (any, error) {
	ctx := c.r.Context()
	d := svc.Descriptor()
	if !own {
		in, err := svc.Info(ctx, c.user().ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": d.ID, "label": d.Name, "baseUrl": svc.Client().Web(), "host": d.Host, "scope": "site", "configured": in.Configured,
			"installUrl": installPage(in)}, nil
	}
	v, err := svc.AdminView(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	m["host"] = d.Host
	return m, nil
}

func installPage(in *connections.Info) string {
	if in.App != nil {
		return in.App.InstallURL
	}
	return ""
}

func (s *server) orgGitHubProviders(c *call) {
	tenant, ok := s.orgProviderTenant(c)
	if !ok {
		return
	}
	items := []any{}
	for _, svc := range s.githubServices(c) {
		it, err := s.orgProviderItem(c, svc, svc.Owner() == tenant)
		if err != nil {
			s.fail(c.w, err)
			return
		}
		items = append(items, it)
	}
	on := true
	if !s.single && s.settings != nil {
		var err error
		if on, err = s.featureOn(c.r.Context(), tenant, settings.FeatureOwnGitHub); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Providers []any `json:"providers"`
		// Own says whether the organisation may add its own provider now (features.ownGithub).
		Own bool `json:"own"`
	}{items, on})
}

func (s *server) orgGetGitHubProvider(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	it, err := s.orgProviderItem(c, svc, true)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, it)
}

func (s *server) orgCreateGitHubProvider(c *call) {
	tenant, ok := s.orgProviderTenant(c)
	if !ok {
		return
	}
	cr := s.registry().CreatorFor("github")
	if cr == nil {
		s.connError(c, "", http.StatusNotFound, connections.CodeNotFound, "This server makes no providers.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, authBodyLimit))
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "The body could not be read.")
		return
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "The body is not what this takes: "+err.Error()+".")
		return
	}
	m["owner"] = tenant // the organisation of the session, whatever the body says
	nb, _ := json.Marshal(m)
	p, _, err := cr.CreateProvider(connections.WithActor(c.r.Context(), c.user().ID), c.user().ID, nb)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	s.orgProviderChanged(c, tenant, p, "created")
	c.w.Header().Set("Location", "/api/admin/github/providers/"+url.PathEscape(p.Descriptor().ID))
	svc := p.(*github.Service)
	it, err := s.orgProviderItem(c, svc, true)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusCreated, it)
}

func (s *server) orgProviderChanged(c *call, tenant string, p connections.Provider, change string) {
	d := p.Descriptor()
	s.audit(c, auth.AuditEvent{Kind: "connection_provider_changed", Actor: c.user().ID, Tenant: tenant,
		Detail: map[string]any{"provider": d.ID, "type": d.Type, "change": change, "secrets": "changed"}})
}

func (s *server) orgPutGitHubProvider(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, authBodyLimit))
	if err != nil {
		s.connError(c, svc.ID(), http.StatusBadRequest, connections.CodeInvalid, "The body could not be read.")
		return
	}
	if _, err := svc.AdminSave(connections.WithActor(c.r.Context(), c.user().ID), body); err != nil {
		s.fail(c.w, err)
		return
	}
	s.orgProviderChanged(c, svc.Owner(), svc, "saved")
	s.spaces.ConnectionFixed("")
	s.orgGetGitHubProvider(c)
}

func (s *server) orgCheckGitHubProvider(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	if _, err := svc.AdminCheck(c.r.Context()); err != nil {
		s.fail(c.w, err)
		return
	}
	s.orgGetGitHubProvider(c)
}

func (s *server) orgDeleteGitHubProvider(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	finish, err := svc.PrepareDelete(ctx)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	if err := store.DeleteGitHubProvider(ctx, s.opt.Store.Q(), svc.ID()); err != nil {
		var iu *store.ProviderInUseError
		if errors.As(err, &iu) {
			e := connections.Errorf(svc.ID(), http.StatusConflict, connections.CodeInUse, "%d space(s) sync through it: switch or disconnect those first.", iu.Spaces)
			if iu.Spaces == 0 {
				e = connections.Errorf(svc.ID(), http.StatusConflict, connections.CodeInUse, "%d storage target(s) are made through it: remove those first.", iu.StorageTargets)
			}
			e.Counts = map[string]int{"spaces": iu.Spaces, "storageTargets": iu.StorageTargets}
			s.failConnection(c.w, e)
			return
		}
		s.fail(c.w, err)
		return
	}
	if finish != nil {
		finish(ctx)
	}
	s.orgProviderChanged(c, svc.Owner(), svc, "removed")
	c.w.WriteHeader(http.StatusNoContent)
}

func (s *server) orgGitHubManifest(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	s.startManifest(c, svc)
}

func (s *server) orgGitHubManifestRetry(c *call) {
	svc, ok := s.orgOwnProvider(c)
	if !ok {
		return
	}
	if _, err := svc.RetryManifest(c.r.Context(), c.user().ID); err != nil {
		s.fail(c.w, err)
		return
	}
	s.orgProviderChanged(c, svc.Owner(), svc, "saved")
	s.spaces.ConnectionFixed("")
	s.orgGetGitHubProvider(c)
}

// startManifest answers the start of the App made in one click: the manifest
// and the address the browser posts it to, with the cookie that binds the
// attempt to this browser.
func (s *server) startManifest(c *call, m connections.ManifestMaker) {
	var req struct {
		Organization string `json:"organization"`
		Name         string `json:"name"`
	}
	if !s.readJSONMax(c.w, c.r, &req, true, authBodyLimit) {
		return
	}
	start, err := m.StartManifest(c.r.Context(), c.user().ID, connections.ManifestRequest{Organization: req.Organization, Name: req.Name})
	if err != nil {
		s.fail(c.w, err)
		return
	}
	c.w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(c.w, s.auth.FlowCookie(connManifestCookieBase, start.Binding, connAttemptTTL))
	writeJSON(c.w, http.StatusOK, struct {
		URL      string `json:"url"`
		Manifest any    `json:"manifest"`
	}{start.URL, start.Manifest})
}
