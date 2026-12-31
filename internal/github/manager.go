package github

// The GitHub providers of a server: the first, always there (github.com unless
// the server was started with other addresses), and the ones administrators add,
// each an App on a GitHub of its own (github.com again, or a GitHub Enterprise
// Server): the site's, or an organisation's own while it has
// features.ownGithub. Each is a Service; the manager loads them from the
// database into the registry and makes and removes them.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/dailyfetch"
	"petalbook.app/server/internal/forge"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/secret"
	"petalbook.app/server/internal/store"
)

// Reasons a base URL is refused (the "reason" of a 400 invalid), as for a GitLab host.
const (
	ReasonBaseURL    = "base_url_invalid"
	ReasonPublicHost = "host_not_public"
)

// ManagerOptions configures a Manager.
type ManagerOptions struct {
	Store    *store.Store
	Secrets  *secret.Box
	Registry *connections.Registry
	// First is the provider the server always has.
	First     *Service
	Tokens    *connections.Tokens
	PublicURL string
	Now       func() time.Time
	Logger    *slog.Logger
	// Unsafe lets a provider's GitHub be plain http and on a private or
	// loopback address (--remote-unsafe: tests and labs). Without it the
	// server never connects to an address that is not on the open internet,
	// for the site's providers and an organisation's alike.
	Unsafe bool
	// HTTP is the client the added providers talk through; the guarded one
	// (forge.NewHTTPClient) when nil.
	HTTP *http.Client
	// SettingsTTL is Options.SettingsTTL of the services it makes.
	SettingsTTL time.Duration
	// ReloadEvery is how often RunReload looks for providers another process
	// of the database changed (default a day).
	ReloadEvery time.Duration
}

// Manager holds the providers an administrator added and makes new ones.
type Manager struct {
	opt ManagerOptions
	log *slog.Logger
	hc  *http.Client

	mu          sync.Mutex // serialises making and removing providers
	hostAllowed func(host string) error
	provs       map[string]*Service
}

var _ connections.Creator = (*Manager)(nil)

