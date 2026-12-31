package spaces

// Eviction and restoring of spaces that follow a remote (milestone 3.1,
// docs/api.md "Eviction"). An evicted space has no clone on the server:
// DATA/spaces/<id> is gone, its index (DATA/cache/<id>), its records and its
// settings stay. This file removes data, so the rules it keeps are written
// before the code:
//
//   - Only a space whose every commit and every file is on its remote is
//     evicted, and that is checked against the remote just before: the remote
//     is fetched and the space's HEAD must be contained in it. Anything that
//     exists only here keeps the space: a commit not on the remote, a file or
//     journal entry not committed, a draft, a rescued commit, a remote that is
//     not "ok" (unreachable, rewritten, an error), a clone someone changed.
//   - Nothing evicts a space that a request, a draft sweep or a pull holds: it
//     is held first, so that nothing can open it, and then looked at.
//   - A crash at any point leaves the full space or an evicted one that
//     restores. The order is: check, mark "evicting" in the database, move the
//     directory aside (one rename), mark "evicted", delete what was moved.
//     At the next start recoverEvictions finishes or undoes what it finds.
//   - A local space (no remote) is never evicted and never partially cloned.
//   - A space that follows a remote and has its directory but not its .git is
//     restored like an evicted one, after its directory is set aside whole; what
//     the directory had that the remote's tip does not is kept in a ref, never
//     pushed and never a deletion (refetch.go).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
)

var (
	// ErrNotEvictable: a local or pinned space, or one already evicted (409 conflict).
	ErrNotEvictable = errors.New("the space cannot be evicted")
)

// RestoringError: the space is being restored, or its index rebuilt (Rebuild),
// and the request's wait is over.
type RestoringError struct {
	Phase   string
	Rebuild bool
	// ETA is how many seconds the restore is estimated to take (at least one):
	// from the stored size of the space and the rate of the recent fetches.
	ETA int
}

func (e *RestoringError) Error() string {
	if e.Rebuild {
		return "the index of this space is being prepared (" + e.Phase + ")"
	}
	return "this space was not used for a while and is being restored from its remote repository (" + e.Phase + ")"
}

// RestoreFailed: the space could not be restored now (503 unavailable). Code is
// the remote's errorCode where there is one.
type RestoreFailed struct {
	Msg, Code string
	Err       error
	// RetryAfter is set while the space is not tried again: a restore failed
	// a moment ago (see restoreBackoff).
	RetryAfter time.Duration
}

func (e *RestoreFailed) Error() string { return e.Msg }
func (e *RestoreFailed) Unwrap() error { return e.Err }

func busyf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBusy, fmt.Sprintf(format, a...))
}

// BusyMessage is the reason in a busy error, "" for any other.
func BusyMessage(err error) string {
	if !errors.Is(err, ErrBusy) {
		return ""
	}
	why, _ := strings.CutPrefix(err.Error(), ErrBusy.Error()+": ")
	if why == err.Error() {
		return ""
	}
	return why
}

type restoreOp struct {
	done  chan struct{}
	phase atomic.Value // string
	err   error
	// indexClosed: the restore is past its stamped step and closes, or has
	// closed, the index-only handle of the space; no new one is given (under
	// ev.mu).
	indexClosed bool
	// cancel stops the restore (a deletion of the space; under ev.mu).
	cancel context.CancelFunc
	// by is who asked for it (a user id, or "controller"); archived says the
	// space was archived when it started, so that its end is an unarchive.
	by           string
	archived     bool
	restoreBytes int64
	// prefetch: a prefetch started it (prefetch.go). It takes no turn of the
	// restores that people wait for, so that those never queue behind it.
	prefetch bool
	// counted: a person's open waits for it, and was counted as an open that
	// needed a restore (waits.go); tenant and since say whose, and from when
	// (under ev.mu).
	counted bool
	tenant  string
	since   time.Time
}

func (o *restoreOp) setPhase(p string) { o.phase.Store(p) }
func (o *restoreOp) getPhase() string {
	if p, _ := o.phase.Load().(string); p != "" {
		return p
	}
	return "waiting"
}

// restoreFail is the last failed restore of a space: when, how many in a row,
// and what people are told meanwhile.
type restoreFail struct {
	at  time.Time
	n   int
	err *RestoreFailed
}

// restoreBackoffMax is the longest a space whose restores keep failing waits
// before the next try.
const restoreBackoffMax = 2 * time.Minute

// restoreBackoff is how long after its n-th failure in a row a space is not
// tried again: FailFast (3 seconds by default), doubled with each failure, at
// most restoreBackoffMax.
func (m *Manager) restoreBackoff(n int) time.Duration {
	d := m.opt.FailFast
	if d <= 0 {
		d = 3 * time.Second
	}
	for i := 1; i < n && d < restoreBackoffMax; i++ {
		d *= 2
	}
	return min(d, restoreBackoffMax)
}

type idxEntry struct {
	// ready is closed when the opener is done: sp is open, or err says why not.
	// The entry is in the map while it opens, holding the opener's reference,
	// so a restore waits for an open under way as for a request.
	ready chan struct{}
	sp    *space.Space
	err   error
	refs  int
	last  time.Time
	// stale: closeIndexOnly gave up waiting for its holders. It is out of the
	// map, so nothing new is given it, and its last release closes it.
	stale bool
}

type evictState struct {
	mu      sync.Mutex
	loaded  bool
	evicted map[string]bool // spaces whose clone is gone, or being removed
	// archived are the evicted spaces whose index is gone too, or being removed
	// (3.5); archiving the ones whose index is being removed now.
	archived  map[string]time.Time
	archiving map[string]bool
	restores  map[string]*restoreOp
	// rate is the moving average of the bytes a fetch brought a second (the
	// bits of a float64), 0 before the first one measured (see restoreETA).
	rate    atomic.Uint64
	waiting int // restores that wait for a turn
	sem     chan struct{}
	idx     map[string]*idxEntry    // index-only handles of evicted spaces
	failed  map[string]*restoreFail // spaces whose last restore failed, not tried again for a while
	roundMu sync.Mutex              // one round of eviction at a time
	filling map[string]bool         // pinned spaces being made full
	// gone are the spaces being deleted (recycled): no restore starts for them,
	// and one that runs puts nothing at their live place.
	gone map[string]bool
	// kept are the spaces whose clone stays for the files it has, with the kind
	// of reason that was logged (keptFor).
	kept map[string]string
	// batch is how many spaces a round looks at (0: roundBatch); after is the
	// last one that the round before looked at, of each step.
	batch int
	after map[bool]*store.Idle
}

func (m *Manager) evictDir() string     { return filepath.Join(m.opt.DataDir, "evicting") }
func (m *Manager) restoringDir() string { return filepath.Join(m.opt.DataDir, "restoring") }

func (m *Manager) evictHook(step string) error {
	if m.opt.EvictHook != nil {
		return m.opt.EvictHook(step)
	}
	return nil
}

// --- what is evicted ---------------------------------------------------------------

