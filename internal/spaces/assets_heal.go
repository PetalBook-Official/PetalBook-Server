package spaces

// The clone of an attachment repository that a power cut left unreadable is
// made again from the remote. It holds nothing that is not there: a file counts
// only once it is pushed, what a move copies is read from the space, and the
// scratch repositories inside it are of requests that were not answered yet.

import (
	"context"
	"errors"
	"os"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/assetrepo"
	"petalbook.app/server/internal/store"
)

const (
	// healAgain is how long after a rebuild the next one may start: a disk or a
	// remote that leaves the new clone damaged too must not make a loop.
	healAgain = time.Hour
	// healRetry is how long after a clone that could not be fetched the next
	// failure is looked into; after a look that found nothing it is this long,
	// and twice as long after each further one, up to healAgain.
	healRetry = time.Minute
	healLimit = 30 * time.Minute
)

// assetHeal is guarded by assetState.mu.
type assetHeal struct {
	running    chan struct{} // closed when the look under way ends; nil for none
	notBefore  time.Time     // no look before this
	builtUntil time.Time     // no second rebuild before this
	cleanWait  time.Duration // what the last look that found nothing waits
	cleanUntil time.Time     // a failed open is believed healthy until this
	damaged    bool          // found so, and not replaced yet
	refreshing bool          // for a public reader (refreshUnknown)
	refreshAt  time.Time     // no other one before this
	gen        int           // goes up when the clone is replaced or taken away
}

type healOutcome int

const (
	healClean healOutcome = iota // nothing wrong with the clone
	healLater                    // not done; soon again
	healDone                     // the new clone is in place
)

var errAssetsReplaced = errors.New("the attachment repository of the space changed meanwhile")

func errAssetsRebuilding() error {
	return &space.UnavailableError{Msg: "The attachment repository is being made again from its remote; try again later.", Err: assetrepo.ErrDamaged}
}

func errAssetsUnknown() error {
	return &space.UnavailableError{Msg: "What the attachment repository holds is not known at the moment; try again later."}
}

func (m *Manager) healOf(id string) *assetHeal {
	if m.as.heals == nil {
		m.as.heals = map[string]*assetHeal{}
	}
	h := m.as.heals[id]
	if h == nil {
		h = &assetHeal{}
		m.as.heals[id] = h
	}
	return h
}

func (m *Manager) assetsDamaged(id string) bool {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	h := m.as.heals[id]
	return h != nil && h.damaged
}

func (m *Manager) setAssetsDamaged(id string, damaged bool) {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	m.healOf(id).damaged = damaged
}

// clearAssetsDamaged is for a clone that was replaced or taken away: a look
// under way says nothing of what comes after it.
func (m *Manager) clearAssetsDamaged(id string) {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	h := m.healOf(id)
	h.damaged = false
	h.gen++
}

// assetsRefreshed records what a refresh that worked found, or what a push is
// about to add. A clone found damaged on which a refresh works is looked at
// again: it may never fail to say so.
func (m *Manager) assetsRefreshed(id string, files bool) error {
	if err := store.SetAssetsFoundEmpty(m.closedCtx(), m.opt.Store.Q(), id, !files); err != nil {
		return err
	}
	if m.assetsDamaged(id) {
		m.healAssets(id)
	}
	return nil
}

