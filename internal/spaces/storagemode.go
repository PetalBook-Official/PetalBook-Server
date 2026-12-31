package spaces

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"golang.org/x/net/idna"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// The storage modes of a space (docs/api.md, "Storage modes").
const (
	ModeServer = "server"
	ModeOwn    = "own"
	ModeTenant = "tenant"
	ModeSite   = "site"
)

// ErrNoSiteStorage: the mode asked for stores the space in the site's storage
// organisation, and the site has no usable one (409 no_site_storage).
var ErrNoSiteStorage = errors.New("the site has no storage organization")

// ErrNoStorageTarget: the mode asked for stores the space at the tenant's
// storage target, and the tenant has none (409 no_storage_target).
var ErrNoStorageTarget = errors.New("the organization has no storage target")

// RepoInUseError refuses connecting a space to a repository that another space
// follows (409 repo_in_use): one repository is one space's remote.
type RepoInUseError struct{ Repo string }

func (e *RepoInUseError) Error() string {
	return "The repository " + e.Repo + " is already the remote of a space: a repository belongs to one space."
}

// ErrTargetBound refuses moving a space made at its organisation's storage
// target off it: its remote is not changed or removed, though the same
// repository may be connected again (409 conflict).
var ErrTargetBound = errors.New("the space was made at the organization's storage target and stays at it")

// PartialUnsupportedError refuses connecting a space to a host that cannot sync
// partially while storage.partial.unsupported is "refuse" (409
// partial_unsupported).
type PartialUnsupportedError struct{ Host, Provider string }

func (e *PartialUnsupportedError) Error() string {
	return "The host " + e.Host + " cannot send file contents on demand (partial sync), so a space cannot be kept on it. An administrator can allow it."
}

// ModeRule is what a person making a space may pick: the modes the layers of
// storage.mode leave them and the one a request that does not say gets.
type ModeRule struct {
	Default string
	Allowed []string
	// Locked is true when a lock leaves no choice.
	Locked bool
	// Missing are the allowed modes that cannot be used now ("tenant" while the
	// organization has no storage target, "site" while the site has no storage
	// organisation that works).
	Missing []string
}

// ModeRule is the rule for the tenant's new spaces: one cached settings
// lookup, and for an allowed "tenant" one indexed query.
func (m *Manager) ModeRule(ctx context.Context, tenantID string) (ModeRule, error) {
	if m.single != nil {
		return ModeRule{Default: ModeServer, Allowed: []string{ModeServer}}, nil
	}
	m.initStorage(ctx)
	r, err := m.st.set.StorageModeRule(ctx, tenantID)
	if err != nil {
		return ModeRule{}, err
	}
	out := ModeRule{Default: r.Default, Allowed: r.Allowed, Locked: r.LockedBy != ""}
	if slices.Contains(out.Allowed, ModeTenant) {
		ok, err := store.HasUsableStorageTarget(ctx, m.opt.Store.Q(), tenantID)
		if err != nil {
			return ModeRule{}, err
		}
		if !ok {
			out.Missing = []string{ModeTenant}
		}
	}
	if slices.Contains(out.Allowed, ModeSite) {
		ok, err := store.HasUsableSiteTarget(ctx, m.opt.Store.Q())
		if err != nil {
			return ModeRule{}, err
		}
		if !ok {
			out.Missing = append(out.Missing, ModeSite)
		}
	}
	return out, nil
}

// ResolveMode decides where a new space of the user is stored. asked is the
// mode the request names ("" for none), hasRemote that the request brings a
// remote (storage.sync or remote). Personal spaces are made at sign-in and
// never come here: they are made local, and a person connects what they follow
// afterwards.
//
// With no mode asked, a request with a remote is "own", else the default. A
// mode the layers leave out is 409 setting_restricted; "tenant" needs the
// organization's storage target (ErrNoStorageTarget). When "server" is not
// among the allowed modes the space must follow a remote (409 remote_required),
// unless the creator is exempt.
func (m *Manager) ResolveMode(ctx context.Context, userID, tenantID, asked string, hasRemote bool) (string, error) {
	if m.single != nil {
		return ModeServer, nil
	}
	if asked != "" && !slices.Contains([]string{ModeServer, ModeOwn, ModeTenant, ModeSite}, asked) {
		return "", fmt.Errorf("%w: storage.mode is server, own, tenant or site", ErrInvalid)
	}
	rule, err := m.ModeRule(ctx, tenantID)
	if err != nil {
		return "", err
	}
	mode := asked
	if mode == "" {
		mode = rule.Default
		if hasRemote {
			mode = ModeOwn
		}
	}
	if !slices.Contains(rule.Allowed, mode) {
		return "", &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow a space stored " + modeWords(mode) + "."}
	}
	switch {
	case hasRemote && mode != ModeOwn:
		return "", fmt.Errorf("%w: a space stored %s takes no remote of its own; use storage.mode own", ErrInvalid, modeWords(mode))
	case mode == ModeTenant:
		if slices.Contains(rule.Missing, ModeTenant) {
			return "", ErrNoStorageTarget
		}
		return mode, nil
	case mode == ModeSite:
		if slices.Contains(rule.Missing, ModeSite) {
			return "", ErrNoSiteStorage
		}
		return mode, nil
	case mode == ModeOwn && !hasRemote && !slices.Contains(rule.Allowed, ModeServer):
		if u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID); err == nil && u.RemoteExempt { // the creator, by id
			return mode, nil
		}
		return "", &RequiredError{Reason: ReasonNewSpace, Require: "any", Msg: "This organization requires a space to follow a remote repository on an allowed host: give a remote or storage.sync."}
	}
	return mode, nil
}

