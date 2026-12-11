package github

// The GitHub provider: Service as a connections.Provider, and the parts of it
// that only some providers have (an administrator's App, installations, the
// App made in one click).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
)

var (
	_ connections.Provider      = (*Service)(nil)
	_ connections.Refresher     = (*Service)(nil)
	_ connections.Administered  = (*Service)(nil)
	_ connections.ManifestMaker = (*Service)(nil)
	_ connections.Scoped        = (*Service)(nil)
)

// Descriptor says what this provider is.
func (s *Service) Descriptor() connections.Descriptor {
	d := connections.Descriptor{ID: s.id, Type: "github", Host: s.c.Host(), Name: s.name, Owner: "site",
		Capabilities: connections.Capabilities{CreateRepo: true, Installations: true, ConnectAccount: true, StorageTarget: true, PartialSync: "yes"}}
	if s.owner != store.ConnProviderSite {
		// An organisation's own provider: its people's only, and only the
		// organisation connects installations of it (no person's own account).
		d.Owner, d.TenantID = "tenant", s.owner
		d.Capabilities.ConnectAccount, d.Capabilities.StorageTarget = false, true
	}
	return d
}

// StartConnect begins connecting a person's GitHub account: through the App's
// installation page (which authorises them as well) or the authorisation page alone.
func (s *Service) StartConnect(ctx context.Context, userID string, req connections.StartRequest) (*connections.Start, error) {
	if s.owner != store.ConnProviderSite {
		// An organisation's own provider: its administrators connect installations;
		// no person connects their own account at it.
		return nil, s.errf(http.StatusForbidden, CodeOwnerNotAllowed, "People do not connect their own accounts at an organisation's GitHub provider.")
	}
	var u, binding string
	var err error
	if req.Install {
		u, binding, err = s.StartInstall(ctx, userID, req.Return)
	} else {
		u, binding, err = s.StartAuthorization(ctx, userID, req.Return)
	}
	if err != nil {
		return nil, err
	}
	return &connections.Start{URL: u, Binding: binding}, nil
}

// CompleteConnect finishes connecting from GitHub's redirect.
func (s *Service) CompleteConnect(ctx context.Context, binding, userID string, q url.Values) (string, bool) {
	return s.CompleteAuthorization(ctx, binding, userID, q)
}

// RepoURL is the address of a repository on this GitHub.
func (s *Service) RepoURL(owner, name string) string { return s.c.RepoURL(owner, name) }

// ValidRepoName checks a repository name: what GitHub keeps as it is.
func (s *Service) ValidRepoName(name string) bool { return ValidRepoName(name) }

// Check reads the App and its installations from GitHub again.
func (s *Service) Check(ctx context.Context) error {
	_, err := s.Recheck(ctx)
	return err
}

// --- what an administrator sees -----------------------------------------------------

// adminWho says which provider an administrator is looking at.
type adminWho struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// BaseURL is the web address of the provider's GitHub (https://github.com, or a GitHub Enterprise Server).
	BaseURL string `json:"baseUrl"`
	// Scope is "site", or "organization" for an organisation's own provider, whose tenant is OwnerTenant.
	Scope       string `json:"scope"`
	OwnerTenant string `json:"ownerTenant,omitempty"`
}

type adminOff struct {
	adminWho
	Configured  bool   `json:"configured"`
	CallbackURL string `json:"callbackUrl"`
	// SigninCallbackURL is where GitHub sends people who sign in with the App's client.
	SigninCallbackURL string `json:"signinCallbackUrl"`
	// WebhookURL is where GitHub sends the App's events ("" without a public URL).
	WebhookURL string `json:"webhookUrl"`
}

type adminView struct {
	adminWho
	Configured bool   `json:"configured"`
	AppID      string `json:"appId"`
	ClientID   string `json:"clientId"`
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Owner      string `json:"owner"`
	HTMLURL    string `json:"htmlUrl"`
	InstallURL string `json:"installUrl"`
	PrivateKey struct {
		Set         bool   `json:"set"`
		Fingerprint string `json:"fingerprint"`
	} `json:"privateKey"`
	ClientSecret struct {
		Set bool `json:"set"`
	} `json:"clientSecret"`
	// WebhookSecret: whether the secret GitHub signs the App's events with is
	// kept; without it no event is believed, and an organisation's
	// installation cannot be connected.
	WebhookSecret struct {
		Set bool `json:"set"`
	} `json:"webhookSecret"`
	WebhookURL        string            `json:"webhookUrl"`
	CallbackURL       string            `json:"callbackUrl"`
	SigninCallbackURL string            `json:"signinCallbackUrl"`
	Permissions       map[string]string `json:"permissions"`
	Missing           []string          `json:"missing"`
	UserAuthorization bool              `json:"userAuthorization"`
	Checked           string            `json:"checked"`
	Spaces            int               `json:"spaces"`
	Authorizations    int               `json:"authorizations"`
	// Installations that lack a permission, from the last check.
	Gaps []adminGap `json:"gaps"`
	// Whether the App can be installed on any account; null when GitHub did not say.
	AnyAccount *bool `json:"anyAccount"`
	// Events are the events the App subscribes to, read from GitHub when the
	// App is saved and once a day; PushEvents is false when "push" is not one
	// of them (the App's owner ticks it in GitHub's settings): spaces then poll.
	Events     []string `json:"events"`
	PushEvents bool     `json:"pushEvents"`
}