// noteClean records a look that found nothing. The caller holds m.as.mu. A
// rebuild's hour is not cut short by it.
func (m *Manager) noteClean(h *assetHeal) {
	h.cleanWait = max(healRetry, min(2*h.cleanWait, healAgain))
	h.cleanUntil = m.opt.Now().Add(h.cleanWait)
	h.notBefore = later(h.cleanUntil, h.builtUntil)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// lookAt runs a look for damage, at most two at once on the server. "" when ctx
// ends first.
func (m *Manager) lookAt(ctx context.Context, look func() string) string {
	select {
	case m.as.looks <- struct{}{}:
	case <-ctx.Done():
		return ""
	}
	defer func() { <-m.as.looks }()
	return look()
}

// lookAtClone says what is wrong with the space's clone, open (r) or not.
func (m *Manager) lookAtClone(ctx context.Context, id string, r *assetrepo.Repo) string {
	if r != nil {
		m.at("assets-look")
		return r.Damage(ctx) // it takes its place itself
	}
	return m.lookAt(ctx, func() string {
		m.at("assets-look")
		row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
		if err != nil {
			return ""
		}
		return assetrepo.Damage(ctx, m.assetsDir(id), row.Branch, m.opt.RemoteRunner)
	})
}

// assetOpenFailed is called when the repository of a space could not be opened:
// when its clone is damaged the answer says it is being made again.
func (m *Manager) assetOpenFailed(ctx context.Context, id string, err error) error {
	if !errors.Is(err, assetrepo.ErrDamaged) && !m.assetsDamaged(id) {
		m.as.mu.Lock()
		h, now := m.healOf(id), m.opt.Now()
		clean := now.Before(h.cleanUntil)
		// A repository that does not open is tried again soon, however long
		// the looks at the open clone had come to wait.
		if h.cleanUntil.After(now.Add(healRetry)) {
			h.cleanWait, h.cleanUntil = 0, now.Add(healRetry)
			h.notBefore = later(h.cleanUntil, h.builtUntil)
		}
		m.as.mu.Unlock()
		if clean || ctx.Err() != nil {
			return err
		}
		if m.lookAtClone(ctx, id, nil) == "" {
			// One cut short found nothing out.
			if ctx.Err() == nil {
				m.as.mu.Lock()
				m.healOf(id).cleanWait = 0
				m.noteClean(m.healOf(id))
				m.as.mu.Unlock()
			}
			return err
		}
	}
	m.setAssetsDamaged(id, true)
	m.healAssets(id)
	return errAssetsRebuilding()
}

// healAssets looks, in the background, at the clone of a repository that
// something failed on, and makes it again when it is damaged. One look runs for
// a space at a time, and requests do not wait for it.
func (m *Manager) healAssets(id string) {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	m.startHeal(id, false)
}

// startHeal is healAssets for a caller that holds m.as.mu. forMove: the look is
// the move's own, which has not begun to use the repository.
func (m *Manager) startHeal(id string, forMove bool) {
	h := m.healOf(id)
	if h.running != nil || m.opt.Now().Before(h.notBefore) {
		return
	}
	done := make(chan struct{})
	h.running = done
	gen := h.gen
	started := m.goBg(func() {
		outcome, damaged, seen := m.healAssetsNow(id, forMove, gen)
		m.as.mu.Lock()
		h.running = nil
		// Said only of the clone that was looked at.
		if outcome == healDone || h.gen == gen && m.as.repos[id] == seen {
			h.damaged = damaged
		}
		switch outcome {
		case healClean:
			if seen == nil {
				h.cleanWait = 0 // not open: not a clone that was healthy all along
			}
			m.noteClean(h)
		case healLater:
			h.notBefore = m.opt.Now().Add(healRetry)
		case healDone:
			h.notBefore = m.opt.Now().Add(healAgain)
			h.builtUntil, h.cleanWait, h.cleanUntil = h.notBefore, 0, time.Time{}
		}
		m.as.mu.Unlock()
		close(done)
	})
	if !started {
		h.running = nil
		close(done)
	}
}

// refreshUnknown refreshes, in the background, a repository whose table a
// public reader found not known: nothing else refreshes it while the space is
// not open. One runs for a space at a time, and not more often than healRetry.
// One that fails starts the look for damage.
func (m *Manager) refreshUnknown(id string, r *assetrepo.Repo) {
	m.as.mu.Lock()
	defer m.as.mu.Unlock()
	h := m.healOf(id)
	if h.refreshing || m.opt.Now().Before(h.refreshAt) {
		return
	}
	h.refreshing = m.goBg(func() {
		ctx, cancel := context.WithTimeout(m.closedCtx(), 2*time.Minute)
		defer cancel()
		r.Refresh(ctx, true)
		m.as.mu.Lock()
		h.refreshing, h.refreshAt = false, m.opt.Now().Add(healRetry)
		m.as.mu.Unlock()
		m.at("assets-public-refreshed")
	})
}

// awaitHeal waits for a look under way, no longer than the caller does.
func (m *Manager) awaitHeal(ctx context.Context, running chan struct{}) error {
	m.at("assets-move-wait")
	select {
	case <-running:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// moveRepo is assetRepo for a move that is about to use the repository. A move
// keeps the rebuild of a damaged clone away, so it makes it itself, here.
func (m *Manager) moveRepo(ctx context.Context, id string) (*assetrepo.Repo, *store.Remote, error) {
	r, row, err := m.assetRepo(ctx, id)
	if err == nil && r != nil {
		if _, _, ferr := r.Refresh(ctx, true); ferr != nil && r.Damage(ctx) != "" {
			err = assetrepo.ErrDamaged
		}
	}
	if !errors.Is(err, assetrepo.ErrDamaged) {
		return r, row, err
	}
	m.as.mu.Lock()
	h := m.healOf(id)
	for h.running != nil {
		running := h.running
		m.as.mu.Unlock()
		if err := m.awaitHeal(ctx, running); err != nil {
			return nil, nil, err
		}
		m.as.mu.Lock()
	}
	if !m.opt.Now().Before(h.builtUntil) {
		h.notBefore = time.Time{}
		m.startHeal(id, true)
	}
	running := h.running
	m.as.mu.Unlock()
	if running != nil {
		if err := m.awaitHeal(ctx, running); err != nil {
			return nil, nil, err
		}
	}
	if r, row, err = m.assetRepo(ctx, id); err != nil || m.assetsDamaged(id) {
		return nil, nil, errors.New("the clone of the attachment repository is damaged and could not be fetched again; start the move again later")
	}
	return r, row, nil
}

// assetsToLetGo is the repository of a space that is about to be disconnected
// or replaced, whose table says whether it has files. While that is not known,
// or the clone is damaged, it may go only if the last refresh that worked found
// it empty and nothing has gone to it since; unless the attachments were moved
// back.
func (m *Manager) assetsToLetGo(ctx context.Context, id string, row *store.Remote) (*assetrepo.Repo, error) {
	r, _, err := m.assetRepo(ctx, id)
	if row.MovedBack() {
		return r, nil
	}
	if err == nil {
		if r == nil {
			return nil, nil
		}
		if !r.Known() {
			// One just connected is known after this.
			r.Refresh(ctx, false)
		}
		if r.Known() && !m.assetsDamaged(id) {
			return r, nil
		}
		err = errAssetsUnknown()
	}
	cur, gerr := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if gerr != nil {
		return nil, gerr
	}
	if cur.FoundEmpty && !cur.HasAssets() {
		return nil, nil
	}
	return nil, err
}

// healAssetsNow is the look and the rebuild. It returns what came of it, and
// whether the clone is still damaged, and the repository it looked at (nil:
// the clone was not open). gen is the clone's when the look began.
func (m *Manager) healAssetsNow(id string, forMove bool, gen int) (outcome healOutcome, damaged bool, cur *assetrepo.Repo) {
	ctx, cancel := context.WithTimeout(m.closedCtx(), healLimit)
	defer cancel()
	row, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if err != nil || row.URL == "" || !forMove && m.moveActive(ctx, row) {
		m.as.mu.Lock()
		defer m.as.mu.Unlock()
		return healLater, m.healOf(id).damaged, m.as.repos[id]
	}
	m.as.mu.Lock()
	cur = m.as.repos[id]
	m.as.mu.Unlock()
	what := m.lookAtClone(ctx, id, cur)
	if what == "" && (ctx.Err() != nil || cur != nil && cur.Closed()) {
		return healLater, m.assetsDamaged(id), cur // cut short: nothing is known
	}
	if what == "" {
		if cur == nil {
			// Whole, and not open: opened for those that found none.
			m.as.mu.Lock()
			h := m.healOf(id)
			h.damaged, h.cleanUntil = false, m.opt.Now().Add(healRetry)
			m.as.mu.Unlock()
			m.assetRepo(ctx, id)
		}
		return healClean, false, cur
	}
	m.as.mu.Lock()
	if h := m.healOf(id); h.gen == gen && m.as.repos[id] == cur {
		h.damaged = true
	}
	m.as.mu.Unlock()
	log := m.log.With("space", id, "repository", "assets")
	log.Warn("the clone of an attachment repository is damaged; fetching it again from the remote", "found", what)
	m.at("assets-heal")
	trial := m.assetsDir(id) + ".heal"
	os.RemoveAll(trial)
	defer os.RemoveAll(trial)
	if err := m.fetchAssetsAgain(ctx, id, trial, row); err != nil {
		log.Warn("could not fetch the attachment repository again; the damaged clone stays and it is tried again later", "error", err)
		return healLater, true, cur
	}
	m.at("assets-heal-swap")
	r, done, err := m.putAssetsBack(ctx, id, trial, row, cur, forMove)
	switch {
	case errors.Is(err, errAssetsReplaced):
		return healLater, true, cur
	case err != nil:
		log.Warn("could not put the new clone of the attachment repository in place", "error", err)
		if done {
			return healDone, false, cur // fetched and in place: a later open opens it
		}
		return healLater, true, cur
	}
	// What went to the remote while it was fetched: until this works, a path
	// the table does not have is not said to be missing.
	r.Distrust()
	if _, _, err := r.Refresh(ctx, true); err != nil {
		log.Warn("could not refresh the new clone of the attachment repository", "error", err)
	}
	log.Info("made the clone of an attachment repository again", "files", r.Count())
	m.mu.Lock()
	var sp *space.Space
	if e := m.open[id]; e != nil {
		select {
		case <-e.done:
			sp = e.sp
		default:
		}
	}
	m.mu.Unlock()
	if files := r.Files(); sp != nil && len(files) <= 5000 {
		var rels []string
		for rel := range files {
			rels = append(rels, rel)
		}
		sp.AssetsAppeared(rels)
	}
	return healDone, false, cur
}

// fetchAssetsAgain makes a clone beside the space's and puts it on the disk. No
// lock is held: requests are answered from the damaged one as far as it goes.
func (m *Manager) fetchAssetsAgain(ctx context.Context, id, trial string, row *store.Remote) error {
	cache := m.AssetCache()
	if cache == nil {
		return errors.New("the attachment cache is not available")
	}
	// What the damaged one knew goes on into the new one.
	repo, err := assetrepo.Open(ctx, assetrepo.Options{
		Space: id, Dir: trial, URL: row.URL, Branch: row.Branch, Cred: m.credential(id, row), Cache: cache,
		Runner: m.opt.RemoteRunner, AllowUnsafe: m.opt.RemotePolicy.AllowUnsafe, NetTimeout: m.opt.NetTimeout,
		FetchFresh: time.Nanosecond, Logger: m.log.With("space", id, "repository", "assets"),
		Before:   assetrepo.ReadSeen(m.assetsDir(id)),
		OnListed: func(lost []assetrepo.Lost, now map[string]string) error { return m.assetsListed(id, lost, now) },
	})
	if err != nil {
		return err
	}
	defer repo.CloseWait()
	if _, _, err := repo.Refresh(ctx, true); err != nil {
		return err
	}
	repo.CloseWait()
	return m.flushClone(ctx, trial)
}

// putAssetsBack swaps the new clone for the damaged one, which is cur (nil:
// it could not be opened), and opens it. done says whether the swap was made.
func (m *Manager) putAssetsBack(ctx context.Context, id, trial string, row *store.Remote, cur *assetrepo.Repo, forMove bool) (r *assetrepo.Repo, done bool, err error) {
	l := m.assetOpenLock(id)
	l.Lock()
	defer l.Unlock()
	// Disconnected, connected anew or being moved since: the new clone may be
	// of what the space no longer has.
	now, err := store.GetRemote(ctx, m.opt.Store.Q(), id, store.RoleAssets)
	if err != nil {
		return nil, false, err
	}
	m.as.mu.Lock()
	open := m.as.repos[id]
	m.as.mu.Unlock()
	if open != cur || now.URL != row.URL || now.Branch != row.Branch || !forMove && m.moveActive(ctx, now) {
		return nil, false, errAssetsReplaced
	}
	m.forgetAssetRepo(id)
	if err := m.exchangeAssetsDir(id, trial, nil); err != nil {
		m.assetRepoLocked(ctx, id) // the old one again, where it opens
		return nil, false, err
	}
	r, _, err = m.assetRepoLocked(ctx, id)
	if err == nil && r == nil {
		err = ErrNoAssets
	}
	return r, true, err
}
