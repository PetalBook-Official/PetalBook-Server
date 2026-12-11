package api

import (
	"context"
	"errors"
	"io"
	"net/http"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// GitHub's webhook (docs/api.md, "The GitHub provider", "Webhook"): GitHub
// itself posts the App's events here, with no session. Nothing in a delivery is
// believed until its signature (HMAC-SHA256 with the App's webhook secret) is
// checked; the body is capped before it is read. The site's own
// features.githubConnect refuses new installations' events with the rest of
// GitHub connections (no tenant is known to ask for); an uninstall is always
// taken. A pending claim is completed only if its claimer may still claim.
var githubWebhookRoutes = []route{
	// Each provider's App has its own address and secret; the first one's older
	// address stays (the Apps registered with it keep working).
	{"POST", github.WebhookPath, public.always(), true, false, false, (*server).githubWebhook},
	{"POST", "/api/github/{provider}/webhook", public.always(), true, false, false, (*server).githubWebhook},
}

func init() { routeTable = append(routeTable, githubWebhookRoutes...) }

func (s *server) githubWebhook(c *call) {
	id := c.r.PathValue("provider")
	if id == "" {
		id = github.ProviderID
	}
	var svc *github.Service
	if p, ok := s.registry().Get(id); ok {
		svc, _ = p.(*github.Service)
	}
	if svc == nil {
		s.connError(c, id, http.StatusNotFound, connections.CodeNotFound, "No such GitHub provider.")
		return
	}
	// A push event may be larger than the others (up to 25 MiB, GitHub's own cap).
	limit := int64(github.MaxWebhookBody)
	if c.r.Header.Get("X-GitHub-Event") == "push" {
		// Nothing unauthenticated is read before it looks like GitHub's: the address
		// is held to its limit, the signature header is well formed and the delivery
		// is for this App (a push body may be 25 MiB, and the HMAC needs all of it).
		if wait, ok := s.hookAddrGate.Take(s.auth.ClientAddr(c.r)); !ok {
			c.w.Header().Set("Retry-After", retrySeconds(wait))
			writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Too many deliveries from this address; wait a moment.")
			return
		}
		appID, err := svc.AppID(c.r.Context())
		if err != nil {
			s.fail(c.w, err)
			return
		}
		if appID == "" {
			writeError(c.w, http.StatusConflict, "provider_not_configured", "This server keeps no GitHub App: no delivery is believed.")
			return
		}
		if !githubapp.WellFormedSignature(c.r.Header.Get(githubapp.SignatureHeader)) || c.r.Header.Get("X-GitHub-Hook-Installation-Target-ID") != appID {
			writeError(c.w, http.StatusUnauthorized, "unauthenticated", "The delivery is not signed for this App.")
			return
		}
		limit = github.MaxPushBody
		if !takeReader(c, s.appPool) {
			return
		}
		defer dropReader(s.appPool)
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(c.w, http.StatusRequestEntityTooLarge, "too_large", "The delivery is larger than this server takes.")
			return
		}
		writeError(c.w, http.StatusBadRequest, "invalid", "The delivery could not be read.")
		return
	}
	ctx := connections.WithInstallHooks(c.r.Context(), connections.InstallHooks{
		NewInstalls: func(ctx context.Context) error {
			if s.single || s.settings == nil {
				return nil
			}
			// The site's own switch; an organisation's own provider is also held
			// to that organisation's rule and to its feature.
			tenant := ""
			if o := svc.Owner(); o != store.ConnProviderSite {
				tenant = o
				if on, err := s.featureOn(ctx, tenant, settings.FeatureOwnGitHub); err != nil {
					return err
				} else if !on {
					return featureOffError(settings.FeatureOwnGitHub, "")
				}
			}
			on, err := s.featureOn(ctx, tenant, settings.FeatureGitHubConnect)
			if err != nil {
				return err
			}
			if !on {
				return featureOffError(settings.FeatureGitHubConnect, "")
			}
			return nil
		},
		Recheck: s.claimerMayStill,
	})
	res, err := svc.Webhook(ctx, c.r.Header.Get("X-GitHub-Event"), c.r.Header.Get(githubapp.SignatureHeader), body)
	if err != nil {
		s.refuse(c.w, err)
		return
	}
	if p := res.Push; p != nil && s.spaces != nil && !s.single && s.spaces.PushEnabled() {
		// A push: the spaces that follow that branch through an installation are told.
		if _, err := s.spaces.AppPush(c.r.Context(), svc.ID(), p.RepoID, p.Ref, p.After); err != nil {
			s.fail(c.w, err)
			return
		}
	}
	for _, cl := range res.Claimed {
		s.audit(c, auth.AuditEvent{Kind: "github_installation_connected", Actor: cl.ClaimedBy, User: cl.Owner.UserID, Tenant: cl.Owner.TenantID,
			Detail: map[string]any{"installation": cl.ID, "provider": svc.ID(), "account": cl.Account, "via": "webhook"}})
	}
	if u := res.Uninstalled; u != nil && u.Owner.Valid() {
		s.audit(c, auth.AuditEvent{Kind: "github_installation_disconnected", User: u.Owner.UserID, Tenant: u.Owner.TenantID,
			Detail: map[string]any{"installation": u.ID, "provider": svc.ID(), "spaces": len(u.Spaces), "by": "github"}})
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// claimerMayStill says whether the person who made a pending claim may still
// claim for its owner, now that GitHub's event completes it: their account is
// active, GitHub connections are on for the owner's tenant (the person's own,
// or the organisation), and, for an organisation, they hold
// tenant.github.manage in that tenant. It reads the person from the cache
// sessions use.
func (s *server) claimerMayStill(ctx context.Context, o store.InstallOwner, userID string) error {
	refused := connections.Errorf(github.ProviderID, http.StatusForbidden, connections.CodeForbidden, "The person who started connecting it may no longer.")
	if s.auth == nil || !o.Valid() {
		return refused
	}
	u, access, err := s.auth.CachedAccess(ctx, userID)
	if err != nil {
		return refused
	}
	if u.Disabled {
		return refused
	}
	tenant := o.TenantID
	if o.UserID != "" {
		if o.UserID != userID {
			return refused
		}
		// A person's own connection is the personal home's.
		tenant = store.DefaultTenantID
	}
	if !s.single && s.settings != nil {
		on, err := s.featureOn(ctx, tenant, settings.FeatureGitHubConnect)
		if err != nil || !on {
			return refused
		}
	}
	if o.UserID != "" {
		return nil
	}
	feats := &featureRead{s: s}
	if authz.Decide(ctx, access, authz.TenantGitHubManage, o.TenantID, feats.features()) != authz.Allowed || feats.err != nil {
		return refused
	}
	return nil
}
