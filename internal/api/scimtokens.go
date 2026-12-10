package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// An organisation's SCIM tokens (5.10; Core's docs/api.md, "Identity additions",
// "SCIM 2.0"): made, listed and revoked by its administrators in the
// administration, for the organisation they act in. The secret is shown once,
// when the token is made, and kept only as a hash. Making one needs a fresh
// session (stepup.go): it hands the holder the power to make people.

func init() { routeTable = append(routeTable, scimTokenRoutes...) }

var scimTokenRoutes = []route{
	{"GET", "/api/admin/tenant/scim", needs(authz.TenantSettingsRead).always(), true, false, false, (*server).adminGetSCIM},
	{"POST", "/api/admin/tenant/scim/tokens", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminMakeSCIMToken},
	{"DELETE", "/api/admin/tenant/scim/tokens/{id}", needs(authz.TenantSettingsWrite).always(), true, false, false, (*server).adminRevokeSCIMToken},
}

// maxSCIMTokenName is the longest name a token has.
const maxSCIMTokenName = 80

type scimTokenResp struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Prefix    string  `json:"prefix"`
	CreatedBy string  `json:"createdBy"`
	Created   string  `json:"created"`
	LastUsed  *string `json:"lastUsed"`
}

func toSCIMTokenResp(t store.SCIMToken, by string) scimTokenResp {
	out := scimTokenResp{ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedBy: by, Created: rfc3339(t.Created)}
	if !t.LastUsed.IsZero() {
		l := rfc3339(t.LastUsed)
		out.LastUsed = &l
	}
	return out
}

// scimTenant is the organisation the routes act for: the request's, never the personal home.
func (s *server) scimTenant(c *call) (string, bool) {
	t := c.tenant()
	if s.single || t == "" || t == store.DefaultTenantID {
		writeError(c.w, http.StatusBadRequest, "invalid", "SCIM belongs to an organization: act in one.")
		return "", false
	}
	return t, true
}

// adminGetSCIM is GET /api/admin/tenant/scim: whether the organisation has the
// feature, the address to give its identity provider, its tokens (never a
// secret) and when its provisioning was last used.
func (s *server) adminGetSCIM(c *call) {
	t, ok := s.scimTenant(c)
	if !ok {
		return
	}
	ctx := c.r.Context()
	on, err := s.featureOn(ctx, t, settings.FeatureSCIM)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	rows, err := store.ListSCIMTokens(ctx, s.opt.Store.Q(), t)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	out := make([]scimTokenResp, len(rows))
	var last *string
	for i, r := range rows {
		out[i] = toSCIMTokenResp(r, s.usernameOf(ctx, r.CreatedBy))
		if out[i].LastUsed != nil && (last == nil || *out[i].LastUsed > *last) {
			last = out[i].LastUsed
		}
	}
	writeJSON(c.w, http.StatusOK, struct {
		Enabled  bool            `json:"enabled"`
		Endpoint string          `json:"endpoint"`
		Tokens   []scimTokenResp `json:"tokens"`
		Max      int             `json:"max"`
		LastSync *string         `json:"lastSync"`
	}{on, s.scimOrigin(c.r) + scimBase + "/", out, store.MaxSCIMTokens, last})
}

// usernameOf is the username of an account ("" when there is none).
func (s *server) usernameOf(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	u, err := store.GetUser(ctx, s.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return ""
	}
	return u.Username
}

// adminMakeSCIMToken is POST /api/admin/tenant/scim/tokens {"name"}: 201 with
// the token and its secret, shown this once. 409 scim_token_limit at five.
func (s *server) adminMakeSCIMToken(c *call) {
	t, ok := s.scimTenant(c)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > maxSCIMTokenName || badControl(name) {
		writeError(c.w, http.StatusBadRequest, "invalid", "A token's name is 1 to 80 characters.")
		return
	}
	plain, err := tokens.Generate()
	if err != nil {
		s.fail(c.w, err)
		return
	}
	secret := scimTokenPrefix + strings.TrimPrefix(plain, tokens.Prefix)
	tok := store.SCIMToken{ID: page.NewID(s.now()), TenantID: t, Name: name, Prefix: tokens.ShownPrefix(secret), Hash: tokens.HashSecret(secret),
		CreatedBy: c.user().ID, Created: s.now().UTC()}
	if err := store.InsertSCIMToken(c.r.Context(), s.opt.Store.Q(), tok); err != nil {
		if errors.Is(err, store.ErrSCIMTokenLimit) {
			writeError(c.w, http.StatusConflict, "scim_token_limit", "An organization has at most five SCIM tokens: revoke one first.")
			return
		}
		s.fail(c.w, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "scim_token_created", Actor: c.user().ID, Tenant: t, Detail: map[string]any{"token": tok.ID, "name": tok.Name}})
	writeJSON(c.w, http.StatusCreated, struct {
		scimTokenResp
		Token string `json:"token"`
	}{toSCIMTokenResp(tok, c.user().Username), secret})
}

// adminRevokeSCIMToken is DELETE /api/admin/tenant/scim/tokens/{id}: the token stops at once (204; 404 for one
// the organisation does not have).
func (s *server) adminRevokeSCIMToken(c *call) {
	t, ok := s.scimTenant(c)
	if !ok {
		return
	}
	tok, err := store.RevokeSCIMToken(c.r.Context(), s.opt.Store.Q(), t, c.r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such token.")
		return
	} else if err != nil {
		s.fail(c.w, err)
		return
	}
	s.audit(c, auth.AuditEvent{Kind: "scim_token_revoked", Actor: c.user().ID, Tenant: t, Detail: map[string]any{"token": tok.ID, "name": tok.Name}})
	c.w.WriteHeader(http.StatusNoContent)
}