// loadEvicted reads which spaces have no clone. It changes nothing: what a
// crash cut short is finished by the server at its start (recoverEvictions).
func (m *Manager) loadEvicted(ctx context.Context) error {
	m.ev.mu.Lock()
	if m.ev.loaded {
		m.ev.mu.Unlock()
		return nil
	}
	m.ev.mu.Unlock()
	set, err := store.SpacesInCacheState(ctx, m.opt.Store.Q(), store.CacheEvicted, store.CacheArchived, store.CacheArchiving)
	if err != nil {
		return err
	}
	at, err := store.ArchivedAt(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	m.ev.mu.Lock()
	defer m.ev.mu.Unlock()
	if !m.ev.loaded {
		m.ev.evicted = map[string]bool{}
		m.ev.archived = map[string]time.Time{}
		m.ev.archiving = map[string]bool{}
		for id, st := range set {
			m.ev.evicted[id] = true
			if st != store.CacheEvicted {
				m.ev.archived[id] = at[id]
			}
		}
		m.ev.restores = map[string]*restoreOp{}
		m.ev.idx = map[string]*idxEntry{}
		m.ev.failed = map[string]*restoreFail{}
		m.ev.sem = make(chan struct{}, maxRestoresAtOnce)
		m.ev.loaded = true
	}
	return nil
}

// recoverEvictions finishes or undoes an eviction that a crash stopped, and
// removes what such a crash and a failed restore left in the staging folders.
// It runs only at the start of a server (Options.Serve), which holds the lock
// of the data directory: no other process can have a restore in progress.
// A space marked "evicting" whose directory is still there was not touched
// (everything about it was checked before the mark): it is a normal space
// again. One whose directory is gone was moved aside: it is evicted, and what
// was moved is deleted. Nothing is removed that a space needs.
func (m *Manager) recoverEvictions(ctx context.Context) error {
	pending, err := store.SpacesInCacheState(ctx, m.opt.Store.Q(), store.CacheEvicting)
	if err != nil {
		return err
	}
	for id := range pending {
		root, _ := m.paths(id)
		if _, err := os.Stat(root); err == nil {
			if err := store.SetSpaceCache(ctx, m.opt.Store.Q(), id, ""); err != nil {
				return err
			}
			m.log.Warn("an eviction was cut short before the space was touched; it stays as it was", "space", id)
			continue
		}
		if err := store.SetSpaceCache(ctx, m.opt.Store.Q(), id, store.CacheEvicted); err != nil {
			return err
		}
		m.log.Warn("an eviction was cut short after the clone was set aside; it is finished", "space", id)
	}
	// A space marked evicted whose directory is there anyway (a restore moved it
	// into place and the mark was not updated): it is whole, and says so.
	// An archive that a crash cut short is finished first: the space was evicted
	// before it was marked, so nothing but its index is left to remove.
	if err := m.recoverArchives(ctx); err != nil {
		return err
	}
	evicted, err := store.SpacesInCacheState(ctx, m.opt.Store.Q(), store.CacheEvicted, store.CacheArchived)
	if err != nil {
		return err
	}
	for id := range evicted {
		root, _ := m.paths(id)
		if fi, err := os.Stat(root); err == nil && fi.IsDir() && hasGit(root) {
			state := store.CacheFull
			if gitstore.New(gitstore.Options{Dir: root}).IsPartial(ctx) {
				state = store.CachePartial
			}
			if err := store.SetSpaceCache(ctx, m.opt.Store.Q(), id, state); err != nil {
				return err
			}
			if evicted[id] == store.CacheArchived {
				if err := store.NoteRestored(ctx, m.opt.Store.Q(), id, m.opt.Now()); err != nil {
					return err
				}
			}
			m.log.Warn("a space was marked evicted but its clone is in place; it is whole again", "space", id, "cache", state)
		}
	}
	// A space that follows a remote and has no clone, whatever its record says
	// (the record overwritten, the directory removed by hand): it is evicted,
	// and is restored when it is needed, rather than refused.
	remotes, err := store.RemoteStates(ctx, m.opt.Store.Q())
	if err != nil {
		return err
	}
	for id := range remotes {
		if evicted[id] != "" || !page.ValidID(id) {
			continue
		}
		root, _ := m.paths(id)
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) && !lostGit(root) {
			continue
		}
		if err := store.SetSpaceCache(ctx, m.opt.Store.Q(), id, store.CacheEvicted); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue // a remote's row without its space
			}
			return err
		}
		m.log.Warn("a space that follows a remote has no clone; it is restored when it is needed", "space", id)
	}
	// What a re-fetch that a crash cut short after its commit point had still to do.
	if err := m.recoverLostGit(ctx); err != nil {
		return err
	}
	// What was set aside is removed, once its move is on the disk (see Evict); a
	// half restored clone is removed.
	leftovers := []string{m.restoringDir()}
	if entries, _ := os.ReadDir(m.evictDir()); len(entries) > 0 {
		root, _ := m.paths(entries[0].Name())
		if err := m.syncDir(filepath.Dir(root)); err != nil {
			m.log.Error("could not make the move of evicted clones durable; they stay set aside", "error", err)
		} else {
			leftovers = append(leftovers, m.evictDir())
		}
	}
	for _, dir := range leftovers {
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				m.log.Warn("could not remove what an earlier run left", "path", filepath.Join(dir, e.Name()), "error", err)
			}
		}
	}
	return nil
}

// isEvicted reports whether the space has no clone on disk now.
func (m *Manager) isEvicted(id string) bool {
	m.ev.mu.Lock()
	ok := m.ev.evicted[id]
	m.ev.mu.Unlock()
	if !ok {
		return false
	}
	root, _ := m.paths(id)
	if _, err := os.Stat(root); err == nil && hasGit(root) {
		// Restored (or never gone): the set was behind. A directory with no
		// repository in it is not a clone: it is set aside when restored.
		m.ev.mu.Lock()
		delete(m.ev.evicted, id)
		delete(m.ev.archived, id)
		m.ev.mu.Unlock()
		return false
	}
	return true
}

// isArchived reports whether the space has no clone and no index (or its index
// is being removed): it is restored for any request that opens it.
func (m *Manager) isArchived(id string) bool {
	m.ev.mu.Lock()
	_, ok := m.ev.archived[id]
	m.ev.mu.Unlock()
	return ok && m.isEvicted(id)
}

// CacheState is what the space's copy on the server is: local, full, partial,
// evicted, archived or restoring.
func (m *Manager) CacheState(stored string, hasRemote bool, id string) string {
	if !hasRemote {
		return "local"
	}
	m.ev.mu.Lock()
	op := m.ev.restores[id]
	m.ev.mu.Unlock()
	if op != nil {
		return "restoring"
	}
	switch stored {
	case store.CacheEvicted, store.CacheEvicting:
		return "evicted"
	case store.CacheArchived, store.CacheArchiving:
		return "archived"
	case store.CachePartial:
		return "partial"
	}
	return "full"
}

// RestoreCounts: restores that run and restores that wait for a turn.
func (m *Manager) RestoreCounts() (restoring, waiting int) {
	m.ev.mu.Lock()
	defer m.ev.mu.Unlock()
	return len(m.ev.restores) - m.ev.waiting, m.ev.waiting
}

// --- the index of an evicted space ---------------------------------------------------

