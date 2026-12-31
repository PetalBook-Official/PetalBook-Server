package spaces

// Moving the attachments of a space back to the server (docs/api.md "POST
// …/remote/assets/move-back"): who may ask, and what is refused. Those of an attachment
// repository come to the server's disk (disk_back.go), those of the site's bucket into the
// space (bucket_move.go).

import (
	"context"
	"errors"
	"slices"

	"petalbook.app/server/internal/store"
)

// startGroup is how many files are fetched at once before the size of any is
// known; the next groups are sized to hold about backGroupBytes.
const (
	startGroup     = 16
	maxGroup       = 256
	backGroupBytes = 256 << 20
)

func (m *Manager) setBacking(id, phase string) {
	m.AssetCache()
	m.as.mu.Lock()
	m.as.backing[id] = true
	m.as.phase[id] = phase
	m.as.mu.Unlock()
}

func (m *Manager) clearBacking(id string) {
	m.AssetCache()
	m.as.mu.Lock()
	delete(m.as.backing, id)
	delete(m.as.phase, id)
	m.as.mu.Unlock()
}

// backingNow reports whether a move back of the space's attachments is queued
// or running here.
func (m *Manager) backingNow(id string) bool {
	m.AssetCache()
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	return m.as.backing[id]
}

// StartMoveBack starts moving the attachments of the attachment repository
// back to the server's disk, as a job made by the given person. started is
// false (and nothing is done) when there is nothing to move: the space has
// moved them back already, or nothing has gone to the repository and it holds
// no files.
func (m *Manager) StartMoveBack(ctx context.Context, h *Handle, byID, byName string, opts ...MoveOption) (v *AssetsView, started bool, err error) {
	if m.single != nil {
		return nil, false, ErrNotFound
	}
	r := m.runner()
	if r == nil {
		return nil, false, errors.New("the server runs no jobs")
	}
	id := h.Info.ID
	if on, err := m.onDisk(ctx, id); err != nil {
		return nil, false, err
	} else if on {
		// They came back already, or were never away.
		if row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets); err == nil && row.MovedBack() {
			return m.assetsView(ctx, h, row), false, nil
		}
		return nil, false, m.refuseOnDisk(ctx, id)
	}
	if sb, err := m.bucketActive(ctx, id); err != nil {
		return nil, false, err
	} else if sb != nil {
		return m.startMoveBackBucket(ctx, h, sb, byID, byName, opts...)
	}
	if err := m.refuseWhileMoving(id); err != nil {
		return nil, false, err
	}
	lk := m.remoteLock(id)
	lk.Lock()
	defer lk.Unlock()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if errors.Is(err, store.ErrNotFound) || (err == nil && row.URL == "") {
		if sb, err := m.bucketPlacement(ctx, id); err != nil {
			return nil, false, err
		} else if sb != nil {
			return m.bucketView2(ctx, sb), false, nil // moved back from the bucket already
		}
		return nil, false, ErrNoAssets
	}
	if err != nil {
		return nil, false, err
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), store.AllTenants(), id)
	if err != nil {
		return nil, false, err
	}
	if !row.MovedBack() {
		if err := m.checkAttachmentsOneWay(ctx, id); err != nil {
			return nil, false, err
		}
	}
	pol, err := m.assetsPolicyOf(ctx, sp.TenantID)
	if err != nil {
		return nil, false, err
	}
	if !slices.Contains(pol.Allowed, "space") {
		return nil, false, ErrAssetsLocked
	}
	if m.moveActive(ctx, row) {
		return nil, false, assetsConflict("The attachments are being moved already.")
	}
	// The job of this move takes the place of the one that tells.
	if err := m.settleMove(ctx, h.Space, row); err != nil {
		return nil, false, err
	}
	if row.MovedBack() {
		return m.assetsView(ctx, h, row), false, nil
	}
	repo, _, err := m.assetRepo(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if repo == nil {
		return nil, false, ErrNoAssets
	}
	if _, _, err := repo.Refresh(ctx, true); err != nil {
		return nil, false, err
	}
	if row.Used == store.AssetsUnused && repo.Count() == 0 {
		return m.assetsView(ctx, h, row), false, nil
	}
	if err := m.startMoveBackDisk(ctx, sp.TenantID, row, repo, byID, byName, opts...); err != nil {
		return nil, false, err
	}
	return m.assetsView(ctx, h, row), true, nil
}