// NewManager loads the providers of the database into the registry and makes
// itself the one that creates GitHub providers.
func NewManager(ctx context.Context, opt ManagerOptions) (*Manager, error) {
	if opt.Store == nil || opt.Secrets == nil || opt.Registry == nil || opt.First == nil {
		return nil, errors.New("github: a store, a secret box, a registry and the first provider are required")
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.ReloadEvery <= 0 {
		opt.ReloadEvery = 24 * time.Hour
	}
	hc := opt.HTTP
	if hc == nil {
		hc = forge.NewHTTPClient(opt.Unsafe)
	}
	opt.PublicURL = strings.TrimRight(opt.PublicURL, "/")
	// The first provider's files are read through the same guarded client.
	opt.First.c.GuardStreams(hc)
	m := &Manager{opt: opt, log: opt.Logger, hc: hc, provs: map[string]*Service{}}
	if err := m.Reload(ctx); err != nil {
		return nil, err
	}
	opt.Registry.SetCreatorFor("github", m)
	return m, nil
}

// SetHostAllowed says how a provider's host is held to the allowed hosts of the
// storage settings (spaces.Manager.HostAllowed).
func (m *Manager) SetHostAllowed(f func(host string) error) {
	m.mu.Lock()
	m.hostAllowed = f
	m.mu.Unlock()
}

var idRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?$`)

// apiBase is the REST address of a GitHub whose web address is base: github.com
// has its own, a GitHub Enterprise Server's is under /api/v3.
func apiBase(base string) string {
	if u, err := url.Parse(base); err == nil && strings.EqualFold(u.Hostname(), "github.com") {
		return githubapp.DefaultAPI
	}
	return base + "/api/v3"
}

// cleanBase reads a web address an administrator typed: https (plain http only
// for --remote-unsafe), a host and an optional port, no path, user or query.
func (m *Manager) cleanBase(raw string) (base, host string, err error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, perr := url.Parse(raw)
	switch {
	case perr != nil, u.Host == "", u.User != nil, u.RawQuery != "", u.Fragment != "", u.Path != "", u.Opaque != "":
		return "", "", baseInvalid("The base URL is the address of the GitHub: https://github.com or https://github.example.com, with no path.")
	case u.Scheme != "https" && !(u.Scheme == "http" && m.opt.Unsafe):
		return "", "", baseInvalid("The base URL is https: tokens would cross the network in clear.")
	}
	h := strings.ToLower(u.Hostname())
	if h == "" || strings.ContainsAny(h, " \t\r\n\\%") || len(h) > 253 {
		return "", "", baseInvalid("The host is not valid.")
	}
	if ip := net.ParseIP(h); ip == nil {
		for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
			if l == "" || len(l) > 63 {
				return "", "", baseInvalid("The host is not valid.")
			}
		}
	}
	// An address that is no public one is refused here, before anything asks it
	// (a name is judged when it is dialled: the client never connects to one).
	if !m.opt.Unsafe {
		if ip, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil && !dailyfetch.Public(ip) || h == "localhost" || strings.HasSuffix(h, ".localhost") {
			e := connections.Errorf("", http.StatusBadRequest, connections.CodeInvalid, "The base URL is not on a public address: the server never connects to one.")
			e.Reason = ReasonPublicHost
			return "", "", e
		}
	}
	host = h
	if p := u.Port(); p != "" {
		host = net.JoinHostPort(h, p)
	}
	return u.Scheme + "://" + host, host, nil
}

func baseInvalid(msg string) *connections.Error {
	e := connections.Errorf("", http.StatusBadRequest, connections.CodeInvalid, "%s", msg)
	e.Reason = ReasonBaseURL
	return e
}

// build makes the Service of a stored row.
func (m *Manager) build(r store.GitHubProviderRow) (*Service, error) {
	base := r.BaseURL()
	if base == "" {
		base = githubapp.DefaultWeb
	}
	c, err := githubapp.New(githubapp.Config{API: apiBase(base), Web: base, HTTP: m.hc, Now: m.opt.Now})
	if err != nil {
		return nil, err
	}
	return New(Options{ID: r.ID, Owner: r.Owner, Name: r.Name, Store: m.opt.Store, Secrets: m.opt.Secrets, Client: c, PublicURL: m.opt.PublicURL,
		Now: m.opt.Now, Logger: m.log, Tokens: m.opt.Tokens, SettingsTTL: m.opt.SettingsTTL, ShareHooksWith: m.opt.First})
}

// Reload adds the providers of the database that this process does not have
// yet, and drops those whose rows are gone (made, removed or an organisation's
// deleted by another process).
func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := store.ListGitHubProviders(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, r := range rows {
		have[r.ID] = true
		if r.ID == m.opt.First.id {
			continue
		}
		if _, ok := m.provs[r.ID]; ok {
			continue
		}
		svc, err := m.build(r)
		if err != nil {
			m.log.Error("a GitHub provider's address is unusable; it is left out", "provider", r.ID)
			continue
		}
		m.add(svc)
	}
	for id, svc := range m.provs {
		if !have[id] {
			m.drop(id, svc)
		}
	}
	return nil
}

// add puts a made Service in the registry; the caller holds mu.
func (m *Manager) add(svc *Service) {
	svc.onRemoved = m.removed
	m.provs[svc.id] = svc
	m.opt.Registry.Add(svc)
}

func (m *Manager) drop(id string, svc *Service) {
	delete(m.provs, id)
	m.opt.Registry.Remove(id)
}

// removed is told by a Service whose row was deleted.
func (m *Manager) removed(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if svc, ok := m.provs[id]; ok {
		m.drop(id, svc)
	}
}

// Providers is how many providers the manager added (tests).
func (m *Manager) Providers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.provs)
}

// RunReload looks for the providers other processes changed, once every
// ReloadEvery, until ctx ends.
func (m *Manager) RunReload(ctx context.Context) {
	t := time.NewTicker(m.opt.ReloadEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := m.Reload(ctx); err != nil {
			m.log.Warn("could not look for GitHub providers set up elsewhere", "error", err)
		}
	}
}

// createRequest is the body of the creation of a provider: the address of its
// GitHub, and, optionally, the App to save with it ({appId, privateKey,
// clientId, clientSecret, webhookSecret}: as saving an App by hand). owner is
// set by the route ("site", or the organisation's tenant id), never by the client.
type createRequest struct {
	ID            string  `json:"id"`
	Type          string  `json:"type"`
	Kind          string  `json:"kind"`
	Name          string  `json:"name"`
	BaseURL       string  `json:"baseUrl"`
	Owner         string  `json:"owner"`
	AppID         string  `json:"appId"`
	PrivateKey    string  `json:"privateKey"`
	ClientID      *string `json:"clientId"`
	ClientSecret  string  `json:"clientSecret"`
	WebhookSecret string  `json:"webhookSecret"`
}

// CreateProvider makes a GitHub provider: it checks the request and the address
// (which must be allowed, and never a private one without --remote-unsafe),
// stores the provider, saves its App when one is given (checked with that
// GitHub first: a failed check keeps nothing) and adds it to the registry.
func (m *Manager) CreateProvider(ctx context.Context, actorID string, body []byte) (connections.Provider, any, error) {
	var req createRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, connections.Errorf("", http.StatusBadRequest, connections.CodeInvalid, "The body is not what this takes: %s.", err.Error())
	}
	owner := req.Owner
	if owner == "" {
		owner = store.ConnProviderSite
	}
	if !idRe.MatchString(req.ID) || req.ID == ProviderID || req.ID == store.ProviderGit || strings.HasPrefix(req.ID, "t-") {
		return nil, nil, connections.Errorf("", http.StatusBadRequest, connections.CodeInvalid,
			"ID is 1 to 40 lowercase letters, digits and '-' (not starting or ending with '-', not git or github, not starting with t-).")
	}
	base, host, err := m.cleanBase(req.BaseURL)
	if err != nil {
		return nil, nil, withProvider(err, req.ID)
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "GitHub (" + host + ")"
	}
	if len(name) > 80 || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, nil, connections.Errorf(req.ID, http.StatusBadRequest, connections.CodeInvalid, "Name is at most 80 characters, without control characters.")
	}
	m.mu.Lock()
	allow := m.hostAllowed
	m.mu.Unlock()
	if allow != nil {
		if err := allow(host); err != nil {
			return nil, nil, withProvider(err, req.ID)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.provs[req.ID]; taken || req.ID == m.opt.First.id {
		return nil, nil, connections.Errorf(req.ID, http.StatusConflict, "exists", "A provider with this id exists already.")
	}
	db := m.opt.Store.Q()
	limit := store.MaxGitHubProviders
	if owner != store.ConnProviderSite {
		limit = store.MaxTenantGitHubProviders
	}
	n, err := store.CountGitHubProviders(ctx, db, owner)
	if err != nil {
		return nil, nil, err
	}
	if n >= limit {
		return nil, nil, connections.Errorf(req.ID, http.StatusConflict, "provider_limit", "There are %d GitHub providers here, the most there can be.", limit)
	}
	now := m.opt.Now()
	switch err := store.InsertGitHubProvider(ctx, db, req.ID, owner, name, base, now); {
	case errors.Is(err, store.ErrExists):
		return nil, nil, connections.Errorf(req.ID, http.StatusConflict, "exists", "A provider with this id exists already.")
	case err != nil:
		return nil, nil, err
	}
	row := store.GitHubProviderRow{ID: req.ID, Owner: owner, Name: name, Created: now}
	row.Config = `{"baseUrl":` + jsonString(base) + `}`
	svc, err := m.build(row)
	if err != nil {
		_ = store.DeleteGitHubProvider(ctx, db, req.ID)
		return nil, nil, baseInvalid("The base URL is not usable: " + err.Error() + ".")
	}
	var view any
	if req.AppID != "" || req.PrivateKey != "" {
		v, err := svc.Save(connections.WithActor(ctx, actorID), SaveRequest{AppID: req.AppID, PrivateKey: req.PrivateKey, ClientID: req.ClientID,
			ClientSecret: req.ClientSecret, WebhookSecret: req.WebhookSecret, By: actorID})
		if err != nil {
			// Nothing is kept of a provider whose App GitHub did not accept.
			if derr := store.DeleteGitHubProvider(ctx, db, req.ID); derr != nil {
				m.log.Error("could not remove a GitHub provider whose App was refused", "provider", req.ID, "error", derr)
			}
			return nil, nil, err
		}
		view = toAdminView(v)
	}
	m.add(svc)
	if view == nil {
		if view, err = svc.AdminView(ctx); err != nil {
			return svc, nil, err
		}
	}
	return svc, view, nil
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func withProvider(err error, id string) error {
	var ce *connections.Error
	if errors.As(err, &ce) && ce.Provider == "" {
		c := *ce
		c.Provider = id
		return &c
	}
	return err
}

// RunEvents reads the events of every provider's App from GitHub once a day
// (the first time a little after the start) until ctx ends; each reads GET /app
// only, never the installations.
func (m *Manager) RunEvents(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 24 * time.Hour
	}
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		all := []*Service{m.opt.First}
		for _, svc := range m.provs {
			all = append(all, svc)
		}
		m.mu.Unlock()
		for _, svc := range all {
			if err := svc.RefreshEvents(ctx); err != nil {
				m.log.Info("could not read the GitHub App's events", "provider", svc.id, "reason", reason(err))
			}
		}
		t.Reset(every)
	}
}
