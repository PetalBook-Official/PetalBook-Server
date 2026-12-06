package spaces

// Spaces stored in the site's storage organisation (3.6, docs/api.md "The
// site's storage organisation"): mode "site". A space made there, or moved
// there, has its repository (and its attachment repository) in the one GitHub
// organisation the site's administrators set as the storage target of the site,
// named after its owner and itself, private, described and given the topic
// petalbook. This file is the making of such a space and the checks of moving
// one in; sitedelete.go is what the server does with the repositories when the
// space goes (it manages that organisation, unlike a tenant's), and
// siterebuild.go the rebuilding of spaces from the organisation.

import (
	"context"
	"errors"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// siteTarget is the site's storage target in use, when it can make spaces:
// ErrNoSiteStorage when there is none or its check failed.
func (m *Manager) siteTarget(ctx context.Context) (*store.StorageTarget, error) {
	t, err := store.InUseStorageTarget(ctx, m.opt.Store.Q(), store.SiteOwner)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.State == store.TargetBroken) {
		return nil, ErrNoSiteStorage
	}
	if err != nil {
		return nil, err
	}
	if t.ProviderID != store.ProviderGitHub {
		return nil, &TargetError{Reason: "unsupported_provider", Err: errors.New("this server cannot make repositories at a " + t.ProviderID + " target")}
	}
	return t, nil
}

// siteOwner is whose name starts the names of a space's repositories: the
// tenant's slug and id, and for a space of the default tenant (nobody's
// organisation) the username and id of the person whose it is.
func (m *Manager) siteOwner(ctx context.Context, tenantID, personID string) (slug, id string, err error) {
	q := m.opt.Store.Q()
	if tenantID == store.DefaultTenantID {
		u, err := store.GetUser(ctx, q, store.AllTenants(), personID) // by id: the creator or the first owner
		if err != nil {
			return "", "", err
		}
		return u.Username, u.ID, nil
	}
	t, err := store.GetTenant(ctx, q, tenantID)
	if err != nil {
		return "", "", err
	}
	return t.Slug, t.ID, nil
}

// siteAtTarget is the creation at the site's target for a space of the tenant
// that belongs to the person (the creator, or the first owner of a space that
// moves in). actor is whose token plan it is (the person who asked).
func (m *Manager) siteAtTarget(ctx context.Context, t *store.StorageTarget, tenantID, personID, actor string) (*atTarget, error) {
	slug, id, err := m.siteOwner(ctx, tenantID, personID)
	if err != nil {
		return nil, err
	}
	return &atTarget{t: *t, plan: &connections.Plan{Owner: t.Namespace, Org: t.Namespace, Via: connections.ViaApp, UserID: actor, InstallationID: t.InstallationID},
		site: true, ownerSlug: slug, ownerID: id}, nil
}

// createAtSite makes a space of the tenant together with its repositories in
// the site's organisation: the order and the guarantees are createAtTarget's (the
// space is never visible unless every step worked, and a repository the request
// made and a failure left empty is deleted again).
func (m *Manager) createAtSite(ctx context.Context, userID, tenantID, name, inbox string) (Info, error) {
	t, err := m.siteTarget(ctx)
	if err != nil {
		return Info{}, err
	}
	gh, err := m.provider(t.ProviderID)
	if err != nil {
		return Info{}, &TargetError{Reason: connections.CodeNotConfigured, Err: err}
	}
	if err := m.CheckNewSpace(ctx, userID, CredConnection, t.ProviderID); err != nil {
		return Info{}, err
	}
	if err := m.hostAllowed(gh); err != nil {
		return Info{}, err
	}
	tgt, err := m.siteAtTarget(ctx, t, tenantID, userID, userID)
	if err != nil {
		return Info{}, err
	}
	g := SyncCreate{Provider: t.ProviderID, Owner: t.Namespace, Private: true, Create: true, Mode: ModeSite, Assets: &SyncAssets{Default: true}}
	in, err := m.createWithRepo(ctx, repoCreate{userID: userID, name: name, inbox: inbox, g: g, gh: gh, assetsName: "-", tgt: tgt})
	return in, targetFailure(err)
}

// checkBytesRoom refuses (409 quota_exceeded) bytes that would bring the
// tenant over what it may store.
func (m *Manager) checkBytesRoom(ctx context.Context, tenantID string, size int64) error {
	m.initStorage(ctx)
	tl, ok := m.st.set.LimitOf(ctx, tenantID, settings.QuotaBytes)
	if !ok {
		return nil
	}
	u, err := store.GetUsage(ctx, m.opt.Store.Q(), store.UsageTenant, tenantID)
	if err != nil {
		return err
	}
	if u.Bytes+size > tl {
		return &QuotaError{Quota: "bytes", Limit: tl, Used: u.Bytes, Tenant: true}
	}
	return nil
}

// checkSiteQuota is the check a move into the site's organisation starts with
// (docs/api.md: "the quota is checked first"): what a space has there is
// counted, with the size the provider reports, and only what is stored with us
// counts. A space that is counted already (on the server, or in the organisation
// at another target) adds nothing; one that was the person's or the tenant's
// own is counted from now, at the size last measured (measured now when it
// never was).
func (m *Manager) checkSiteQuota(ctx context.Context, id string, row store.AdminSpace, from string) error {
	if from == ModeServer || from == ModeSite {
		return nil
	}
	var size int64
	if row.SizeBytes != nil {
		size = *row.SizeBytes
	} else if n, _, err := m.Resize(ctx, store.AllTenants(), id); err == nil {
		size = n
	}
	return m.checkBytesRoom(ctx, row.TenantID, size)
}

// identityWriter is the engine's call that fills .petalbook/space.yml in with the
// space's id and tenant, for a space that was not made in the site's
// organisation (docs/api.md "The repository knows its space"). The engine writes
// both when it makes the file, so a space made in "site" mode has them from the
// start (see stage); it has no call yet to add them to a file that exists, so a
// space that moves in is recognised again by its repository's description and
// topic alone until it has (the rebuild reads the description when the file has
// no id). The move asks for the call by its shape, and uses it when it is there.
type identityWriter interface {
	SetIdentity(by space.Author, id space.Identity) error
}

// recordSiteIdentity writes the identity into the space of a move into the
// site's organisation, when the engine can; false when it cannot.
func (m *Manager) recordSiteIdentity(sp *space.Space, spaceID, tenantID string) bool {
	w, ok := any(sp).(identityWriter)
	if !ok {
		return false
	}
	svc := m.serviceIdentity()
	if err := w.SetIdentity(space.Author{Name: svc.Name, Email: svc.Email}, space.Identity{SpaceID: spaceID, TenantID: tenantID}); err != nil {
		m.log.Warn("could not write a space's identity into its space.yml", "space", spaceID, "error", err)
		return false
	}
	return true
}
