package spaces

// The daily automatic cleanup of attachments no page refers to (Core's
// docs/api.md, "Attachments no page refers to", "Automatic cleanup").
//
// Once a day one background job (kind AutoCleanKind, a row of jobs like an
// export or a move, so the process that holds it is recorded in its runner) goes
// through the spaces that have the cleanup on, one at a time, and removes what
// {"all": true} would remove from each, limited to files at least the space's
// days old, by the same code as the route (space.RemoveUnreferencedAttachments:
// looked at again under the space's lock, one commit, the same marker line, so
// the undo is the same). The commit is by the space's own author, its first
// owner; its message says it was automatic.
//
// Which spaces are looked at is decided without opening any: the layers above
// (the site's and the tenant's settings, asked once for each tenant) say whether
// the default is on, locked or restricted; the spaces' own rows (store.GetAutoClean)
// say who turned it on or off, read through a partial index when the default is
// off. A space that is evicted, archived, disabled, over a quota (the marks in
// memory) or whose remote needs attention is skipped, and none of them is opened
// or restored for it. Nothing on a request path asks any of this.
//
// Day by day, not on the hour: a run is due when no job of the kind was made in
// the last 24 hours, which the table says, so a restart or a second process does
// not make a second run, and a run a restart interrupted is taken up again
// (Resume: a space already done has nothing left to remove).

import (
	"context"
	"errors"
	"sync"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/notify"
	"petalbook.app/server/internal/store"
)

const (
	// AutoCleanKind is the kind of the job of a run.
	AutoCleanKind = "attachments.autoclean"
	// AutoCleanLock keeps one run queued or running at a time.
	AutoCleanLock = "attachments.autoclean"
	// DefaultAutoCleanEvery is how often the timer looks whether a run is due.
	DefaultAutoCleanEvery = time.Hour
	// autoCleanEveryDay is how long after a run the next is due.
	autoCleanEveryDay = 24 * time.Hour
	// autoCleanPage is how many spaces one read of the candidates takes.
	autoCleanPage = 200
)

// autoCleanState is what the manager keeps for the cleanup.
type autoCleanState struct {
	mu sync.Mutex
	// hook, when set (tests), is called at steps of the pass: "space" just before
	// a space is looked at, "remove" before its removal is entered and "removed"
	// right after the commit.
	hook func(step string)
	rule func(ctx context.Context, tenant string) (space.AutoCleanupRule, error)
}

// SetAutoCleanRule gives the manager the function that says what the layers
// above a tenant's spaces decide about the automatic cleanup (the settings
// service's AutoCleanupRule, cached: no query). Without it nothing is on by
// default and nothing is locked.
func (m *Manager) SetAutoCleanRule(f func(ctx context.Context, tenant string) (space.AutoCleanupRule, error)) {
	m.auto.mu.Lock()
	m.auto.rule = f
	m.auto.mu.Unlock()
}

func (m *Manager) autoStep(step string) {
	if m.auto.hook != nil {
		m.auto.hook(step)
	}
}

func (m *Manager) autoCleanRule(ctx context.Context, tenant string) (space.AutoCleanupRule, error) {
	m.auto.mu.Lock()
	f := m.auto.rule
	m.auto.mu.Unlock()
	if f == nil {
		return space.AutoCleanupRule{Days: space.AutoCleanupDefaultDays}, nil
	}
	return f(ctx, tenant)
}

// AutoCleanResult is what a pass did.
type AutoCleanResult struct {
	// Spaces were looked at, Cleaned of them had files removed (and each owner
	// told), Files and Bytes are what was removed.
	Spaces, Cleaned, Files int
	Bytes                  int64
}

// RunAutoClean looks every AutoCleanEvery whether a run is due and starts it,
// until ctx ends.
func (m *Manager) RunAutoClean(ctx context.Context) {
	every := m.opt.AutoCleanEvery
	if every == 0 {
		every = DefaultAutoCleanEvery
	}
	if every < 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := m.StartAutoCleanIfDue(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("could not start the daily cleanup of attachments", "error", err)
			}
		}
	}
}