// AcquireIndex opens the space for a search of its index, and the release to
// call when done: an evicted space is opened by its index alone, not restored,
// and nothing is fetched. It does not ask who may read the space; the caller
// passes only the ids of spaces the person reads. An archived space has no
// index: the caller leaves it out (this would restore it).
func (m *Manager) AcquireIndex(ctx context.Context, id string) (*space.Space, func(), error) {
	return m.acquireIndex(ctx, id)
}

// acquireIndex is acquire for a request that only needs what the index
// answers: an evicted space is opened by its index alone, without restoring
// it. For any other space it is acquire.
func (m *Manager) acquireIndex(ctx context.Context, id string) (*space.Space, func(), error) {
	if m.single != nil || !page.ValidID(id) {
		return m.Acquire(ctx, id)
	}
	if err := m.loadDisabled(ctx); err != nil {
		return nil, nil, err
	}
	if err := m.loadEvicted(ctx); err != nil {
		return nil, nil, err
	}
	if !m.isEvicted(id) || m.isArchived(id) {
		// An archived space has no index to answer from: it is restored, as for
		// any request that needs its files.
		return m.acquire(ctx, id, false)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, errClosed
	}
	if m.disabled[id] {
		m.mu.Unlock()
		return nil, nil, ErrDisabled
	}
	m.mu.Unlock()
	m.ev.mu.Lock()
	if op := m.ev.restores[id]; op != nil && op.indexClosed {
		// The restore closed the index-only handle, or is about to: a new one
		// would stay beside the full space (an old head, a clean note under it).
		m.ev.mu.Unlock()
		return nil, nil, &RestoringError{Phase: op.getPhase(), ETA: m.restoreETA(ctx, id, op.getPhase())}
	}
	e := m.ev.idx[id]
	opener := e == nil
	if opener {
		e = &idxEntry{ready: make(chan struct{})}
		m.ev.idx[id] = e
	}
	e.refs++
	e.last = m.opt.Now()
	m.ev.mu.Unlock()
	release := m.idxRelease(id, e)
	if opener {
		sp, err := m.openIndexOnly(ctx, id)
		m.ev.mu.Lock()
		e.sp, e.err = sp, err
		if err != nil && m.ev.idx[id] == e {
			delete(m.ev.idx, id)
		}
		m.ev.mu.Unlock()
		close(e.ready)
	} else {
		select {
		case <-e.ready:
		case <-ctx.Done():
			release()
			return nil, nil, ctx.Err()
		}
	}
	if err := e.err; err != nil {
		release()
		// An index that cannot answer as it is (missing, of another version)
		// is never opened index-only: the space is restored, which builds it
		// again from the files. And a space restored meanwhile is opened in full.
		if errors.Is(err, space.ErrIndexUnusable) || !m.isEvicted(id) {
			return m.acquire(ctx, id, false)
		}
		return nil, nil, err
	}
	return e.sp, release, nil
}

func (m *Manager) openIndexOnly(ctx context.Context, id string) (*space.Space, error) {
	root, state := m.paths(id)
	_, name, err := store.SpaceOwner(ctx, m.opt.Store.Q(), id)
	if err != nil {
		return nil, err
	}
	assets, opened, err := m.openAssets(ctx, id)
	if err != nil {
		return nil, err
	}
	sp, err := space.OpenIndexOnly(space.Options{Root: root, StateDir: state, Name: name, Logger: m.log.With("space", id), Assets: assets})
	opened(sp)
	return sp, err
}

func (m *Manager) idxRelease(id string, e *idxEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.ev.mu.Lock()
			e.refs--
			e.last = m.opt.Now()
			closing := e.stale && e.refs <= 0 && e.sp != nil
			m.ev.mu.Unlock()
			if closing {
				m.closeSpace(e.sp)
			}
		})
	}
}

// indexCloseWait is how long closeIndexOnly waits for the requests that use
// an index-only handle.
var indexCloseWait = 5 * time.Second