// placeWhileAsked is where a space made without a choice goes while spaces are
// asked for a repository of their own: to the organization's storage target when
// one works, and to the server's disk instead of the site's organization, which is
// no repository of its own. mode is where the settings alone would put it, and
// where an exempt person's goes.
func (m *Manager) placeWhileAsked(ctx context.Context, userID, tenantID, mode string) (string, error) {
	if mode == ModeTenant {
		return mode, nil
	}
	asks := m.remotePolicy().Active()
	if !asks {
		var err error
		if asks, err = m.orgAsks(ctx, tenantID); err != nil || !asks {
			return mode, err
		}
	}
	if u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID); err != nil || u.RemoteExempt { // the creator, by id
		return mode, err
	}
	rule, err := m.ModeRule(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if slices.Contains(rule.Allowed, ModeTenant) && !slices.Contains(rule.Missing, ModeTenant) {
		return ModeTenant, nil
	}
	if mode == ModeSite && slices.Contains(rule.Allowed, ModeServer) {
		return ModeServer, nil
	}
	return mode, nil
}

// resolveFor is ResolveMode for the tenant the creator belongs to, which it
// returns: the space is made in it.
func (m *Manager) resolveFor(ctx context.Context, userID, asked string, hasRemote bool) (string, error) {
	tenant, _, err := m.resolveForMode(ctx, userID, asked, hasRemote)
	return tenant, err
}

// resolveForMode is resolveFor that also returns the mode decided.
func (m *Manager) resolveForMode(ctx context.Context, userID, asked string, hasRemote bool) (string, string, error) {
	if m.single != nil {
		return "", "", nil
	}
	if _, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID); err != nil { // the creator, by id
		return "", "", err
	}
	tenant, err := m.opt.Store.PrimaryTenant(ctx, userID, authz.TenantSpacesCreate)
	if err != nil {
		return "", "", err
	}
	mode, err := m.ResolveMode(ctx, userID, tenant, asked, hasRemote)
	return tenant, mode, err
}

func modeWords(mode string) string {
	switch mode {
	case ModeServer:
		return "only on the server"
	case ModeOwn:
		return "at a remote of its own"
	case ModeSite:
		return "in the site's storage organization"
	}
	return "at the organization's storage target"
}

// CheckPartial refuses connecting a space of the tenant to a host that cannot
// sync partially while the tenant's storage.partial.unsupported is "refuse"
// (409 partial_unsupported). It is for a new connection only: a space that is
// connected already is not looked at again. A host not detected yet
// ("unknown") is let through; the detection of 3.5 fills it in as the provider
// is used.
func (m *Manager) CheckPartial(ctx context.Context, tenantID, provider string) error {
	if m.single != nil || provider == "" || provider == store.ProviderGit {
		return nil
	}
	p, ok := m.opt.Connections.Get(provider)
	if !ok {
		return nil
	}
	return m.checkPartialOf(ctx, tenantID, p.Descriptor())
}

// CheckPartialHost is CheckPartial for a remote given as a plain address: what
// is remembered of its host applies (remote_hosts), and, when the host is one of
// a provider's (compared as host names, in lower case, without a trailing dot
// and in the form of IDNA's ASCII), that provider's detection, so an address
// cannot get round the policy.
func (m *Manager) CheckPartialHost(ctx context.Context, tenantID string, remote gitstore.Remote) error {
	if m.single != nil || remote.Host == "" {
		return nil
	}
	want := normHost(remote.Host)
	for _, p := range m.opt.Connections.List() {
		if d := p.Descriptor(); d.Host != "" && d.ID != connections.GitID && normHost(d.Host) == want {
			if err := m.checkPartialOf(ctx, tenantID, d); err != nil {
				return err
			}
		}
	}
	key := remotehosts.Key(remote.URL)
	if m.hostBook().State(ctx, key) != remotehosts.No {
		return nil
	}
	if refuses, err := m.refusesPartial(ctx, tenantID); err != nil || !refuses {
		return err
	}
	return &PartialUnsupportedError{Host: key, Provider: store.ProviderGit}
}

// refusesPartial is whether the tenant's storage.partial.unsupported forbids
// keeping a whole copy of a repository on a host that cannot filter.
func (m *Manager) refusesPartial(ctx context.Context, tenantID string) (bool, error) {
	// While spaces are asked for a repository of their own there is no way back
	// from a host that would fill the server with whole copies.
	if m.single == nil && m.remotePolicy().Active() {
		return true, nil
	}
	if asks, err := m.orgAsks(ctx, tenantID); err != nil || asks {
		return asks, err
	}
	m.initStorage(ctx)
	e, err := m.st.set.Get(ctx, tenantID, settings.StoragePartialUnsupported)
	if err != nil {
		return false, err
	}
	v, _ := e.Value.(string)
	return v == "refuse", nil
}

// normHost is a host name in one form for comparing: no port, lower case, no
// trailing dot, internationalised names as ASCII.
func normHost(h string) string {
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
	if a, err := idna.Lookup.ToASCII(h); err == nil {
		return a
	}
	return h
}

func (m *Manager) checkPartialOf(ctx context.Context, tenantID string, d connections.Descriptor) error {
	if d.Capabilities.PartialSync != "no" {
		return nil
	}
	if refuses, err := m.refusesPartial(ctx, tenantID); err != nil || !refuses {
		return err
	}
	return &PartialUnsupportedError{Host: d.Host, Provider: d.ID}
}
