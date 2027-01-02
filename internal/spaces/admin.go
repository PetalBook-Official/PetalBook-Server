package spaces

// What an administrator may do to a space they are not a member of: switch it
// off, hand it to someone else, delete it (into the recycle bin, see
// recycle.go). None of these opens the space for its content, and none deletes
// a file.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"petalbook.app/core/engine/page"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// DataDir is where spaces, their caches and the recycle bin live.
func (m *Manager) DataDir() string { return m.opt.DataDir }

// loadDisabled reads the ids of the disabled spaces once. After that the set is
// kept up to date by SetDisabled, and checking a space costs a map lookup.
func (m *Manager) loadDisabled(ctx context.Context) error {
	m.mu.Lock()
	loaded := m.disabled != nil
	m.mu.Unlock()
	if loaded || m.single != nil {
		return nil
	}
	set, err := store.DisabledSpaces(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	m.mu.Lock()
	if m.disabled == nil {
		m.disabled = set
	}
	m.mu.Unlock()
	return nil
}

// markDisabled changes the in-memory flag, and reports what it was. The set
// must have been loaded.
func (m *Manager) markDisabled(id string, on bool) (was bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	was = m.disabled[id]
	if on {
		m.disabled[id] = true
	} else {
		delete(m.disabled, id)
	}
	return was
}

// adminSpace checks the id and reads the space's row, for the administration
// calls: ErrNotFound for anything that is not a space.
func (m *Manager) adminSpace(ctx context.Context, sc store.Scope, id string) (*store.SpaceInfo, error) {
	if m.single != nil || !page.ValidID(id) {
		return nil, ErrNotFound
	}
	sp, err := store.GetSpace(ctx, m.opt.Store.Q(), sc, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	return sp, err
}

// SyncOf is the sync state of each of the spaces ("local" or the state of the
// remote), read from what the manager already knows: no space is opened.
func (m *Manager) SyncOf(ctx context.Context, ids []string) []string {
	if m.single != nil {
		out := make([]string, len(ids))
		for i := range out {
			out[i] = "local"
		}
		return out
	}
	states := m.syncStates(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = "local"
		if st, ok := states[id]; ok {
			out[i] = st
		}
	}
	return out
}

// evict flushes and closes the space if it is open, waiting up to CloseWait
// for requests that still hold it. The caller has made sure nothing new can
// take hold of it (the space is marked disabled). ErrBusy when holders did not
// let go in time; an error when pending changes could not be committed, in
// which case the space stays open.
func (m *Manager) evict(ctx context.Context, id string) error {
	deadline := time.Now().Add(m.opt.CloseWait)
	for {
		m.mu.Lock()
		e := m.open[id]
		if e == nil {
			m.mu.Unlock()
			return nil
		}
		if c := e.closing; c != nil {
			m.mu.Unlock()
			select {
			case <-c:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if e.refs > 0 || e.sp == nil {
			m.mu.Unlock()
			if time.Now().After(deadline) {
				return ErrBusy
			}
			select {
			case <-time.After(10 * time.Millisecond):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		e.refs++ // pinned while it is flushed, as closeIdle expects
		m.mu.Unlock()
		if !m.closeIdle(id, e) {
			return fmt.Errorf("the pending changes of the space could not be committed: %w", ErrBusy)
		}
	}
}

// SetDisabled switches a space off or on. A disabled space stays in its
// members' lists (with Disabled set) but cannot be opened by anyone. Disabling
// closes it if it is open, after committing what it holds; if requests still
// use it when CloseWait is over it is left to the next trim, which closes a
// disabled space as soon as nobody holds it, and nothing new can start using it.
// layer is whose decision it is (store.SetSpaceDisabled).
func (m *Manager) SetDisabled(ctx context.Context, sc store.Scope, id string, disabled bool, layer string) error {
	if _, err := m.adminSpace(ctx, sc, id); err != nil {
		return err
	}
	if err := m.loadDisabled(ctx); err != nil {
		return err
	}
	m.adminMu.Lock()
	defer m.adminMu.Unlock()
	if err := store.SetSpaceDisabled(ctx, m.opt.Store.Q(), sc, id, disabled, layer); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	m.markDisabled(id, disabled)
	if disabled {
		m.guests.settle(id)
		m.cancelConnect(ctx, id, false)
		m.cancelWaitingMove(ctx, id)
		if err := m.evict(ctx, id); err != nil {
			m.log.Warn("a disabled space is still open; it is closed when its last request is done", "space", id, "error", err)
		}
	}
	return nil
}

// Transfer makes the user the owner of the space and every other owner an
// editor. The user must exist and be enabled; a member keeps nothing else
// changed, and a user who was not a member becomes one. A personal space
// belongs to its person and cannot be transferred. The Git author of later
// commits becomes the new owner, in the space if it is open now.
func (m *Manager) Transfer(ctx context.Context, sc store.Scope, id, userID string) (*Transferred, error) {
	return m.transfer(ctx, sc, id, userID, false)
}

// TakeOver makes by the owner of the space, as Transfer does: the explicit
// takeover (3.6). Who holds tenant.spaces.takeover across the site (a site
// administrator) may take over a space of any tenant (and becomes its member,
// the one membership across tenants); anyone else only one of their own
// tenant. A personal space never.
func (m *Manager) TakeOver(ctx context.Context, sc store.Scope, id string, by store.User, access authz.Subject) (*Transferred, error) {
	return m.transfer(ctx, sc, id, by.ID, access.SiteWide(authz.TenantSpacesTakeover))
}

func (m *Manager) transfer(ctx context.Context, sc store.Scope, id, userID string, siteAdmin bool) (*Transferred, error) {
	sp, err := m.adminSpace(ctx, sc, id)
	if err != nil {
		return nil, err
	}
	if sp.Personal {
		return nil, ErrPersonalSpace
	}
	userScope := store.InTenant(sp.TenantID)
	if siteAdmin {
		userScope = store.AllTenants()
	}
	u, err := store.GetUser(ctx, m.opt.Store.Q(), userScope, userID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, ErrUserDisabled
	}
	m.adminMu.Lock()
	defer m.adminMu.Unlock()
	var touched, ownerGroups, groupOwners []string
	var before, after store.Touched
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.LockSpace(ctx, q, id); err != nil {
			return err
		}
		if before, err = store.SpaceCountedFor(ctx, q, id); err != nil {
			return err
		}
		if touched, err = store.TransferOwnership(ctx, q, id, u.ID, m.opt.Now(), siteAdmin); err != nil {
			return err
		}
		// Groups that held the owner role become editors, in the same
		// transaction: the space has one owner's say after it. Their people
		// are told, and their cached lists dropped.
		if ownerGroups, groupOwners, err = store.OwnerGroupsOf(ctx, q, id); err != nil {
			return err
		}
		if len(ownerGroups) > 0 {
			if err := store.DemoteOwnerGroups(ctx, q, id); err != nil {
				return err
			}
		}
		after, err = store.SpaceCountedFor(ctx, q, id)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.MembershipChanged(touched...)
	m.MembershipChanged(groupOwners...)
	m.usageMoved(ctx, before, after)
	m.forgetAuthor(u.ID)
	out := &Transferred{Name: sp.Name, TenantID: sp.TenantID, OwnerGroups: ownerGroups}
	for _, t := range touched {
		if t != u.ID {
			out.Previous = append(out.Previous, t)
		}
	}
	for _, p := range groupOwners {
		if p != u.ID && !slices.Contains(out.Previous, p) {
			out.GroupOwners = append(out.GroupOwners, p)
		}
	}
	m.mu.Lock()
	e := m.open[id]
	m.mu.Unlock()
	if e != nil {
		select {
		case <-e.done:
			if e.sp != nil {
				who := IdentityOf(*u)
				e.sp.SetAuthor(who.Name, who.Email)
			}
		default: // still opening: it reads the owner from the database
		}
	}
	return out, nil
}

// Transferred is what a transfer did: the space's name and tenant, the owners
// it made editors, and the groups that held the owner role and are editors
// now, with their people (other than the new owner and Previous).
type Transferred struct {
	Name, TenantID string
	Previous       []string
	OwnerGroups    []string
	GroupOwners    []string
}

func (m *Manager) rel(p string) string {
	r, err := filepath.Rel(m.opt.DataDir, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}