// closeIndexOnly closes the index-only handle of a space, waiting for the
// requests that use it (they are short).
func (m *Manager) closeIndexOnly(id string) {
	deadline := time.Now().Add(indexCloseWait)
	for time.Now().Before(deadline) {
		m.ev.mu.Lock()
		e := m.ev.idx[id]
		if e == nil {
			m.ev.mu.Unlock()
			return
		}
		if e.refs <= 0 {
			delete(m.ev.idx, id)
			m.ev.mu.Unlock()
			if e.sp != nil {
				m.closeSpace(e.sp)
			}
			return
		}
		m.ev.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	// Still held: it leaves the map (the space is about to be opened in full)
	// and its last holder closes it.
	m.ev.mu.Lock()
	e := m.ev.idx[id]
	if e == nil {
		m.ev.mu.Unlock()
		return
	}
	delete(m.ev.idx, id)
	refs := e.refs
	e.stale = refs > 0
	m.ev.mu.Unlock()
	if refs <= 0 {
		if e.sp != nil {
			m.closeSpace(e.sp)
		}
		return
	}
	m.log.Warn("an index-only handle is still in use after a restore; its last request closes it", "space", id, "references", refs)
}

// trimIndexOnly closes index-only handles nobody has used for IdleAfter.
func (m *Manager) trimIndexOnly() {
	now := m.opt.Now()
	var closing []*idxEntry
	m.ev.mu.Lock()
	for id, e := range m.ev.idx {
		if e.refs <= 0 && e.sp != nil && now.Sub(e.last) >= m.opt.IdleAfter {
			delete(m.ev.idx, id)
			closing = append(closing, e)
		}
	}
	m.ev.mu.Unlock()
	for _, e := range closing {
		m.closeSpace(e.sp)
	}
}

// --- restoring -------------------------------------------------------------------------

// ensureRestored makes the space's files exist: it starts a restore (or joins
// the one that runs) and waits for it, up to Options.RestoreWait; then
// *RestoringError.
func (m *Manager) ensureRestored(ctx context.Context, id string) error {
	by := restoreBy(ctx)
	op, err := m.startRestore(ctx, id, by)
	if err != nil {
		return err
	}
	if by != ByController {
		m.noteRestoreOpen(ctx, id, op)
	}
	wait := m.opt.RestoreWait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-op.done:
		return op.err
	case <-t.C:
		return &RestoringError{Phase: op.getPhase(), ETA: m.restoreETA(ctx, id, op.getPhase())}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startRestore starts the restore of the space, or joins the one that runs, and
// does not wait for it. by is who asked: a user's id, or "controller".
func (m *Manager) startRestore(ctx context.Context, id, by string) (*restoreOp, error) {
	op, _, err := m.startRestoreOp(ctx, id, by, false)
	return op, err
}

// startRestoreOp is startRestore; prefetch starts the restore for the prefetch
// (no turn among the restores people wait for, and only for a space that is
// evicted: nil, with no error, when there is nothing to do). created says that
// this call started it.
func (m *Manager) startRestoreOp(ctx context.Context, id, by string, prefetch bool) (op *restoreOp, created bool, err error) {
	m.ev.mu.Lock()
	defer m.ev.mu.Unlock()
	if m.ev.gone[id] {
		return nil, false, ErrNotFound
	}
	op = m.ev.restores[id]
	if prefetch && (op != nil || !m.ev.evicted[id]) {
		return nil, false, nil
	}
	if f := m.ev.failed[id]; op == nil && f != nil {
		// A restore failed a moment ago: it is not tried again yet.
		if left := m.restoreBackoff(f.n) - time.Since(f.at); left > 0 {
			e := *f.err
			e.RetryAfter = left
			return nil, false, &e
		}
	}
	if op == nil && m.ev.archiving[id] {
		// The index of an archive is being removed: the restore takes its turn after it.
		return nil, false, &RestoringError{Phase: "waiting", ETA: m.restoreETA(ctx, id, "waiting")}
	}
	if op == nil {
		_, archived := m.ev.archived[id]
		op = &restoreOp{done: make(chan struct{}), by: by, archived: archived, prefetch: prefetch}
		op.setPhase("waiting")
		m.ev.restores[id] = op
		if !prefetch {
			m.ev.waiting++
		}
		if !m.goBg(func() { m.runRestore(id, op) }) {
			// Closed meanwhile: the waiters are told, nothing is restored.
			delete(m.ev.restores, id)
			if !prefetch {
				m.ev.waiting--
			}
			return nil, false, errClosed
		}
		created = true
	}
	return op, created, nil
}

type restoreByKey struct{}

// WithRestoreBy marks ctx as that of a request made by a person (a user id), so
// that a restore it starts says who asked for it (the audit row of an
// archived space coming back).
func WithRestoreBy(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, restoreByKey{}, userID)
}

func restoreBy(ctx context.Context) string {
	if v, _ := ctx.Value(restoreByKey{}).(string); v != "" {
		return v
	}
	return ByController
}

func (m *Manager) runRestore(id string, op *restoreOp) {
	// Taking a turn: at most two restores run at a time (a prefetch has its own,
	// see prefetch.go: a restore someone waits for never queues behind it).
	if !op.prefetch {
		m.ev.sem <- struct{}{}
		m.ev.mu.Lock()
		m.ev.waiting--
		m.ev.mu.Unlock()
	}
	deadline := m.opt.RestoreDeadline
	if deadline <= 0 {
		deadline = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(m.closedCtx(), deadline)
	m.ev.mu.Lock()
	op.cancel = cancel
	m.ev.mu.Unlock()
	if op.archived {
		if st, err := store.GetSpaceStorage(ctx, m.opt.Store.Q(), id); err == nil {
			op.restoreBytes = st.RestoreBytes
		}
	}
	op.err = m.restore(ctx, id, op)
	if op.err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		op.err = &RestoreFailed{Msg: "The remote repository did not answer in time.", Err: op.err}
	}
	cancel()
	if !op.prefetch {
		<-m.ev.sem
	}
	m.ev.mu.Lock()
	delete(m.ev.restores, id)
	counted, tenant, since := op.counted, op.tenant, op.since
	if op.err == nil {
		delete(m.ev.failed, id)
	} else {
		// Remembered, so that requests meanwhile answer at once instead of
		// starting a restore that is likely to fail again.
		f := m.ev.failed[id]
		if f == nil {
			f = &restoreFail{}
			m.ev.failed[id] = f
		}
		f.at, f.n = time.Now(), f.n+1
		var rf *RestoreFailed
		if errors.As(op.err, &rf) {
			f.err = &RestoreFailed{Msg: rf.Msg, Code: rf.Code, Err: rf.Err}
		} else {
			f.err = &RestoreFailed{Msg: "The space could not be restored.", Err: op.err}
		}
	}
	m.ev.mu.Unlock()
	if op.err == nil && op.archived {
		m.auditArchive(context.WithoutCancel(ctx), true, id, op.restoreBytes, op.by)
	}
	if counted && op.err == nil {
		m.wt.noteWait(m.opt.Now(), tenant, time.Since(since))
	}
	close(op.done)
	if op.err != nil {
		m.log.Warn("could not restore a space", "space", id, "error", op.err)
	}
	// A turn is free, or the restores people waited for are done: the prefetch
	// goes on.
	if op.prefetch {
		m.prefetchDone(id)
	} else {
		m.pumpPrefetch()
	}
}

// noteRestoreOpen counts a person's open of a space that had to be restored, once
// for the restore however many look at it, and starts the clock of its wait. The
// space counts as used from now (the use that waits for the restore), so the
// request that follows it does not count a second open.
func (m *Manager) noteRestoreOpen(ctx context.Context, id string, op *restoreOp) {
	m.ev.mu.Lock()
	done := op.counted
	m.ev.mu.Unlock()
	if done {
		return
	}
	tenant := m.tenantOfSpace(ctx, id)
	now := time.Now()
	m.ev.mu.Lock()
	if op.counted {
		m.ev.mu.Unlock()
		return
	}
	op.counted, op.tenant, op.since = true, tenant, now
	m.ev.mu.Unlock()
	at := m.opt.Now()
	m.wt.noteOpen(at, tenant, true)
	m.st.touchMu.Lock()
	if m.st.used == nil {
		m.st.touched, m.st.used = map[string]time.Time{}, map[string]time.Time{}
	}
	m.st.used[id] = at
	m.st.touchMu.Unlock()
}

// restore makes the clone of an evicted space again, in a directory of its
// own, and moves it into place when it is complete: a failure leaves no half
// clone. Nothing about the space's records changes but its cache state.
func (m *Manager) restore(ctx context.Context, id string, op *restoreOp) error {
	if !m.isEvicted(id) {
		return nil
	}
	if m.restoreStopped(id) {
		return errSpaceGone
	}
	if err := m.evictHook("restore:start"); err != nil {
		return err
	}
	rem, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent)
	if err != nil || !rem.Connected() {
		return &RestoreFailed{Msg: "The space has no remote repository to restore it from.", Err: err}
	}
	root, state := m.paths(id)
	// A directory with no repository in it is set aside whole before anything
	// else; the space is fetched again as if the directory were gone.
	if err := m.setAsideLostTree(ctx, id, root); err != nil {
		return err
	}
	if err := os.MkdirAll(m.restoringDir(), 0o755); err != nil {
		return err
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(m.restoringDir(), id+"."+hex.EncodeToString(rnd[:]))
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(tmp)
		}
	}()
	disk, err := os.Open(tmp) // for flushRepo
	if err != nil {
		return err
	}
	defer disk.Close()
	partial := m.wantPartial(ctx, id, rem)
	watch := m.watchFilter(rem.URL, m.opt.RemoteRunner)
	op.setPhase("fetching")
	fetchStart := time.Now()
	repo := gitstore.New(gitstore.Options{Dir: tmp, Runner: watch, Cred: m.credential(id, rem), NetTimeout: m.opt.NetTimeout, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	if err := repo.Init(ctx, rem.Branch); err != nil {
		return err
	}
	if err := repo.SetRemote(ctx, rem.URL); err != nil {
		return err
	}
	var ferr error
	if partial {
		ferr = repo.FetchFiltered(ctx, rem.Branch, true)
		if ferr != nil && watch.refused.Load() {
			// The host does not filter after all (it is marked so now): the whole of it.
			ferr = repo.Fetch(ctx, rem.Branch, true)
		}
	} else {
		ferr = repo.Fetch(ctx, rem.Branch, true)
	}
	if ferr != nil {
		if gitstore.IsNoBranch(ferr) {
			m.noteNoBranch(id, rem.Branch)
			return &RestoreFailed{Msg: noBranchMsg(rem.Branch), Err: ferr}
		}
		return m.restoreFailure(id, ferr)
	}
	tip := repo.RemoteTip(ctx, rem.Branch)
	if tip == "" {
		m.noteNoBranch(id, rem.Branch)
		return &RestoreFailed{Msg: noBranchMsg(rem.Branch)}
	}
	// The branch is there: the error of a restore before this one that did not
	// find it is taken back (and only that error). It is done here, before the
	// clone is in place, so that no stop can leave it behind a space that is
	// never restored again; a failure from here on records its own state.
	m.clearNoBranch(context.WithoutCancel(ctx), id, rem.Branch)
	if partial {
		if err := repo.PrefetchMove(ctx, "", tip); err != nil {
			return m.restoreFailure(id, err)
		}
	}
	m.noteFetchRate(ctx, tmp, fetchStart)
	if err := m.evictHook("restore:fetched"); err != nil {
		return err
	}
	op.setPhase("checkout")
	if err := repo.ResetHard(ctx, tip); err != nil {
		return err
	}
	// The history the server accepted must be in the one the remote has now,
	// else the remote was rewritten while the space was evicted: the clone is
	// restored as the remote has it and the space shows "rewritten" as at any
	// other time, to be accepted by its owner.
	if lg := rem.LastGood; lg != "" {
		if anc, err := repo.IsAncestor(ctx, lg, tip); err == nil && anc {
			repo.WriteLastGood(ctx, rem.Branch, tip)
		}
	} else {
		repo.WriteLastGood(ctx, rem.Branch, tip)
	}
	// What the work trees set aside have that the tip does not, kept in refs of
	// this clone; and the journal of the state directory, which records changes
	// of a clone that is not this one, is cleared (see refetch.go).
	kept, err := m.keepAsideTrees(ctx, id, repo, tip, rem.LastGood)
	if err != nil {
		return err
	}
	if err := m.evictHook("refetch:kept"); err != nil {
		return err
	}
	if kept.journalRecords, err = space.ClearJournal(state); err != nil {
		return err
	}
	if kept.journalRecords > 0 {
		m.log.Warn("the journal of a space that is restored had records of a clone that is gone; it is cleared", "space", id, "records", kept.journalRecords)
	}
	if err := m.evictHook("refetch:journal"); err != nil {
		return err
	}
	op.setPhase("indexing")
	tree, err := repo.ListTree(ctx, tip)
	if err != nil {
		return err
	}
	restored, known, err := space.RestoreStamps(tmp, filepath.Join(state, "index.db"), tree)
	if err != nil {
		return err
	}
	if err := m.evictHook("restore:stamped"); err != nil {
		return err
	}
	// The clone is whole and nothing writes to it any more: it goes on the disk
	// before its rename, so that a power cut leaves all of it in place or none.
	if err := m.flushRepo(ctx, repo, disk, tmp, "."); err != nil {
		return err
	}
	disk.Close()
	// In place: the index-only handle goes first (the index is opened again by
	// the full space), then one rename. From here on no request is given a new
	// one: it answers restoring (see acquireIndex).
	m.ev.mu.Lock()
	op.indexClosed = true
	m.ev.mu.Unlock()
	m.closeIndexOnly(id)
	if err := m.evictHook("restore:closed"); err != nil {
		return err
	}
	if _, err := os.Lstat(root); err == nil {
		return errors.New("the directory of the space exists while it is being restored")
	}
	if m.restoreStopped(id) {
		return errSpaceGone // deleted meanwhile: its live place stays empty
	}
	if err := os.Rename(tmp, root); err != nil {
		return err
	}
	ok = true
	// Until the rename is on the disk too, the trees set aside may be all there
	// is after a power cut: they stay until the next start (recoverLostGit).
	placed := m.syncDir(filepath.Dir(root))
	if placed != nil {
		m.log.Error("could not make the place of a restored space durable; the trees set aside stay until the next start", "space", id, "error", placed)
	}
	cache := store.CacheFull
	if partial {
		cache = store.CachePartial
	}
	m.ev.mu.Lock()
	delete(m.ev.evicted, id)
	delete(m.ev.archived, id)
	m.ev.mu.Unlock()
	if err := m.evictHook("refetch:placed"); err != nil {
		return err
	}
	// Told, and the trees set aside removed when nothing is left in them that
	// only they hold (removeAsideTrees). A failure leaves them where they are
	// for the next start (recoverLostGit).
	told := true
	if len(kept.trees) > 0 {
		if err := m.tellRefetched(context.WithoutCancel(ctx), id, kept); err != nil {
			told = false
			m.log.Error("could not tell the owners that a space was fetched again; the trees set aside stay until the next start", "space", id, "error", err)
		}
	}
	if err := m.setCacheState(context.WithoutCancel(ctx), id, cache); err != nil {
		m.log.Warn("could not record that a space was restored", "space", id, "error", err)
	}
	// From now on the controller leaves it alone for protectHours.
	if err := store.NoteRestored(context.WithoutCancel(ctx), m.opt.Store.Q(), id, m.opt.Now()); err != nil {
		m.log.Warn("could not record when a space was restored", "space", id, "error", err)
	}
	if err := m.evictHook("refetch:told"); err != nil {
		return err
	}
	if told && placed == nil && len(kept.trees) > 0 {
		m.removeAsideTrees(id, root, kept)
	}
	m.log.Info("restored a space", "space", id, "files", len(tree), "stamps", restored, "known", known, "partial", partial)
	if err := m.evictHook("restore:done"); err != nil {
		return err
	}
	m.goBg(func() {
		m.evictHook("resize:start")
		ctx, cancel := context.WithTimeout(m.closedCtx(), time.Minute)
		defer cancel()
		m.Resize(ctx, store.AllTenants(), id) // the size of the clone is a measurement of its own (a full one only counts for the quotas)
	})
	return nil
}

// errSpaceGone: the space is being deleted; its restore stops.
var errSpaceGone = errors.New("the space is being deleted")

func (m *Manager) restoreStopped(id string) bool {
	m.ev.mu.Lock()
	defer m.ev.mu.Unlock()
	return m.ev.gone[id]
}

// stopRestores keeps a space that is being deleted from being restored from its
// remote (3.1): no restore starts for it from now on, one that runs is cancelled
// and waited for (it puts nothing at the space's live place once stopped), and
// its index-only handle is closed. allowRestores undoes it, for a deletion
// that did not happen or a space that comes back from the bin.
func (m *Manager) stopRestores(ctx context.Context, id string) error {
	m.ev.mu.Lock()
	if m.ev.gone == nil {
		m.ev.gone = map[string]bool{}
	}
	m.ev.gone[id] = true
	delete(m.ev.kept, id)
	op := m.ev.restores[id]
	var cancel context.CancelFunc
	if op != nil {
		cancel = op.cancel
	}
	m.ev.mu.Unlock()
	if op != nil {
		if cancel != nil {
			cancel()
		}
		select {
		case <-op.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.closeIndexOnly(id)
	return nil
}

func (m *Manager) allowRestores(id string) {
	m.ev.mu.Lock()
	delete(m.ev.gone, id)
	delete(m.ev.failed, id) // a restore stopped by the deletion is no failure
	m.ev.mu.Unlock()
}

// restoreFailure turns a failed fetch into the refusal people see, and notes
// it on the remote's state as a failed pull would.
func (m *Manager) restoreFailure(id string, err error) error {
	msg, code := "the remote repository cannot be reached", ""
	var ne *gitstore.NetError
	if errors.As(err, &ne) {
		msg = gitstore.Scrub(ne.Msg)
	}
	state, kind := store.RemoteOffline, ""
	var ce *gitstore.CredentialError
	switch {
	case errors.As(err, &ce) && ce.Code != "" && !ce.Offline:
		state, kind, code = store.RemoteError, ce.Code, ce.Code
	case gitstore.KindOf(err) == gitstore.KindAuth:
		state, kind = store.RemoteError, space.KindAuth
	case gitstore.KindOf(err) == gitstore.KindHostKey:
		state, kind = store.RemoteError, space.KindHostKey
	}
	m.noteRemote(id, state, kind, msg)
	return &RestoreFailed{Msg: msg, Code: code, Err: err}
}

// noteRemoteError records an error of the remote that a restore found, as long
// as the remote does not already say something that needs more attention.
func (m *Manager) noteRemoteError(id, kind, msg string) {
	m.noteRemote(id, store.RemoteError, kind, msg)
}

func (m *Manager) noteRemote(id, state, kind, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if cur, gerr := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent); gerr == nil && cur.State != store.RemoteRewritten && !(cur.State == store.RemoteError && cur.ErrorKind == space.KindRescued) {
		store.UpdateRemoteStatus(ctx, m.opt.Store.Q(), id, store.RoleContent, store.RemoteStatus{State: state, ErrorKind: kind, LastError: msg, LastGood: cur.LastGood, RemoteTip: cur.RemoteTip}, m.opt.Now())
		m.setSync(id, state)
	}
}

// --- evicting --------------------------------------------------------------------------

// EvictOptions say which rules apply to one eviction.
type EvictOptions struct {
	// AdminRequest: the administrator asked (POST …/evict): minIdleHours does
	// not apply. Every rule about what is on the remote does.
	AdminRequest bool
}

// Evict removes the clone of one space if all the rules allow it (see the top
// of this file). It returns ErrNotEvictable for a local, pinned or already
// evicted space, a busy error (BusyMessage says why) when something keeps it
// here, and a *RestoreFailed-like unavailable error when the remote cannot be
// asked.
func (m *Manager) Evict(ctx context.Context, id string, o EvictOptions) error {
	if m.single != nil {
		return ErrNotFound
	}
	if err := m.loadEvicted(ctx); err != nil {
		return err
	}
	q := m.opt.Store.Q()
	if _, err := store.GetSpace(ctx, q, store.AllTenants(), id); err != nil { // the eviction is the site's, by space id
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	// Its public pages are read from the files on this server: never evicted (5.11).
	if has, err := m.hasPublicPages(ctx, id); err != nil {
		return err
	} else if has {
		return fmt.Errorf("%w: it has public pages, or pages somebody opened by a link lately", ErrNotEvictable)
	}
	st, err := store.GetSpaceStorage(ctx, q, id)
	if err != nil {
		return err
	}
	rem, err := store.GetRemote(ctx, q, id, store.RoleContent)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !rem.Connected()) {
		return fmt.Errorf("%w: it does not follow a remote repository, so it is the only copy of its pages", ErrNotEvictable)
	}
	if err != nil {
		return err
	}
	if st.Pinned {
		return fmt.Errorf("%w: it is pinned", ErrNotEvictable)
	}
	if st.Cache == store.CacheEvicted || m.isEvicted(id) {
		return fmt.Errorf("%w: it is evicted already", ErrNotEvictable)
	}
	if m.storageMoving(id) {
		return busyf("It is being moved to another storage place.")
	}
	if rem.State != store.RemoteOK {
		return busyf("Its remote repository is %s, so what the space holds cannot be checked against it.", rem.State)
	}
	if n, err := store.CountDrafts(ctx, q, id); err != nil {
		return err
	} else if n > 0 {
		return busyf("It has %d draft(s) not yet committed.", n)
	}
	m.ev.roundMu.Lock()
	defer m.ev.roundMu.Unlock()

	// Held: nothing can open it from here until it is released.
	release, sp, err := m.holdForEviction(id)
	if err != nil {
		return err
	}
	released := false
	done := func() {
		if !released {
			released = true
			release()
		}
	}
	defer done()
	if sp != nil {
		// A request, a draft sweep or a pull holds a space that is open (that
		// is a reference); this one is not held by anything. Its pending
		// changes are committed, then it is closed.
		if err := sp.Flush(); err != nil {
			return busyf("Its pending changes could not be committed yet.")
		}
		if err := m.closeSpace(sp); err != nil {
			return busyf("It could not be closed cleanly: %v.", err)
		}
	}
	if err := m.evictHook("held"); err != nil {
		return err
	}
	if !o.AdminRequest {
		// minIdleHours, once more, now that nobody else can use it.
		hours := m.Storage().Advanced.ProtectHours
		if m.opt.Now().Sub(m.lastUsed(st.LastUsed, id)) < time.Duration(hours)*time.Hour {
			return busyf("It was used within the last %d hours.", hours)
		}
	}
	root, state := m.paths(id)
	if err := m.verifyOnRemote(ctx, id, root, state, rem); err != nil {
		return err
	}
	if err := m.verifyAssets(ctx, id); err != nil {
		return err
	}
	if err := m.evictHook("verified"); err != nil {
		return err
	}
	q = m.opt.Store.Q()
	if err := m.setCacheState(ctx, id, store.CacheEvicting); err != nil {
		return err
	}
	if err := m.evictHook("marked"); err != nil {
		return err
	}
	if err := os.MkdirAll(m.evictDir(), 0o755); err != nil {
		return err
	}
	var rnd [6]byte
	rand.Read(rnd[:])
	aside := filepath.Join(m.evictDir(), id+"."+hex.EncodeToString(rnd[:]))
	if err := os.Rename(root, aside); err != nil {
		m.setCacheState(ctx, id, st.Cache) // nothing was touched
		return err
	}
	// Until the rename is on the disk, a power cut may bring the clone back in its
	// place: with files missing, if it was being deleted, which would be taken for
	// deletions of pages. It stays whole then, until a start that can flush it.
	moved := m.syncDir(filepath.Dir(root))
	if moved != nil {
		m.log.Error("could not make the move of an evicted clone durable; it stays set aside until the next start", "space", id, "path", aside, "error", moved)
	}
	if err := m.evictHook("moved"); err != nil {
		return err
	}
	m.ev.mu.Lock()
	m.ev.evicted[id] = true
	m.ev.mu.Unlock()
	if err := m.setCacheState(ctx, id, store.CacheEvicted); err != nil {
		return err
	}
	if err := m.evictHook("recorded"); err != nil {
		return err
	}
	if moved != nil {
		// told above
	} else if err := os.RemoveAll(aside); err != nil {
		m.log.Warn("could not remove the clone of an evicted space", "space", id, "path", aside, "error", err)
	}
	if err := m.evictHook("removed"); err != nil {
		return err
	}
	// The cached attachments of the space go with it, and its handle on the
	// attachment repository; the repository's table stays for the next open.
	m.forgetAssetRepo(id)
	if c := m.AssetCache(); c != nil && m.single == nil {
		if err := c.DropSpace(id); err != nil {
			m.log.Warn("could not remove the cached attachments of an evicted space", "space", id, "error", err)
		}
	}
	// What was measured of the clone is gone; the index is measured again.
	m.noteEvictedSize(ctx, id)
	m.log.Info("evicted a space", "space", id)
	return nil
}

// syncDir makes a rename durable where the platform allows: a file system that
// has no flush of a folder (some of those over a network) has nothing more to do.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) {
		err = nil
	}
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// mkdirDurable makes a folder below the data directory and puts its place on
// the disk: the entry of each folder on the way to it.
func (m *Manager) mkdirDurable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	top := filepath.Clean(m.opt.DataDir)
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		if err := m.syncDir(p); err != nil {
			return err
		}
		if p == top || p == filepath.Dir(p) {
			return nil
		}
	}
}