// StartAutoCleanIfDue queues a run when none was made in the last day, and
// returns its job; nil when it is not due. Whichever process finds it due first
// makes it: the lock key lets one queued or running job exist, and the row of
// the last one says when it was.
func (m *Manager) StartAutoCleanIfDue(ctx context.Context) (*store.Job, error) {
	q := m.opt.Store.Q()
	last, ok, err := store.LastJobCreated(ctx, q, store.DefaultTenantID, AutoCleanKind)
	if err != nil {
		return nil, err
	}
	if ok && m.opt.Now().Sub(last) < autoCleanEveryDay {
		return nil, nil
	}
	j, err := m.runner().Enqueue(ctx, store.Job{ID: store.NewJobID(m.opt.Now()), TenantID: store.DefaultTenantID, Kind: AutoCleanKind, LockKey: AutoCleanLock, SiteOnly: true})
	if errors.Is(err, store.ErrJobLocked) {
		return nil, nil
	}
	return j, err
}

// autoCleanKind runs the job of a run.
type autoCleanKind struct{ m *Manager }

func (autoCleanKind) Class() jobs.Class { return jobs.AutoClean }

// Recover takes an interrupted run up again: a space it had done has nothing
// left to remove, so it makes no second commit and tells no one twice.
func (autoCleanKind) Recover(context.Context, *store.Job) jobs.Outcome { return jobs.Resume }

func (k autoCleanKind) Run(ctx context.Context, _ *store.Job, p *jobs.Progress) error {
	_, err := k.m.AutoCleanPass(ctx, p)
	return err
}

// AutoCleanPass goes through the spaces that have the cleanup on, one at a time,
// and cleans each. p, when not nil, is told each space as a step. A space that
// cannot be cleaned (its files cannot be read, a remote refuses) is listed as
// failed and the pass goes on.
func (m *Manager) AutoCleanPass(ctx context.Context, p *jobs.Progress) (AutoCleanResult, error) {
	var res AutoCleanResult
	tenants := m.opt.Store.TenantIDs()
	if len(tenants) == 0 {
		tenants = []string{store.DefaultTenantID}
	}
	for _, tenant := range tenants {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		rule, err := m.autoCleanRule(ctx, tenant)
		if err != nil {
			m.log.Warn("could not read the settings of the automatic cleanup of a tenant", "tenant", tenant, "error", err)
			continue
		}
		var mode string
		switch {
		case rule.EnabledLocked && rule.Enabled:
			mode = store.AutoCleanAll
		case rule.EnabledLocked:
			continue
		case rule.Enabled:
			mode = store.AutoCleanUnlessOff
		case rule.EnabledOnlyOff:
			continue
		default:
			mode = store.AutoCleanOwnOn
		}
		after := ""
		for {
			list, err := store.AutoCleanSpaces(ctx, m.opt.Store.Q(), tenant, mode, after, autoCleanPage)
			if err != nil {
				return res, err
			}
			for _, sp := range list {
				if err := ctx.Err(); err != nil {
					return res, err
				}
				_, days := rule.Effective(space.AutoCleanupSetting{Days: sp.Days})
				if p != nil {
					p.Item(sp.ID)
				}
				res.Spaces++
				files, bytes, err := m.autoCleanSpace(ctx, tenant, sp.ID, days)
				switch {
				case err != nil && ctx.Err() != nil:
					return res, ctx.Err()
				case err != nil:
					m.log.Warn("the automatic cleanup of a space failed", "space", sp.ID, "error", err)
					if p != nil {
						p.Fail(store.JobFailure{ID: sp.ID, Error: err.Error()})
					}
					continue
				case files > 0:
					res.Cleaned++
					res.Files += files
					res.Bytes += bytes
				}
				if p != nil {
					p.Step(1, bytes)
				}
			}
			if len(list) < autoCleanPage {
				break
			}
			after = list[len(list)-1].ID
		}
	}
	return res, nil
}

