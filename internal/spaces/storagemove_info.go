package spaces

import (
	"context"
	"errors"

	"petalbook.app/server/internal/store"
)

// MemberRole is the role the person holds in the space as a member (perm.Owner
// when they hold the owner role itself, whether directly or through a group),
// from their cached list; ok is false for one who is no member.
func (m *Manager) MemberRole(ctx context.Context, userID, spaceID string) (string, bool) {
	role, ok, _ := m.RoleIn(ctx, userID, spaceID)
	return role, ok
}

// RoleIn is MemberRole for a caller that must tell a role that could not be
// read from none.
func (m *Manager) RoleIn(ctx context.Context, userID, spaceID string) (string, bool, error) {
	if m.single != nil {
		return "", false, nil
	}
	cells, err := m.cellsOf(ctx, userID)
	if err != nil {
		return "", false, err
	}
	cl, ok := findCell(cells, spaceID)
	if !ok {
		return "", false, nil
	}
	mt, err := m.metaFor(ctx, spaceID)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return m.cellInfo(cl, mt).Role, true, nil
}

// EffectiveStorage is where a new space of the tenant would be made: its mode
// and, for "tenant" and "site", the storage target in use. Usable is false when
// the mode is "tenant" (or "site") and there is no target that works (nothing
// can be moved to a place that is not there).
type EffectiveStorage struct {
	Mode, Target string
	Usable       bool
}

// EffectiveStorage reads it: one cached settings lookup and, for "tenant", one
// indexed query.
func (m *Manager) EffectiveStorage(ctx context.Context, tenantID string) (EffectiveStorage, error) {
	if m.single != nil {
		return EffectiveStorage{Mode: ModeServer, Usable: true}, nil
	}
	m.initStorage(ctx)
	r, err := m.st.set.StorageModeRule(ctx, tenantID)
	if err != nil {
		return EffectiveStorage{}, err
	}
	out := EffectiveStorage{Mode: r.Default, Usable: true}
	if r.Default == ModeTenant || r.Default == ModeSite {
		owner := tenantID
		if r.Default == ModeSite {
			owner = store.SiteOwner
		}
		t, err := store.InUseStorageTarget(ctx, m.opt.Store.Q(), owner)
		switch {
		case errors.Is(err, store.ErrNotFound):
			out.Usable = false
		case err != nil:
			return out, err
		default:
			out.Target, out.Usable = t.ID, t.State != store.TargetBroken
		}
	}
	return out, nil
}
