package api

import (
	"net/http"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// Agreeing again to changed terms (5.14, part 2; Core's docs/api.md "Agreeing
// again to changed terms"). While a layer's terms have a version a person has
// not agreed to, what they do in that layer's context answers 403 terms_required
// (the site's layer is every context, an organisation's only its own). It is
// asked of the principal's cached copy and the settings' cache: no query.

// termsFree is the one place that lists what a person who has not agreed may
// still do in a context whose terms changed: read their own account, agree,
// export their own data and delete their own account (signing out and reading
// the session are public routes, which no terms gate reaches). The export route
// is reserved: the account's own export is not built as that route yet.
var termsFree = map[string]bool{
	"GET /api/account":           true,
	"POST /api/account/terms":    true,
	"GET /api/account/export":    true,
	"GET /api/account/deletion":  true,
	"POST /api/account/deletion": true,
}

// termsBody is the answer of terms_required: the layer whose terms changed ("site"
// or an organisation's id), the links of its terms and privacy policy, and the
// version to agree to. The fields are always present (a link may be "").
type termsBody struct {
	errorBody
	Layer      string `json:"layer"`
	TermsURL   string `json:"termsUrl"`
	PrivacyURL string `json:"privacyUrl"`
	Version    string `json:"version"`
}

func writeTermsRequired(w http.ResponseWriter, l auth.TermsLayer) {
	writeJSON(w, http.StatusForbidden, termsBody{errorBody: errorBody{Error: "terms_required", Message: "The terms changed: read them and agree to go on.", Request: localapi.RequestNumber(w)},
		Layer: l.Layer, TermsURL: l.TermsURL, PrivacyURL: l.PrivacyURL, Version: l.Version})
}

// termsGate refuses, with 403 terms_required, a request of a person who has not
// agreed to the terms in force in the tenant it acts in ("" or the personal home:
// the site's only). It answers and returns false on a refusal. A route that
// termsFree lists passes. A token or a grant is the person's: the same answer.
func (s *server) termsGate(c *call, tenant string) bool {
	if s.single || s.auth == nil || c.termsFree {
		return true
	}
	p := c.self
	if p == nil {
		p = c.p
	}
	// A restricted session (restricted.go) cannot agree to anything: it asks nothing of the person but their data.
	if p == nil || p.Restricted {
		return true
	}
	due, err := s.auth.TermsDue(c.r.Context(), p.User.ID, tenant)
	if err != nil {
		s.fail(c.w, err)
		return false
	}
	if due != nil {
		writeTermsRequired(c.w, *due)
		return false
	}
	return true
}

// termsGateMCP is termsGate for /mcp, which has no call: the credential's person, in the organisation it is
// bound to.
func (s *server) termsGateMCP(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if s.single || s.auth == nil {
		return true
	}
	due, err := s.auth.TermsDue(r.Context(), p.User.ID, boundTenant(p))
	if err != nil {
		s.fail(w, err)
		return false
	}
	if due != nil {
		writeTermsRequired(w, *due)
		return false
	}
	return true
}

// acceptTerms is POST /api/account/terms {"layer", "version"}: the signed-in
// person agrees to a layer's terms at the version in force. 200 with
// {"layer", "version", "at"}; 400 invalid for a layer that is not the site or an
// organisation they are in, 409 conflict when the version is not the one in force.
func (s *server) acceptTerms(c *call) {
	var req struct {
		Layer   string `json:"layer"`
		Version string `json:"version"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, authBodyLimit) {
		return
	}
	a, err := s.auth.AcceptTerms(c.r.Context(), c.user(), req.Layer, req.Version, s.auth.ClientAddr(c.r))
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Layer   string `json:"layer"`
		Version string `json:"version"`
		At      string `json:"at"`
	}{a.Layer, a.Version, rfc3339(a.At)})
}

// adminTerms is GET /api/admin/terms: the version of the terms of the layer the
// request acts in (the site's in the personal home, an organisation's in it) and
// how many have agreed to it and how many have not.
func (s *server) adminTerms(c *call) {
	layer := store.SiteLayer
	if t := c.tenant(); t != store.DefaultTenantID {
		layer = t
	}
	n, err := s.auth.TermsCountsOf(c.r.Context(), layer)
	if err != nil {
		s.fail(c.w, err)
		return
	}
	writeJSON(c.w, http.StatusOK, struct {
		Version  string `json:"version"`
		Accepted int64  `json:"accepted"`
		Pending  int64  `json:"pending"`
	}{n.Version, n.Accepted, n.Pending})
}

// termsVersionOf is the version of a layer's own terms that a read of legal.version
// shows: the site's own value, or an organisation's when it set one itself.
func termsVersionOf(e *settings.Effective, tenant bool) string {
	if e == nil || tenant && e.Source != settings.Tenant {
		return ""
	}
	v, _ := e.Value.(string)
	return v
}

// termsChanged tells the people a layer's terms apply to, when the write that
// changed its version asked to ("notify": true) and the version is now another
// one that is not "". The mail goes out after the answer, at the site's pace.
func (s *server) termsChanged(c *call, layer, before, after string) {
	if !c.notify || s.auth == nil || after == "" || after == before {
		return
	}
	s.auth.NotifyTermsChanged(c.r.Context(), layer, after)
}
