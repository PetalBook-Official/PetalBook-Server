package spaces

import (
	"context"

	"petalbook.app/server/internal/jobs"
	"petalbook.app/server/internal/store"
)

// The manager's work on the jobs runner (internal/jobs): exports and the
// actions of the recycle bin are jobs of their own kinds. The server gives the
// manager its runner (UseJobs) and starts it once every package has registered
// its kinds; a manager that was given none (tests, a tool) makes one of its own
// the first time it enqueues, and starts it.

// UseJobs gives the manager the runner whose jobs it adds, and registers its
// kinds on it. Call it before the runner is started; the caller closes the
// runner.
func (m *Manager) UseJobs(r *jobs.Runner) {
	m.jobsMu.Lock()
	m.jobs = r
	m.jobsMu.Unlock()
	m.registerKinds(r)
	// A move held back by the creation cap goes by the cap as it is: a change
	// is looked at at once.
	if m.initStorage(context.Background()); m.st.set != nil {
		m.st.set.OnInvalidate(func(string) { r.Wake() })
	}
	if m.single == nil {
		m.goBg(func() { m.startPendingMoves(m.closedCtx(), r) })
		m.goBg(func() { m.tellOwnMovedLeft(m.closedCtx(), r) })
	}
}

func (m *Manager) registerKinds(r *jobs.Runner) {
	if m.single == nil {
		m.AssetCache()
		r.Register(MoveKind, moveKind{m})                  // the moves of attachments (assets_move.go)
		r.Register(StorageMoveKind, storageMoveKind{m})    // the moves between storage modes (storagemove.go)
		r.Register(RebuildKind, rebuildKind{m})            // the rebuild from the site's storage organisation (siterebuild.go)
		r.Register(WelcomeKind, welcomeKind{m})            // the copy of the welcome pages into a new personal space (welcome.go)
		r.Register(store.JobRemoteConnect, connectKind{m}) // the connections of spaces to repositories (connectjob.go)
		r.Register(store.JobStorageOwn, ownKind{m})        // the moves of several spaces to one's own repositories (ownmoves.go)
	}
	r.Register(AutoCleanKind, autoCleanKind{m}) // the daily cleanup of attachments no page refers to (autoclean.go)
	r.Register(store.JobExport, exportKind{m})
	for _, kind := range []string{store.JobRecycleMove, store.JobRecycleRestore, store.JobRecyclePurge} {
		r.Register(kind, recycleKind{m, kind})
	}
}

// runner is the manager's runner, made and started on first use when none was
// given.
func (m *Manager) runner() *jobs.Runner {
	m.jobsMu.Lock()
	r := m.jobs
	if r == nil {
		r = jobs.New(jobs.Options{Store: m.opt.Store, Logger: m.log, Now: m.opt.Now})
		m.jobs = r
		m.registerKinds(r)
	}
	m.jobsMu.Unlock()
	r.Start() // once: a second call does nothing
	return r
}

// closeJobs closes the runner, the server's too (the API has closed it already
// when it was its; a second close does nothing): the jobs work on the spaces,
// which are closed after it, and a move stopped now is queued again for the
// next start, which it would not be were the manager closed under it.
func (m *Manager) closeJobs() {
	m.jobsMu.Lock()
	r := m.jobs
	m.jobsMu.Unlock()
	if r != nil {
		r.Close()
	}
}
