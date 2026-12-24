package spaces

// Moving a space to another organisation (5.14 part 3, docs/api.md "Moving
// spaces and organisations"): the plan (what a move would do, with nothing
// done), and the move itself, whose database part is one transaction
// (store.MoveSpaceTenant) so a space is never in two tenants or in none. What
// follows it (publishing turned off, the webhook made again, a storage move)
// is done by the caller's job from the state the rows are in, and may be done
// again after a crash.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// ErrMoveSameTenant: the space is in the tenant already (409 conflict).
var ErrMoveSameTenant = errors.New("the space is in that organization already")

// TenantMovePlan is what moving a space to a tenant would do.
type TenantMovePlan struct {
	SpaceID, Name string
	From, To      string
	Preview       store.SpaceMovePreview
	// Bytes and Pages are what the space counts for the target's quotas.
	Bytes, Pages int64
	// Storage says whether the space's storage mode is not one the target allows
	// (or is at the source's own storage target), and where the move would put it
	// (To "" with Blocked: there is no place that works).
	Storage StorageNeed
	// Quota is the refusal the move would meet (nil: it fits).
	Quota *QuotaError
	// Publishing is what the move turns off.
	PublishSite, PublishGithub bool
	PublishSlug                string
	// Access is the space's stored organisation access, which the move ends.
	Access settings.Access
}

// StorageNeed is whether a moved space's files must move to another storage place.
type StorageNeed struct {
	Needed  bool
	From    string
	To      string
	Blocked bool
}

// TenantRoom refuses (a QuotaError that is Incoming) what a move would add to a
// tenant over its totals: spaces, bytes or pages. Nothing is counted for a total
// that has no limit. The usage row of the tenant is one read.
func (m *Manager) TenantRoom(ctx context.Context, tenant string, spaces, bytes, pages int64) *QuotaError {
	m.initStorage(ctx)
	u, err := store.GetUsage(ctx, m.opt.Store.Q(), store.UsageTenant, tenant)
	if err != nil {
		return nil
	}
	for _, c := range []struct {
		key, name   string
		used, delta int64
	}{{settings.QuotaSpaces, "spaces", u.Spaces, spaces}, {settings.QuotaBytes, "bytes", u.Bytes, bytes}, {settings.QuotaPages, "pages", u.Pages, pages}} {
		lim, ok := m.st.set.LimitOf(ctx, tenant, c.key)
		if ok && lim > 0 && c.delta > 0 && c.used+c.delta > lim {
			return &QuotaError{Quota: c.name, Limit: lim, Used: c.used, Tenant: true, Incoming: true}
		}
	}
	return nil
}

// storageNeed decides whether a space in the storage mode `mode`, moved to the
// tenant, must move its files, and where to.
func (m *Manager) storageNeed(ctx context.Context, mode, to string) (StorageNeed, error) {
	need := StorageNeed{From: mode}
	rule, err := m.ModeRule(ctx, to)
	if err != nil {
		return need, err
	}
	// A space at the old organisation's own storage target is never at the new one's.
	if mode != ModeTenant && slices.Contains(rule.Allowed, mode) {
		return need, nil
	}
	need.Needed = true
	eff, err := m.EffectiveStorage(ctx, to)
	if err != nil {
		return need, err
	}
	for _, cand := range []string{eff.Mode, ModeServer} {
		if cand == ModeOwn || !slices.Contains(rule.Allowed, cand) {
			continue
		}
		if cand == eff.Mode && !eff.Usable {
			continue
		}
		if cand == ModeSite && slices.Contains(rule.Missing, ModeSite) || cand == ModeTenant && slices.Contains(rule.Missing, ModeTenant) {
			continue
		}
		need.To = cand
		return need, nil
	}
	need.Blocked = true
	return need, nil
}

// PlanTenantMove works out what moving the space to the tenant would do, with
// nothing done: ErrNotFound, ErrPersonalSpace, ErrMoveSameTenant and, for an
// owner who is not a person of the target, store.ErrMoveOwnerNotMember.
func (m *Manager) PlanTenantMove(ctx context.Context, id, to, owner string) (*TenantMovePlan, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id) // the caller has judged who may move it
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if row.Personal {
		return nil, ErrPersonalSpace
	}
	if row.TenantID == to {
		return nil, ErrMoveSameTenant
	}
	if owner != "" {
		ok, err := store.IsTenantPerson(ctx, q, to, owner)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, store.ErrMoveOwnerNotMember
		}
	}
	pv, err := store.PreviewSpaceMove(ctx, q, id, to, owner, false)
	if err != nil {
		return nil, err
	}
	pl := &TenantMovePlan{SpaceID: id, Name: row.Name, From: row.TenantID, To: to, Preview: pv, Access: accessOfRole(row.OrgRole)}
	if err := q.QueryRow(ctx, `SELECT usage_bytes, page_count FROM spaces WHERE id = ?`, id).Scan(&pl.Bytes, &pl.Pages); err != nil {
		return nil, err
	}
	mode, _, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if pl.Storage, err = m.storageNeed(ctx, mode, to); err != nil {
		return nil, err
	}
	pl.Quota = m.TenantRoom(ctx, to, 1, pl.Bytes, pl.Pages)
	if p, err := store.GetPublish(ctx, q, id); err == nil {
		pl.PublishSite, pl.PublishSlug, pl.PublishGithub = p.Site && p.Slug != "", p.Slug, p.Github.On()
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return pl, nil
}