func (m *Manager) syncDir(dir string) error {
	if m.opt.SyncDir != nil {
		return m.opt.SyncDir(dir)
	}
	return syncDir(dir)
}

// SyncFS puts everything written to the file system d is on, on the disk;
// errors.ErrUnsupported where the system has no such call.
func SyncFS(d *os.File) error { return syncFS(d) }

// flushRepo puts on the disk what was written to the repository at dir: what
// git and the system leave in memory for a while. d is the directory, opened
// before anything was written, so that a write that failed since is an error
// here too.
//
// Where the system can, it is one call for the whole file system, which costs a
// fraction of a flush for each file of a large space. Elsewhere it is every file
// under sub ("." for all) and the folders on the way to them.
func (m *Manager) flushRepo(ctx context.Context, repo *gitstore.Repo, d *os.File, dir, sub string) error {
	flush := syncFS
	if m.opt.SyncFS != nil {
		flush = m.opt.SyncFS
	}
	if err := flush(d); !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	var paths []string
	err := filepath.WalkDir(filepath.Join(dir, sub), func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		paths = append(paths, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		return err
	}
	return repo.FlushFiles(ctx, paths, false)
}

// flushClone is flushRepo for a clone nothing writes to any more.
func (m *Manager) flushClone(ctx context.Context, dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return m.flushRepo(ctx, gitstore.New(gitstore.Options{Dir: dir}), d, dir, ".")
}

func (m *Manager) noteEvictedSize(ctx context.Context, id string) {
	q := m.opt.Store.Q()
	store.NoteCloneGone(ctx, q, id, m.opt.Now())
	_, state := m.paths(id)
	if n, err := dirSize(ctx, state); err == nil {
		store.SetSpaceIndexBytes(ctx, q, id, n)
	}
}

// holdForEviction takes hold of a space so that nothing can open it, failing
// with a busy error when a request, a sweep or a pull holds it. It returns
// the release function and the space if it was open (not yet closed).
func (m *Manager) holdForEviction(id string) (release func(), sp *space.Space, err error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, errClosed
	}
	e := m.open[id]
	if e != nil {
		select {
		case <-e.done:
		default:
			m.mu.Unlock()
			return nil, nil, busyf("It is being opened.")
		}
		if e.refs > 0 || e.closing != nil {
			m.mu.Unlock()
			return nil, nil, busyf("A request or a sync is using it right now.")
		}
		sp = e.sp
	} else {
		e = &opening{done: make(chan struct{}), last: m.opt.Now()}
		close(e.done)
		m.open[id] = e
	}
	closing := make(chan struct{})
	e.closing = closing
	m.mu.Unlock()
	release = func() {
		m.mu.Lock()
		if m.open[id] == e {
			delete(m.open, id) // closed, or never opened: the next request opens it from disk
		}
		close(closing)
		m.mu.Unlock()
	}
	return release, sp, nil
}

