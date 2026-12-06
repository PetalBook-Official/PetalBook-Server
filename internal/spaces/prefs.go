package spaces

// A person's pins and visits of spaces (docs/api.md, "Pinned and recent
// spaces"): what the space switcher shows. The state database keeps them in
// space_prefs; a list reads them with one query (not one for each space), and
// a visit is never a write of its own: the time is kept in memory, at most once
// for every visitGap for a person and a space, and written in batches by the
// background loop (RunVisits) and when the manager closes.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"petalbook.app/server/internal/store"
)

const (
	// MaxPins is how many spaces a person may have pinned among those they reach.
	MaxPins = 20
	// visitGap is how long after a noted visit the same person's next visit of
	// the same space is not noted.
	visitGap = 10 * time.Minute
	// visitFlushEvery is how often the loop writes the noted visits.
	visitFlushEvery = 30 * time.Second
	// visitBatch is how many visits one transaction writes.
	visitBatch = 500
	// visitMemory bounds what is held: the visits that wait to be written and
	// the pairs noted lately. A visit beyond it is dropped (it only changes the
	// order of "recent"); the loop makes room every round.
	visitMemory = 100_000
)

// ErrPinLimit: the person has as many spaces pinned as they may.
var ErrPinLimit = errors.New("pin limit reached")

type visitKey struct{ user, space string }

// visitState is the visits noted and not written yet.
type visitState struct {
	mu sync.Mutex
	// noted is when each pair was last noted, only while that is within
	// visitGap (the loop drops the older ones); pending is what has to be
	// written, a subset of what was noted.
	noted   map[visitKey]time.Time
	pending map[visitKey]time.Time
	wake    chan struct{} // a full batch is waiting
}

// NoteVisit notes that the person opened the space, unless it was noted less
// than ten minutes ago. It touches memory only.
func (m *Manager) NoteVisit(userID, spaceID string) {
	if m.opt.Store == nil || userID == "" || spaceID == "" {
		return
	}
	now := m.opt.Now()
	k := visitKey{userID, spaceID}
	v := &m.vs
	v.mu.Lock()
	if at, ok := v.noted[k]; ok && now.Sub(at) < visitGap {
		v.mu.Unlock()
		return
	}
	if len(v.noted) >= visitMemory {
		v.mu.Unlock()
		return
	}
	v.noted[k] = now
	v.pending[k] = now
	full := len(v.pending) >= visitBatch
	v.mu.Unlock()
	if full {
		select {
		case v.wake <- struct{}{}:
		default:
		}
	}
}

// FlushVisits writes the noted visits, in batches, and forgets the pairs whose
// gap is over. A batch that cannot be written is kept for the next round.
func (m *Manager) FlushVisits(ctx context.Context) {
	if m.opt.Store == nil {
		return
	}
	v := &m.vs
	now := m.opt.Now()
	v.mu.Lock()
	for k, at := range v.noted {
		if _, waiting := v.pending[k]; !waiting && now.Sub(at) >= visitGap {
			delete(v.noted, k)
		}
	}
	batch := make([]store.Visit, 0, len(v.pending))
	for k, at := range v.pending {
		batch = append(batch, store.Visit{UserID: k.user, SpaceID: k.space, At: at})
	}
	clear(v.pending)
	v.mu.Unlock()
	for chunk := range slices.Chunk(batch, visitBatch) {
		err := m.opt.Store.Tx(ctx, func(q store.Q) error { return store.RecordVisits(ctx, q, chunk) })
		if err == nil {
			continue
		}
		m.log.Warn("could not write the visits of spaces", "visits", len(chunk), "error", err)
		v.mu.Lock()
		for _, x := range chunk {
			k := visitKey{x.UserID, x.SpaceID}
			if _, newer := v.pending[k]; !newer && len(v.pending) < visitMemory {
				v.pending[k] = x.At
			}
		}
		v.mu.Unlock()
	}
}

// RunVisits writes the noted visits every half minute until ctx ends, then
// once more.
func (m *Manager) RunVisits(ctx context.Context) {
	wake := m.vs.wake
	t := time.NewTicker(visitFlushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.FlushVisits(ctx)
		case <-wake:
			m.FlushVisits(ctx)
		}
	}
}

// withPrefs sets the pin and the last visit of the person on spaces: one query.
func (m *Manager) withPrefs(ctx context.Context, userID string, in []Info) ([]Info, error) {
	if m.opt.Store == nil || len(in) == 0 {
		return in, nil
	}
	prefs, err := store.SpacePrefs(ctx, m.opt.Store.Q(), userID)
	if err != nil {
		return nil, err
	}
	pinned := false
	for i := range in {
		if p, ok := prefs[in[i].ID]; ok {
			in[i].PinnedAt, in[i].VisitedAt = p.PinnedAt, p.VisitedAt
			pinned = pinned || !p.PinnedAt.IsZero()
		}
	}
	if pinned && len(in) > 1 {
		// The list carries no time of pinning, so its order tells the pins' order: the pinned spaces first, in the
		// order they were pinned, then the others as they were.
		slices.SortStableFunc(in, func(a, b Info) int {
			switch {
			case a.PinnedAt.IsZero() && b.PinnedAt.IsZero():
				return 0
			case a.PinnedAt.IsZero():
				return 1
			case b.PinnedAt.IsZero():
				return -1
			}
			return a.PinnedAt.Compare(b.PinnedAt)
		})
	}
	return in, nil
}

// WithPrefs is withPrefs for spaces the caller has in hand (the one a rename
// answers with).
func (m *Manager) WithPrefs(ctx context.Context, userID string, in []Info) ([]Info, error) {
	return m.withPrefs(ctx, userID, in)
}

// reachable are the ids of the spaces the person is a member of, from their
// cached list.
func (m *Manager) reachable(ctx context.Context, userID string) (map[string]bool, error) {
	if m.single != nil {
		return map[string]bool{SingleID: userID == store.LocalUserID}, nil
	}
	cells, err := m.cellsOf(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(cells))
	for _, c := range cells {
		out[c.id] = true
	}
	return out, nil
}

// Pin pins a space for a person. ErrPinLimit when they have MaxPins pinned
// among the spaces they reach; pinning a pinned space changes nothing.
func (m *Manager) Pin(ctx context.Context, userID, spaceID string) error {
	reach, err := m.reachable(ctx, userID)
	if err != nil {
		return err
	}
	if !reach[spaceID] {
		return ErrNotFound
	}
	var ok bool
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		var err error
		ok, err = store.PinSpace(ctx, q, userID, spaceID, reach, MaxPins, m.opt.Now())
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !ok {
		return ErrPinLimit
	}
	return nil
}

// Unpin removes a person's pin of a space; nothing when there is none.
func (m *Manager) Unpin(ctx context.Context, userID, spaceID string) error {
	return m.opt.Store.Tx(ctx, func(q store.Q) error { return store.UnpinSpace(ctx, q, userID, spaceID) })
}
