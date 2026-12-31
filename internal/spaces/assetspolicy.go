package spaces

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// AssetsPolicy is where the attachments of a new space on a provider go, as the
// layered settings of the space's tenant leave it (settings.AssetsRule).
type AssetsPolicy struct {
	// Default is what a request that does not say gets: "space" (the space's own
	// repository) or "repository" (<name>-assets).
	Default string
	// Allowed is what the owner may ask for.
	Allowed []string
	// Locked is true when a lock, not a restriction, leaves the owner no choice.
	Locked bool
}

// defaultAssetsPolicy is what a manager with no settings (tests, the commands)
// applies: separate, and the owner may choose either.
var defaultAssetsPolicy = AssetsPolicy{Default: "repository", Allowed: []string{"space", "repository", "bucket"}}

// SetAssetsPolicy installs how the settings of a tenant decide where
// attachments go. Call it before serving.
func (m *Manager) SetAssetsPolicy(f func(ctx context.Context, tenantID string) (AssetsPolicy, error)) {
	m.assetsPolicy = f
}

func (m *Manager) assetsPolicyOf(ctx context.Context, tenantID string) (AssetsPolicy, error) {
	if m.assetsPolicy == nil {
		return defaultAssetsPolicy, nil
	}
	return m.assetsPolicy(ctx, tenantID)
}

// check refuses an ask for attachments at where when the settings do not leave
// it to the owner: setting_locked under a lock, setting_restricted otherwise.
func (p AssetsPolicy) check(where string) error {
	if slices.Contains(p.Allowed, where) {
		return nil
	}
	if p.Locked {
		return &settings.Error{Code: settings.CodeLocked, Msg: "Where attachments go is set by the administrators (" + p.Default + ")."}
	}
	return &settings.Error{Code: settings.CodeRestricted, Msg: "The administrators do not allow attachments " + where + "."}
}

// under is the policy for a space that is asked for its attachments: a
// repository, or the space's own files when its notes are in a repository of its
// own, and never the bucket. storage.assets keeps the choice of default.
func (p AssetsPolicy) under(ownNotes bool) AssetsPolicy {
	allowed := []string{}
	for _, a := range p.Allowed {
		if a == "repository" || a == "space" && ownNotes {
			allowed = append(allowed, a)
		}
	}
	if len(allowed) == 0 {
		allowed = []string{"repository"}
	}
	p.Allowed = allowed
	if !slices.Contains(allowed, p.Default) {
		p.Default = allowed[0]
		if slices.Contains(allowed, "repository") {
			p.Default = "repository"
		}
	}
	return p
}

// assetsPolicyForSpace is where the attachments of an existing space may go:
// what the settings leave, narrowed while the space is asked. ownNotes says that
// its notes are, or are going to be, in a repository of its own.
func (m *Manager) assetsPolicyForSpace(ctx context.Context, id, tenantID string, ownNotes bool) (AssetsPolicy, error) {
	pol, err := m.assetsPolicyOf(ctx, tenantID)
	if err != nil || m.single != nil {
		return pol, err
	}
	f, err := m.attachmentsFacts(ctx, id)
	if err != nil || f.Exempt || f.OwnerExempt {
		return pol, err
	}
	f.Assets.Has = true // the first attachment is asked about as any other
	if p := m.attachmentsPolicy(); p.Active() && p.AsksAssets(f) {
		return pol.under(ownNotes), nil
	}
	if !f.Personal {
		if org, err := m.orgAsksAssets(ctx, tenantID); err != nil || org {
			return pol.under(ownNotes), err
		}
	}
	return pol, nil
}

// assetsPolicyForNew is assetsPolicyForSpace for a space that userID is making.
func (m *Manager) assetsPolicyForNew(ctx context.Context, userID, tenantID string, ownNotes bool) (AssetsPolicy, error) {
	pol, err := m.assetsPolicyOf(ctx, tenantID)
	if err != nil || m.single != nil {
		return pol, err
	}
	if to, err := m.AttachmentsGoToBucket(ctx, userID); err != nil {
		return pol, err
	} else if to && !pol.Locked {
		pol.Default = "bucket"
		if !slices.Contains(pol.Allowed, "bucket") {
			pol.Allowed = append(slices.Clone(pol.Allowed), "bucket")
		}
		return pol, nil
	}
	asked := m.attachmentsPolicy().Active()
	if !asked {
		if asked, err = m.orgAsksAssets(ctx, tenantID); err != nil || !asked {
			return pol, err
		}
	}
	if u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID); err != nil || u.RemoteExempt { // the creator, by id
		return pol, err
	}
	return pol.under(ownNotes), nil
}

// attachmentsBelongInBucket is whether the site keeps the attachments apart at
// off while it asks the notes into repositories of their own.
func (m *Manager) attachmentsBelongInBucket() bool {
	s := m.Storage()
	return s.Assets.Separate && s.Assets.Scope == LevelOff && AsksLevel(s.Remotes.Scope)
}

// AttachmentsGoToBucket is whether the bucket is where the attachments of a space
// that userID is making with a repository of its own go by default.
func (m *Manager) AttachmentsGoToBucket(ctx context.Context, userID string) (bool, error) {
	if m.single != nil || !m.attachmentsBelongInBucket() {
		return false, nil
	}
	u, err := store.GetUser(ctx, m.opt.Store.Q(), store.AllTenants(), userID) // the creator, by id
	if err != nil {
		return false, err
	}
	return !u.RemoteExempt, nil
}

// withoutSecondRepo reports whether a failure to have an attachment repository
// is one the space can do without: the provider refused or cannot reach it. Not
// a wait or a failure of the provider itself, which are tried again later.
func withoutSecondRepo(err error) bool {
	var ce *connections.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Code {
	case connections.CodeNameTaken, connections.CodeRefused, connections.CodeOwnerNotAllowed, connections.CodeMissingPermission,
		connections.CodeRepoNotInInstall, connections.CodeForbidden, connections.CodeNotFound:
		return true
	}
	return false
}