// verifyOnRemote checks, with the space closed and held, that everything the
// space has is on its remote. It never changes anything but the clone's
// remote-tracking refs.
func (m *Manager) verifyOnRemote(ctx context.Context, id, root, state string, rem *store.Remote) error {
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return busyf("Its directory is not there.")
	}
	if why := space.StateClean(state); why != "" {
		return busyf("%s.", why)
	}
	repo := gitstore.New(gitstore.Options{Dir: root, Runner: m.opt.RemoteRunner, Cred: m.credential(id, rem), NetTimeout: m.opt.NetTimeout, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe})
	if what, err := repo.Busy(ctx); err != nil {
		return busyf("The clone could not be looked at: %v.", gitstore.Scrub(err.Error()))
	} else if what != "" {
		return busyf("The clone is in the middle of a %s.", what)
	}
	if mod, err := repo.ModifiedTracked(ctx); err != nil {
		return busyf("The clone could not be looked at: %v.", gitstore.Scrub(err.Error()))
	} else if len(mod) > 0 {
		sort.Strings(mod)
		return busyf("The clone has changes that are not committed (%s).", strings.Join(mod[:min(3, len(mod))], ", "))
	}
	head := repo.Head(ctx)
	if head == "" {
		return busyf("It has no commit.")
	}
	files, err := onlyHere(ctx, repo, head, root)
	var unread *fs.PathError
	switch {
	case errors.As(err, &unread):
		rel, rerr := filepath.Rel(root, unread.Path)
		if rerr != nil {
			rel = "a folder"
		}
		return m.keptFor(id, "unread", fmt.Sprintf("The clone could not be looked at: %s: %v.", strconv.QuoteToGraphic(filepath.ToSlash(rel)), unread.Err))
	case err != nil:
		return busyf("The clone could not be looked at: %v.", gitstore.Scrub(err.Error()))
	case len(files) > 0:
		sort.Strings(files)
		names := files[:min(3, len(files))]
		for i := range names {
			names[i] = strconv.QuoteToGraphic(names[i])
		}
		return m.keptFor(id, "files", fmt.Sprintf("The clone has %d file(s) no commit has (%s).", len(files), strings.Join(names, ", ")))
	}
	m.ev.mu.Lock()
	delete(m.ev.kept, id)
	m.ev.mu.Unlock()
	if refs, err := repo.UnpushedRefs(ctx); err != nil {
		return busyf("The clone could not be looked at: %v.", gitstore.Scrub(err.Error()))
	} else if len(refs) > 0 {
		return busyf("It holds commits that were set aside because they never reached the remote (%s).", refs[0])
	}
	// Ask the remote now, not the last time someone did.
	fetchCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := repo.Fetch(fetchCtx, rem.Branch, false); err != nil {
		return m.evictUnreachable(err)
	}
	lastGood := repo.ReadLastGood(ctx, rem.Branch)
	if lastGood == "" {
		lastGood = rem.LastGood
	}
	if _, err := repo.CheckRemote(ctx, rem.Branch, lastGood); err != nil {
		var hr *gitstore.HistoryRewrittenError
		if errors.As(err, &hr) {
			return busyf("The history of the remote was rewritten.")
		}
		if errors.Is(err, gitstore.ErrNoBranch) {
			return busyf("The remote has no branch %s any more.", rem.Branch)
		}
		return busyf("The remote could not be checked: %v.", gitstore.Scrub(err.Error()))
	}
	tip := repo.RemoteTip(ctx, rem.Branch)
	if tip == "" {
		return busyf("The remote's branch is not known.")
	}
	anc, err := repo.IsAncestor(ctx, head, tip)
	if err != nil {
		return busyf("The remote could not be checked: %v.", gitstore.Scrub(err.Error()))
	}
	if !anc {
		n, _ := repo.CountNotIn(ctx, tip)
		return busyf("%d commit(s) of the space are not on the remote.", n)
	}
	return nil
}

