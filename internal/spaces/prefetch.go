package spaces

// Restoring when people come back (milestone 3.5, docs/api.md "Restoring when
// people come back"). When a person signs in, or opens the app with a valid
// session (PrefetchFor counts it at most once in six hours for each person,
// from a memory of the last time: a restart forgets it, which costs at most one
// look more for each person), the evicted and archived spaces they reach are
// queued in the order of what they will want first: their personal space, the
// spaces they have a favourite in, the spaces used in the last 30 days, and the
// rest, at most 20 of them each time (the most recently used first). A space is
// in the queue or running once: nothing is queued twice.
//
// The queue is served by pumpPrefetch, which starts a restore only
//
//   - in the normal and elevated bands (the high band pauses it, and what is
//     queued waits);
//   - while fewer than prefetch.concurrency prefetches run, server-wide;
//   - while no restore that a person waits for runs: those have a turn of their
//     own (the two of ev.sem), which a prefetch never takes, and a prefetch does
//     not start while one of them runs, so people's restores get the remote and
//     the disk first;
//   - when the space's stored size fits without the emergency reserve
//     (BackgroundMayAdd); one that does not is dropped from the queue, and the
//     next visit queues it again.
//
// What decides who is prefetched is checked when a visit is queued: the tenant's
// prefetch.enabled, and its prefetch.activeDays against when the person was last
// active before this visit (users.last_active as the visit found it, see
// store.PriorActive). enabled is checked again when a space is started.
//
// A prefetch does not use the space: it does not touch last_used, so what
// nobody opens is idle as before. The restore protects the space for
// protectHours (restored_at) as any restore does, and from then on the
// controller takes it back as it would any idle space.

import (
	"context"
	"sort"
	"sync"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

const (
	// prefetchEvery is the least time between two visits of one person that queue.
	prefetchEvery = 6 * time.Hour
	// prefetchRest is how many of the spaces that are not the person's own, a
	// favourite, or used lately are queued each visit.
	prefetchRest = 20
	// prefetchRecent is how recently a space was used to be queued before the rest.
	prefetchRecent = 30 * 24 * time.Hour
	// maxPrefetchQueue bounds the queue; maxPrefetchSeen the memory of visits.
	maxPrefetchQueue = 5000
	maxPrefetchSeen  = 200_000
)

type prefetchItem struct {
	id, tenant string
	bytes      int64
}

type prefetchState struct {
	mu      sync.Mutex
	seen    map[string]time.Time // person -> when a visit of theirs last queued
	queue   []prefetchItem
	queued  map[string]bool // spaces in the queue or running
	running int
	// started counts the prefetches begun, for tests and the log.
	started int
}

// PrefetchFor is told that a person signed in or opened the app with a valid
// session. prior is when they were last active before this visit (nil: it is read
// from users.last_active, which a sign-in has not changed yet). It returns at once;
// the queueing is background work.
func (m *Manager) PrefetchFor(ctx context.Context, userID string, prior *time.Time) {
	if m.single != nil || userID == "" {
		return
	}
	if _, held := m.opt.Store.Held(); held {
		return // a restored site: a space is fetched when it is opened
	}
	adv := m.Storage().Advanced
	if !adv.Prefetch.Enabled || adv.Prefetch.Concurrency <= 0 {
		return
	}
	now := m.opt.Now()
	m.pf.mu.Lock()
	if at, ok := m.pf.seen[userID]; ok && now.Sub(at) < prefetchEvery {
		m.pf.mu.Unlock()
		return
	}
	if m.pf.seen == nil || len(m.pf.seen) >= maxPrefetchSeen {
		for k, at := range m.pf.seen {
			if now.Sub(at) >= prefetchEvery {
				delete(m.pf.seen, k)
			}
		}
		if m.pf.seen == nil || len(m.pf.seen) >= maxPrefetchSeen {
			m.pf.seen = map[string]time.Time{}
		}
	}
	m.pf.seen[userID] = now
	m.pf.mu.Unlock()
	var before time.Time
	if prior != nil {
		before = *prior
	} else if at, err := store.UserLastActive(ctx, m.opt.Store.Q(), userID); err == nil {
		before = at
	} else {
		m.log.Warn("could not read when a person was last active", "error", err)
	}
	m.goBg(func() {
		ctx, cancel := context.WithTimeout(m.closedCtx(), 30*time.Second)
		defer cancel()
		m.queuePrefetch(ctx, userID, before)
		m.pumpPrefetch()
	})
}

// prefetchRules are the prefetch switch and the activeDays (0: everyone) in
// force for a tenant: the site's, or the tenant's own where it tightened them.
func (m *Manager) prefetchRules(ctx context.Context, tenant string, site StorageAdvanced) (enabled bool, activeDays int) {
	enabled = site.Prefetch.Enabled
	if site.Prefetch.ActiveDays != nil {
		activeDays = *site.Prefetch.ActiveDays
	}
	if tenant == "" || m.st.set == nil {
		return
	}
	eff, err := m.st.set.For(ctx, tenant)
	if err != nil {
		return
	}
	if e := eff[settings.StoragePrefetchEnabled]; e != nil {
		if b, ok := e.Value.(bool); ok {
			enabled = b
		}
	}
	if e := eff[settings.StoragePrefetchActiveDays]; e != nil {
		activeDays = 0 // null: everyone
		if n, ok := e.Value.(int64); ok {
			activeDays = int(n)
		}
	}
	return
}

// queuePrefetch puts the evicted and archived spaces the person reaches into
// the queue. The list of what they reach is the manager's cached one and which
// are evicted is a set in memory: a person with none costs no query, and one
// with some costs one.
func (m *Manager) queuePrefetch(ctx context.Context, userID string, prior time.Time) {
	list, err := m.list(ctx, userID)
	if err != nil {
		m.log.Warn("could not list the spaces of a person who came back", "error", err)
		return
	}
	if err := m.loadEvicted(ctx); err != nil {
		m.log.Warn("could not read which spaces are evicted", "error", err)
		return
	}
	if err := m.loadDisabled(ctx); err != nil {
		m.log.Warn("could not read which spaces are switched off", "error", err)
		return
	}
	personal := map[string]bool{}
	var ids []string
	m.ev.mu.Lock()
	for _, in := range list {
		if m.ev.evicted[in.ID] && m.ev.restores[in.ID] == nil && !m.ev.archiving[in.ID] {
			ids = append(ids, in.ID)
			personal[in.ID] = in.Personal
		}
	}
	m.ev.mu.Unlock()
	m.mu.Lock()
	kept := ids[:0]
	for _, id := range ids {
		if !m.disabled[id] {
			kept = append(kept, id)
		}
	}
	ids = kept
	m.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	facts, err := store.PrefetchSpaces(ctx, m.opt.Store.Q(), userID, ids)
	if err != nil {
		m.log.Warn("could not look at the spaces to prefetch", "error", err)
		return
	}
	now := m.opt.Now()
	adv := m.Storage().Advanced
	type rule struct {
		enabled    bool
		activeDays int
	}
	rules := map[string]rule{}
	type cand struct {
		class int
		used  time.Time
		prefetchItem
	}
	var cands []cand
	for _, f := range facts {
		r, ok := rules[f.TenantID]
		if !ok {
			r.enabled, r.activeDays = m.prefetchRules(ctx, f.TenantID, adv)
			rules[f.TenantID] = r
		}
		if !r.enabled {
			continue
		}
		if r.activeDays > 0 && (prior.IsZero() || now.Sub(prior) > time.Duration(r.activeDays)*24*time.Hour) {
			continue // not active in the last N days
		}
		class := 3
		switch {
		case personal[f.ID]:
			class = 0
		case f.Favourite:
			class = 1
		case !f.LastUsed.IsZero() && now.Sub(f.LastUsed) <= prefetchRecent:
			class = 2
		}
		cands = append(cands, cand{class, f.LastUsed, prefetchItem{id: f.ID, tenant: f.TenantID, bytes: f.RestoreBytes}})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.class != b.class {
			return a.class < b.class
		}
		if !a.used.Equal(b.used) {
			return a.used.After(b.used)
		}
		return a.id < b.id
	})
	rest := 0
	m.pf.mu.Lock()
	defer m.pf.mu.Unlock()
	if m.pf.queued == nil {
		m.pf.queued = map[string]bool{}
	}
	for _, c := range cands {
		if c.class == 3 {
			if rest >= prefetchRest {
				continue
			}
			rest++
		}
		if m.pf.queued[c.id] || len(m.pf.queue) >= maxPrefetchQueue {
			continue
		}
		m.pf.queued[c.id] = true
		m.pf.queue = append(m.pf.queue, c.prefetchItem)
	}
}

