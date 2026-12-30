package api

import (
	"encoding/json"
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// PageData is what the app's page carries for a visitor without a session
// (webui.WithPublicData): the answer of GET /api/auth/providers for the host and
// the ?tenant= of the page, with whom it is for. It is nil where that route has
// nothing to say (an organisation that is not there), before the first account,
// and for a request with a session cookie, which has no use for it. Nothing is
// read from the database while the caches are warm.
func (h *Handler) PageData(r *http.Request) []byte {
	s := h.s
	if s.auth == nil || s.auth.SetupToken() != "" {
		return nil
	}
	if _, err := r.Cookie(s.auth.SessionCookieName()); err == nil {
		return nil
	}
	ctx, tenant := r.Context(), store.DefaultTenantID
	if s.hosts != nil && s.hosts.Active() {
		if m, ok := s.hosts.Resolve(r.Host); ok {
			if m.Disabled {
				return nil
			}
			ctx, tenant = auth.WithSessionScope(withHostTenant(ctx, m.Tenant), m.Tenant), m.Tenant
		}
	}
	slug := r.URL.Query().Get("tenant")
	if slug != "" {
		id, ok := s.opt.Store.TenantIDBySlug(slug)
		if !ok || s.opt.Store.TenantDisabled(id) {
			return nil
		}
		tenant = id
	}
	answer, err := s.publicAnswer(ctx, tenant, slug != "")
	if err != nil {
		return nil
	}
	b, err := json.Marshal(struct {
		Tenant string          `json:"tenant"`
		Hosted bool            `json:"hosted"`
		Answer providersAnswer `json:"answer"`
	}{slug, hostTenantOf(ctx) != "", answer})
	if err != nil {
		return nil
	}
	return b
}