// onlyHere lists the files of a clone that its commit lacks, whether a rule of
// a .gitignore hides them or not: what would be lost with the clone. The disk
// is asked, not Git, which passes over a folder it cannot read and, once the
// attachments of a space were moved out, over all of assets/.
//
// The server keeps the index, the journal and all else it can make again out
// of the work tree, but for the file it writes next to another before it moves
// it into place: one that a stop left is not listed.
func onlyHere(ctx context.Context, repo *gitstore.Repo, commit, root string) ([]string, error) {
	es, err := repo.ListTree(ctx, commit)
	if err != nil {
		// As text: a git that cannot be started is a path error too, and only one
		// of the walk says that something in the clone cannot be read.
		return nil, errors.New(err.Error())
	}
	has := make(map[string]bool, len(es))
	for _, e := range es {
		has[e.Path] = e.Type == "blob" // of a repository inside this one the commit has the id alone
	}
	var files []string
	// With the separator a root that is a link to a folder is followed.
	err = filepath.WalkDir(root+string(filepath.Separator), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if n := d.Name(); d.IsDir() || has[filepath.ToSlash(rel)] || d.Type().IsRegular() && strings.HasPrefix(n, ".") && strings.Contains(n, gitstore.TempMark) {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return ctx.Err()
	})
	return files, err
}