// userRestoreBusy says that a restore a person waits for (or asked for) is in
// the way: running, or taking its turn.
func (m *Manager) userRestoreBusy() bool {
	m.ev.mu.Lock()
	defer m.ev.mu.Unlock()
	for _, op := range m.ev.restores {
		if !op.prefetch || op.counted {
			return true
		}
	}
	return false
}

// pumpPrefetch starts what the queue allows (see the top of this file). The
// controller calls it every round, so a pause that ended is noticed; a
// prefetch that ends and the restores of people call it too.
func (m *Manager) pumpPrefetch() {
	if m.single != nil {
		return
	}
	adv := m.Storage().Advanced
	m.pf.mu.Lock()
	defer m.pf.mu.Unlock()
	for len(m.pf.queue) > 0 {
		if m.Band() >= BandHigh || !adv.Prefetch.Enabled || m.pf.running >= adv.Prefetch.Concurrency {
			return
		}
		if m.userRestoreBusy() {
			return
		}
		it := m.pf.queue[0]
		m.pf.queue = m.pf.queue[1:]
		if len(m.pf.queue) == 0 {
			m.pf.queue = nil
		}
		if on, _ := m.prefetchRules(context.Background(), it.tenant, adv); !on || !m.BackgroundMayAdd(it.bytes) {
			delete(m.pf.queued, it.id)
			continue
		}
		op, created, err := m.startRestoreOp(context.Background(), it.id, ByController, true)
		if err != nil || op == nil || !created {
			delete(m.pf.queued, it.id)
			continue
		}
		m.pf.running++
		m.pf.started++
	}
}

// prefetchDone is told that a prefetch ended, well or not (a failed one is not
// queued again before the person's next visit and the restore's own back-off).
func (m *Manager) prefetchDone(id string) {
	m.pf.mu.Lock()
	delete(m.pf.queued, id)
	if m.pf.running > 0 {
		m.pf.running--
	}
	m.pf.mu.Unlock()
	m.pumpPrefetch()
}

// PrefetchQueued is how many spaces wait in the queue, and how many prefetches run.
func (m *Manager) PrefetchQueued() (queued, running int) {
	m.pf.mu.Lock()
	defer m.pf.mu.Unlock()
	return len(m.pf.queue), m.pf.running
}