type adminGap struct {
	InstallationID int64    `json:"installationId"`
	Account        string   `json:"account"`
	Missing        []string `json:"missing"`
}

func toAdminView(v *AppView) any {
	who := adminWho{ID: v.ID, Label: v.Label, BaseURL: v.BaseURL, Scope: v.Scope, OwnerTenant: v.OwnerTenant}
	if !v.Configured {
		return adminOff{adminWho: who, CallbackURL: v.CallbackURL, SigninCallbackURL: v.SigninCallbackURL, WebhookURL: v.WebhookURL}
	}
	r := adminView{adminWho: who, Configured: true, AppID: v.AppID, ClientID: v.ClientID, Slug: v.Slug, Name: v.Name, Owner: v.Owner,
		HTMLURL: v.HTMLURL, InstallURL: v.InstallURL, CallbackURL: v.CallbackURL, SigninCallbackURL: v.SigninCallbackURL, Permissions: v.Permissions, Missing: v.Missing,
		UserAuthorization: v.UserAuthorizaton, Checked: v.Checked.UTC().Format("2006-01-02T15:04:05Z"), Spaces: v.Spaces, Authorizations: v.Authorizations}
	r.AnyAccount = v.AnyAccount
	r.Events, r.PushEvents = v.Events, v.PushEvents
	if r.Events == nil {
		r.Events = []string{}
	}
	r.Gaps = make([]adminGap, len(v.Gaps))
	for i, g := range v.Gaps {
		r.Gaps[i] = adminGap{g.ID, g.Account, g.Missing}
	}
	r.PrivateKey.Set, r.PrivateKey.Fingerprint = v.KeySet, v.Fingerprint
	r.ClientSecret.Set = v.SecretSet
	r.WebhookSecret.Set, r.WebhookURL = v.HookSet, v.WebhookURL
	if r.Missing == nil {
		r.Missing = []string{}
	}
	if r.Permissions == nil {
		r.Permissions = map[string]string{}
	}
	return r
}

// AdminView is the App's settings as an administrator sees them.
func (s *Service) AdminView(ctx context.Context) (any, error) {
	v, err := s.View(ctx)
	if err != nil {
		return nil, err
	}
	return toAdminView(v), nil
}

// AdminSave saves the App entered by hand: {appId, privateKey, clientId, clientSecret, webhookSecret}.
func (s *Service) AdminSave(ctx context.Context, body []byte) (any, error) {
	var req struct {
		AppID        string  `json:"appId"`
		PrivateKey   string  `json:"privateKey"`
		ClientID     *string `json:"clientId"`
		ClientSecret string  `json:"clientSecret"`
		// WebhookSecret is the App's webhook secret, as set on GitHub; empty keeps the one kept.
		WebhookSecret string `json:"webhookSecret"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, s.errf(http.StatusBadRequest, CodeInvalid, "The body is not what this takes: %s.", err.Error())
	}
	v, err := s.Save(ctx, SaveRequest{AppID: req.AppID, PrivateKey: req.PrivateKey, ClientID: req.ClientID, ClientSecret: req.ClientSecret, WebhookSecret: req.WebhookSecret})
	if err != nil {
		return nil, err
	}
	return toAdminView(v), nil
}

// AdminCheck reads the App again from GitHub.
func (s *Service) AdminCheck(ctx context.Context) (any, error) {
	v, err := s.Recheck(ctx)
	if err != nil {
		return nil, err
	}
	return toAdminView(v), nil
}

// AdminDelete removes the App.
func (s *Service) AdminDelete(ctx context.Context) error { return s.Delete(ctx) }

// AdminCounts is how many people are connected and spaces sync through the App.
func (s *Service) AdminCounts(ctx context.Context) (int, int, error) {
	q := s.opt.Store.Q()
	auths, err := store.CountProviderLinks(ctx, q, s.id)
	if err != nil {
		return 0, 0, err
	}
	spaces, err := store.CountGitHubSpaces(ctx, q, s.id)
	return auths, spaces, err
}