// keptFor is the busy error of a clone that is kept for what is in it, until
// somebody has seen to that. Each kind of reason is logged once, not with every
// round that finds it again; anew after a check that found nothing.
func (m *Manager) keptFor(id, kind, why string) error {
	m.ev.mu.Lock()
	told := m.ev.kept[id]
	if m.ev.kept == nil {
		m.ev.kept = map[string]string{}
	}
	m.ev.kept[id] = kind
	m.ev.mu.Unlock()
	if told != kind {
		m.log.Warn("a clone is kept until somebody has seen to its files", "space", id, "why", why)
	}
	return busyf("%s", why)
}

// evictUnreachable maps a failed fetch to the answer of POST …/evict: the
// space is not evicted without checking that the remote has everything.
func (m *Manager) evictUnreachable(err error) error {
	msg := "the remote repository cannot be reached"
	var ne *gitstore.NetError
	if errors.As(err, &ne) {
		msg = gitstore.Scrub(ne.Msg)
	}
	return &space.UnavailableError{Msg: msg + "; the space is not evicted without checking that the remote has everything.", Err: err}
}

// --- the rounds ---------------------------------------------------------------------------

// StampUnused gives the spaces that were never used since the column exists
// the time of now, so that an upgrade does not make every space look idle.
func (m *Manager) StampUnused(ctx context.Context) {
	if _, err := m.opt.Store.Q().Exec(ctx, `UPDATE spaces SET last_used = ? WHERE last_used = 0`, m.opt.Now().UnixMilli()); err != nil {
		m.log.Warn("could not note the time of the spaces that were never used", "error", err)
	}
}

// evictDaysOf is the days a space must have gone unopened to be evicted in
// the band: evictDays in the normal band, evictDaysElevated from elevated up.
func evictDaysOf(a StorageAdvanced, b Band) int {
	if b >= BandElevated {
		return a.EvictDaysElevated
	}
	return a.EvictDays
}

// EvictRound is one round of eviction at the present band: the spaces not
// opened for the band's days (evictDays, evictDaysElevated from the elevated
// band up). A space used within protectHours is never chosen. The candidates
// come from one query; the checks that need a clone are made one space at a
// time, by Evict. It returns what stopped it, not what it skipped (a space
// that is not evictable now is looked at again when its turn comes, see
// candidates).
func (m *Manager) EvictRound(ctx context.Context) error {
	_, _, err := m.evictRound(ctx)
	return err
}

// evictRound is EvictRound with what it evicted: how many spaces and the
// bytes of their clones, each noted for the controller's list of reclaims.
func (m *Manager) evictRound(ctx context.Context) (spaces int, bytes int64, err error) {
	if m.single != nil {
		return 0, 0, nil
	}
	adv := m.Storage().Advanced
	band := m.Band()
	cands, looked, err := m.candidates(ctx, stepEvict, band, adv)
	if err != nil {
		return 0, 0, err
	}
	for _, c := range m.rank(ctx, stepEvict, cands, band, adv, 0) {
		if ctx.Err() != nil {
			return spaces, bytes, ctx.Err()
		}
		err := m.Evict(ctx, c.ID, EvictOptions{})
		switch {
		case err == nil:
			spaces++
			bytes += c.CloneBytes
			m.noteReclaim(Reclaim{At: m.opt.Now(), Step: StepEvict, SpaceID: c.ID, SpaceName: c.Name, Bytes: c.CloneBytes})
		case errors.Is(err, ErrBusy), errors.Is(err, ErrNotEvictable):
			m.log.Debug("a space is not evicted now", "space", c.ID, "why", err.Error())
		default:
			var ue *space.UnavailableError
			if errors.As(err, &ue) {
				continue // its remote is down: when its turn comes again
			}
			if ctx.Err() == nil {
				m.log.Warn("could not evict a space", "space", c.ID, "error", err)
			}
		}
	}
	looked()
	return spaces, bytes, nil
}

// Pin keeps the space's files on the server: it is never evicted, an evicted
// one is restored, and (milestone 3.1 Part 1) its clone is made full when the
// remote can be reached. A pinned local space is the same as an unpinned one.
func (m *Manager) SetPinned(ctx context.Context, id string, pinned bool) error {
	if err := store.SetSpacePinned(ctx, m.opt.Store.Q(), id, pinned); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	if pinned {
		m.afterPin(ctx, id)
	} else {
		m.notePinned(id, false)
	}
	return nil
}

// PinWithin is SetPinned(true) held to a limit: the space is pinned only if its
// tenant's pins, with this one, stay within limit, checked and set in one
// transaction. It reports whether it pinned, and what the pins would take.
func (m *Manager) PinWithin(ctx context.Context, id, tenant string, limit int64) (bool, int64, error) {
	pinned, used, err := store.PinSpaceWithin(ctx, m.opt.Store.Q(), id, tenant, limit)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, 0, ErrNotFound
		}
		return false, 0, err
	}
	if pinned {
		m.afterPin(ctx, id)
	}
	return pinned, used, nil
}

// afterPin is what pinning does besides the row: the manager's note of it, and
// the clone made full when the remote can be reached.
func (m *Manager) afterPin(ctx context.Context, id string) {
	m.notePinned(id, true)
	if rem, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleContent); err == nil && rem.Connected() {
		m.makeFullSoon(id)
	}
}

// SetExempt leaves one space out of the requirement of a remote.
func (m *Manager) SetExempt(ctx context.Context, id string, exempt bool) error {
	if err := store.SetSpaceExempt(ctx, m.opt.Store.Q(), id, exempt); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	m.dropFacts(id)
	return nil
}