// TenantMove is a move of a space to a tenant for MoveToTenant.
type TenantMove struct {
	SpaceID, From, To string
	Owner             string
	KeepGroups        bool
	// Job is the job that moves the space: the move records in its transaction
	// that the follow-up steps are still to do (store.AfterMoveDone ends that).
	Job string
	// InTx, when set, runs in the transaction of the move once the space has moved
	// (not for one that was in the target already): the audit row and the notices
	// that tell of it are written there, so they exist exactly when the move does.
	InTx func(ctx context.Context, q store.Q, moved *store.SpaceMoved) error
}

// MoveToTenant moves the space: it is closed (committing what it holds) and kept
// from opening for the moment, the rows are changed in one transaction, and the
// people it concerns have their lists read again. A space that is in the target
// already is left alone (Already), so a move taken up again after a crash
// finishes. store.ErrMoveStale when it is in neither tenant; ErrBusy when it
// could not be closed.
func (m *Manager) MoveToTenant(ctx context.Context, mv TenantMove) (*store.SpaceMoved, error) {
	if m.single != nil {
		return nil, ErrNotFound
	}
	if err := m.loadDisabled(ctx); err != nil {
		return nil, err
	}
	m.adminMu.Lock()
	defer m.adminMu.Unlock()
	if err := m.moveHook(ctx, mv.SpaceID, "tenant:before"); err != nil {
		return nil, err
	}
	// A merge comes here without the space's job lock. A connection is for the
	// organisation the space was in when it was asked for: one that waits would
	// fail for the move. One that runs holds the space, which does not close.
	row, err := store.GetAdminSpace(ctx, m.opt.Store.Q(), store.AllTenants(), mv.SpaceID) // the space being moved, by id
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err == nil && row.TenantID == mv.From {
		j, err := store.LastJobOf(ctx, m.opt.Store.Q(), store.JobRemoteConnect, mv.SpaceID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil && j.State == store.JobQueued {
			return nil, fmt.Errorf("%w: it is being connected to a repository; wait for that to end", ErrMoveBusy)
		}
		if err := m.refuseWhileMoveWaits(ctx, mv.SpaceID, mv.Job); err != nil {
			return nil, err
		}
	}
	was := m.markDisabled(mv.SpaceID, true)
	defer m.markDisabled(mv.SpaceID, was)
	if err := m.evict(ctx, mv.SpaceID); err != nil {
		return nil, fmt.Errorf("the space could not be closed for the move: %w", err)
	}
	// Who added it loses it from their list: their lists are read again.
	adders, err := store.SpaceAdders(ctx, m.opt.Store.Q(), mv.SpaceID)
	if err != nil {
		return nil, err
	}
	var moved store.SpaceMoved
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		moved, err = store.MoveSpaceTenant(ctx, q, store.SpaceMove{Space: mv.SpaceID, From: mv.From, To: mv.To, Owner: mv.Owner, KeepGroups: mv.KeepGroups, Job: mv.Job, Now: m.opt.Now()})
		if err != nil || moved.Already || mv.InTx == nil {
			return err
		}
		return mv.InTx(ctx, q, &moved)
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !moved.Already {
		ids := append([]string{mv.Owner}, moved.Kept...)
		for _, r := range moved.Removed {
			ids = append(ids, r.ID)
		}
		m.MembershipChanged(append(ids, adders...)...)
		m.spaceChanged(mv.SpaceID)
	}
	m.refreshOpen(ctx, mv.SpaceID)
	if err := m.moveHook(ctx, mv.SpaceID, "tenant:switched"); err != nil {
		return &moved, err
	}
	return &moved, nil
}

// StoragePlanAfter is what a space already in its tenant needs of a storage move
// (the same decision as the plan's, from the rows now); To is "" when none.
func (m *Manager) StoragePlanAfter(ctx context.Context, id string) (StorageNeed, error) {
	q := m.opt.Store.Q()
	row, err := store.GetAdminSpace(ctx, q, store.AllTenants(), id)
	if err != nil {
		return StorageNeed{}, err
	}
	mode, target, err := store.GetSpaceMode(ctx, q, id)
	if err != nil {
		return StorageNeed{}, err
	}
	need, err := m.storageNeed(ctx, mode, row.TenantID)
	if err != nil || !need.Needed {
		return need, err
	}
	// A "tenant" space already at the target's own storage target (a storage move done
	// before a crash) needs nothing more.
	if mode == ModeTenant {
		if t, err := store.InUseStorageTarget(ctx, q, row.TenantID); err == nil && t.ID == target {
			need.Needed = false
		}
	}
	return need, nil
}

// RefreshPush makes the webhook of the space's remote again when the address it
// was made for is not the one its organisation has now (the moved space's
// hook_url is on the old organisation's host). A space with no remote, or one
// whose hook is right, is left alone.
func (m *Manager) RefreshPush(ctx context.Context, id string) {
	r, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil || !r.Connected() {
		return
	}
	m.ensureHook(ctx, r, false)
}

// SpaceLock is the lock key of the jobs that change where a space is or where
// its files are: one at a time for a space.
func SpaceLock(id string) string { return spaceLock(id) }

// MoveStep runs the crash hook of the moves between organisations at a named step
// (tests): an error from it ends the caller as a crash would.
func (m *Manager) MoveStep(ctx context.Context, id, step string) error {
	return m.moveHook(ctx, id, step)
}
