package api

import (
	"context"
	"net/http"

	"petalbook.app/server/internal/settings"
)

// The features a route may belong to (docs/api.md, "Features"). A route names
// one in the route table (access.on, or the feature of its key) and handle
// checks it for every caller before the handler or the space is opened: one
// read of the settings' cache, no query. A route that belongs to none says so
// (access.always), so a new route cannot forget to choose.

// featureNames are the features in the words of the refusal: "The <name>
// feature is turned off for this organization." The web app has its own texts
// for them (src/i18n), chosen by the key.
var featureNames = map[string]string{
	settings.FeatureTokens:          "API tokens",
	settings.FeatureMCP:             "MCP",
	settings.FeatureTenancy:         "multiple tenants",
	settings.FeatureAdminView:       "administrator view of spaces",
	settings.FeatureAuditDownload:   "audit log download",
	settings.FeatureTenantAudit:     "audit log",
	settings.FeatureOwnSSO:          "own single sign-on",
	settings.FeatureDomains:         "claimed email domains",
	settings.FeatureIdPAdmins:       "administrators from the identity provider",
	settings.FeatureOwnCaptcha:      "own CAPTCHA",
	settings.FeatureOwnConnections:  "own repository providers",
	settings.FeatureOwnDaily:        "own daily text",
	settings.FeatureGitHubConnect:   "GitHub connections",
	settings.FeatureOwnGitHub:       "own GitHub provider",
	settings.FeatureCustomRoles:     "custom roles",
	settings.FeatureSCIM:            "SCIM provisioning",
	settings.FeatureFeedback:        "feedback",
	settings.FeatureOffline:         "offline copies",
	settings.FeaturePasskeys:        "passkeys",
	settings.MailOwnSender:          "own mail sender",
	settings.AccountsMultipleEmails: "multiple email addresses",
	settings.FeatureOrgCreation:     "organizations people create",
}

// featureOffError is the refusal of a feature the tenant does not have: 403
// feature_off, with the feature's key in "feature" (and the permission key
// that needs it, when a key does).
func featureOffError(feature, permission string) *accessError {
	name := featureNames[feature]
	if name == "" {
		name = feature
	}
	return &accessError{status: http.StatusForbidden, code: "feature_off", key: permission, feature: feature,
		msg: "The " + name + " feature is turned off for this organization."}
}

// featureGate is the check of the route's feature for the caller's tenant: one
// read of the settings' cache. It reports false after answering. A route that
// asks a key whose feature it is was checked by allow (which a holder of the
// key across the site is not bound by); in single-user mode every feature is on.
func (s *server) featureGate(c *call, rt route) bool {
	if c.p == nil || s.single || s.settings == nil {
		return true
	}
	f := rt.access.feature
	tenant := s.gateTenant(c, rt)
	if f != "" && !(rt.access.kind == kindKey && rt.access.key.Feature() == f) && !s.gateOne(c, tenant, f) {
		return false
	}
	return rt.access.also == "" || s.gateOne(c, tenant, rt.access.also)
}

// gateTenant is the tenant whose features a route is held to: the {tenant} of
// its path when the route has one and the caller holds the route's key there
// (a site administrator who has not entered that tenant's scope acts on it),
// else the tenant the request acts in. A {tenant} the caller may not reach is
// left to the handler, which answers it as one that does not exist, so its
// switches are never told.
func (s *server) gateTenant(c *call, rt route) string {
	p := c.r.PathValue("tenant")
	if p == "" || p == c.tenant() || rt.access.kind != kindKey || !s.knownTenant(p) {
		return c.tenant()
	}
	for _, k := range rt.access.keys() {
		if c.p.Access.Can(k, p) {
			return p
		}
	}
	return c.tenant()
}

// gateOne checks one feature for a tenant; it reports false after answering.
func (s *server) gateOne(c *call, tenant, f string) bool {
	on, err := s.featureOn(c.r.Context(), tenant, f)
	if err != nil {
		// Not knowing is not "on": the handler does not run (as the hand checks it replaced answered).
		s.fail(c.w, err)
		return false
	}
	if on {
		return true
	}
	s.refuse(c.w, featureOffError(f, ""))
	return false
}

// featureOn reads a tenant's feature from the settings' cache; a failed read is
// an error, never "on".
func (s *server) featureOn(ctx context.Context, tenant, feature string) (bool, error) {
	if s.featureFault != nil {
		if err := s.featureFault(tenant, feature); err != nil {
			return false, err
		}
	}
	return s.settings.Feature(ctx, tenant, feature)
}

// gateTokensFor is the check of features.tokens for a tenant a request names in its body (a token is bound to the
// tenant it is made for, which need not be the current one); it reports false after answering.
func (s *server) gateTokensFor(c *call, tenant string) bool {
	return s.gateOne(c, tenant, settings.FeatureTokens)
}

// refuseMCPOff answers a request that needs MCP where it is off: a credential bound to a tenant that switched it
// off, or a grant asked for in one.
func (s *server) refuseMCPOff(w http.ResponseWriter) {
	s.refuse(w, featureOffError(settings.FeatureMCP, ""))
}