// autoCleanSpace cleans one space: nothing when it is read only over a quota,
// evicted, archived, disabled or held by a job that moves its files, and no space
// is opened then. It reports how many files and bytes were removed. The space is
// held without refreshing its recency (a pass is no use of it), the files that
// are old enough and unreferenced are listed without the space's lock, and only
// when there are some is the removal entered, which looks again under the lock.
func (m *Manager) autoCleanSpace(ctx context.Context, tenant, id string, days int) (int, int64, error) {
	m.autoStep("space")
	if m.ReadOnlyOf(id, tenant) != nil {
		return 0, 0, nil
	}
	if m.single == nil {
		if err := m.loadDisabled(ctx); err != nil {
			return 0, 0, err
		}
		if err := m.loadEvicted(ctx); err != nil {
			return 0, 0, err
		}
		m.mu.Lock()
		disabled := m.disabled[id]
		m.mu.Unlock()
		if disabled || m.isEvicted(id) {
			return 0, 0, nil
		}
		// Archived or evicted since the list was read: the row is the truth, and
		// Acquire would restore the space.
		stg, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), id)
		if errors.Is(err, store.ErrNotFound) {
			return 0, 0, nil
		}
		if err != nil {
			return 0, 0, err
		}
		switch stg.Cache {
		case store.CacheEvicted, store.CacheEvicting, store.CacheArchived, store.CacheArchiving:
			return 0, 0, nil
		}
		// A move of the space's files under way is left to finish.
		if held, err := store.JobLockHeld(ctx, m.opt.Store.Q(), spaceLock(id)); err != nil || held {
			return 0, 0, err
		}
	}
	sp, release, err := m.AcquireQuiet(ctx, id)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrDisabled) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	defer release()
	// Without the space's lock: is there anything old enough that no page or draft
	// refers to? (A listing that fails, drafts that cannot be read included, is an
	// error: nothing is removed.)
	// Asked for the space's own days, so files that are younger and sort first
	// cannot fill the listing and hide the old ones.
	items, _, err := sp.UnreferencedAttachmentsOlderThan(ctx, nil, 1, space.AutoCleanupAge(days))
	if err != nil {
		return 0, 0, err
	}
	if len(items) == 0 {
		return 0, 0, nil
	}
	// It waits while the space is past the last day for an attachment repository.
	if m.CheckAttachmentsWritable(ctx, id) != nil {
		return 0, 0, nil
	}
	m.autoStep("remove")
	// Once the removal is entered it is finished whatever becomes of the job: a
	// commit that was made is never left without its audit row and notices. The
	// space's own author is the first owner, as for the other commits the server
	// makes on a space's behalf.
	r, err := sp.RemoveUnreferencedAttachments(context.WithoutCancel(ctx), space.Author{}, space.CleanupInput{All: true, MinAge: space.AutoCleanupAge(days), Auto: true})
	if err != nil || len(r.Removed) == 0 {
		return 0, 0, err
	}
	m.autoStep("removed")
	ctx = context.WithoutCancel(ctx) // what follows the commit is written whatever the job's fate
	var bytes int64
	for _, f := range r.Removed {
		bytes += f.Bytes
	}
	if err := m.autoCleanTold(ctx, tenant, id, days, r.Commit, len(r.Removed), bytes); err != nil {
		m.log.Warn("could not record the automatic cleanup of a space", "space", id, "error", err)
	}
	if err := m.QueueSize(ctx, id); err != nil {
		m.log.Warn("could not queue the measurement of a space after its attachments changed", "space", id, "error", err)
	}
	return len(r.Removed), bytes, nil
}

// autoCleanTold writes the audit row of the removal (attachments_removed, with
// auto: true) and one notification to each active owner of the space, in one
// transaction.
func (m *Manager) autoCleanTold(ctx context.Context, tenant, id string, days int, commit string, count int, bytes int64) error {
	name := id
	if mt, err := m.metaFor(ctx, id); err == nil {
		name = mt.name
	}
	q := m.opt.Store.Q()
	owners, err := store.ActiveOwners(ctx, q, id)
	if err != nil {
		return err
	}
	return notify.WithAudit(context.WithoutCancel(ctx), q, notify.AttachmentsAutoRemoved, notify.Entry{
		Tenant: tenant, Ref: id, To: owners, Now: m.opt.Now(),
		Detail:  map[string]any{"space": id, "count": count, "bytes": bytes, "commit": commit, "auto": true, "days": days},
		Payload: map[string]any{"space": name, "count": count, "bytes": bytes},
	})
}
