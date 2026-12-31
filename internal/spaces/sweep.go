package spaces

// The sweeper of attachments (internal/store/attachments.go): it deletes the files
// whose row says so and then the row, and gives up those whose time has come, a
// removed one after the days of the undo and one whose upload never ended after a
// day. It goes by the rows alone, and an object id is never used again: a delete that
// is made twice, late, or after a stop takes nothing else.
//
// Each place has a sweeper of its own, so that a bucket that does not answer, or a
// backup that holds the deletes on the disk, does not keep the other waiting.

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/attachstore"
	"petalbook.app/server/internal/store"
)

// sweepBatch is how many files the sweeper takes at a time.
const sweepBatch = 100

// sweptPlaces are the places with a sweeper, in the order of bucketState.sweepers.
var sweptPlaces = [2]string{store.AttachmentsBucket, store.AttachmentsDisk}

// sweeper is the one of a place.
type sweeper struct {
	round sync.Mutex // one round at a time
	once  sync.Once
	wake  chan struct{}
}

func (s *sweeper) wakeCh() chan struct{} {
	s.once.Do(func() { s.wake = make(chan struct{}, 1) })
	return s.wake
}

// kickSweeper tells the sweepers there is something to do.
func (m *Manager) kickSweeper() {
	for i := range m.bk.sweepers {
		select {
		case m.bk.sweepers[i].wakeCh() <- struct{}{}:
		default:
		}
	}
}

// sweepRetryAfter is how long a delete that failed waits for its next try: a minute
// doubling to an hour.
func (m *Manager) sweepRetryAfter(tries int) time.Duration {
	if m.opt.BucketRetry != nil {
		return m.opt.BucketRetry(tries)
	}
	d := time.Minute << min(tries, 6)
	return min(d, time.Hour)
}

// startSweeper starts the sweepers' loops.
func (m *Manager) startSweeper() {
	m.bk.mu.Lock()
	started := m.bk.started
	m.bk.started = true
	m.bk.mu.Unlock()
	if started {
		return
	}
	for i, place := range sweptPlaces {
		m.goBg(func() { m.runSweeper(place, m.bk.sweepers[i].wakeCh()) })
	}
}

func (m *Manager) runSweeper(place string, wake <-chan struct{}) {
	ctx := m.closedCtx()
	// A restored site deletes nothing before an administrator says so: the
	// server the backup was made of may still have the same files.
	if !m.opt.Store.WaitReleased(ctx) {
		return
	}
	for {
		_, again := m.sweepPlace(ctx, place)
		wait := 10 * time.Minute
		if at, ok, err := store.NextAttachmentDue(ctx, m.opt.Store.Q(), place); err == nil && ok {
			wait = min(max(at.Sub(m.opt.Now()), again, 20*time.Millisecond), wait)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// SweepAttachments does what is due in every place, once, and returns how many files it
// deleted. again is how long to wait at least before the next round when this one could
// not go on.
func (m *Manager) SweepAttachments(ctx context.Context) (deleted int, again time.Duration) {
	for _, place := range sweptPlaces {
		n, wait := m.sweepPlace(ctx, place)
		deleted, again = deleted+n, max(again, wait)
	}
	return deleted, again
}

// sweepPlace is a round in one place. A delete that fails is tried again later (a
// minute, doubling to an hour), and when it is the place that does not answer the round
// ends with it.
func (m *Manager) sweepPlace(ctx context.Context, place string) (deleted int, again time.Duration) {
	i := slices.Index(sweptPlaces[:], place)
	m.bk.sweepers[i].round.Lock()
	defer m.bk.sweepers[i].round.Unlock()
	if wait := m.sweepHeld(ctx); wait > 0 {
		return 0, wait
	}
	for ctx.Err() == nil {
		due, err := store.DueAttachments(ctx, m.opt.Store.Q(), place, m.opt.Now(), sweepBatch)
		if err != nil {
			return deleted, m.sweepFailed(ctx, err)
		}
		if len(due) == 0 {
			return deleted, 0
		}
		var n int
		var wait time.Duration
		if place == store.AttachmentsDisk {
			n, wait = m.sweepDisk(ctx)
		} else {
			n, wait = m.sweepBucket(ctx, due)
		}
		if deleted += n; wait > 0 {
			return deleted, wait
		}
	}
	return deleted, 0
}

// sweepFailed says that the database does not answer, and how long to wait.
func (m *Manager) sweepFailed(ctx context.Context, err error) time.Duration {
	if ctx.Err() == nil {
		m.log.Warn("the attachments that are due could not be looked at", "error", err)
	}
	return time.Minute
}

// sweepHeld records a round and says how long nothing may be deleted (0: it may).
func (m *Manager) sweepHeld(ctx context.Context) time.Duration {
	hold, jumped, err := store.SweepRound(ctx, m.opt.Store.Q(), m.opt.Now())
	if err != nil {
		return m.sweepFailed(ctx, err)
	}
	if jumped {
		m.log.Warn("the clock jumped, or the server did not run for days: no attachment is deleted for a day; check the clock", "until", hold)
	}
	if hold.IsZero() {
		return 0
	}
	return max(hold.Sub(m.opt.Now()), time.Minute)
}

// sweepBucket does the next steps for the files in the bucket that are due.
func (m *Manager) sweepBucket(ctx context.Context, due []store.DueAttachment) (deleted int, again time.Duration) {
	client, cerr := m.bucketClient(ctx)
	for _, d := range due {
		if ctx.Err() != nil {
			return deleted, 0
		}
		gone, err := m.sweepOne(ctx, client, cerr, d)
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("an attachment that is due could not be deleted", "space", d.SpaceID, "object", d.Object, "error", err)
			}
			return deleted, m.sweepRetryAfter(0)
		}
		if gone {
			deleted++
		}
	}
	return deleted, 0
}

// sweepDisk does the next batch of the files on the server's disk. It waits for a
// backup that runs, and leaves room for the next one before it returns.
func (m *Manager) sweepDisk(ctx context.Context) (deleted int, again time.Duration) {
	st, err := m.attachStore(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("the attachments that are due cannot be deleted: their folder is not to be had", "error", err, "cause", errors.Unwrap(err))
		}
		return 0, 5 * time.Minute
	}
	lock, err := st.LockDeletes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("the lock for deletes of attachments is not to be had", "error", err)
		}
		return 0, 5 * time.Minute
	}
	defer func() {
		if err := lock.Release(); err != nil {
			m.log.Warn("the lock for deletes of attachments could not be given back", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(attachstore.BetweenDeletes):
		}
	}()
	// The wait may have been long: whether deletes are held, and what is due, is asked
	// now that nobody copies the files.
	if wait := m.sweepHeld(ctx); wait > 0 {
		return 0, wait
	}
	q, now := m.opt.Store.Q(), m.opt.Now()
	due, err := store.DueAttachments(ctx, q, store.AttachmentsDisk, now, sweepBatch)
	if err != nil {
		return 0, m.sweepFailed(ctx, err)
	}
	var batch []store.DueAttachment
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		batch = batch[:0]
		for _, d := range due {
			if m.bk.worksOn(d.Object) {
				// An upload that is slower than its day, or a clock that jumped.
				if err := store.PutOffAttachment(ctx, q, d.Object, now.Add(time.Hour)); err != nil {
					return err
				}
				continue
			}
			if d.State != store.AttachmentDeleting {
				if err := store.GiveUpAttachment(ctx, q, d, now); errors.Is(err, store.ErrAttachmentState) {
					continue // brought back, finished, or listed as missing meanwhile
				} else if err != nil {
					return err
				}
				d.Tries = 0
			} else if listed, err := store.AttachmentListedMissing(ctx, q, d.Object); err != nil {
				return err
			} else if listed {
				continue
			}
			batch = append(batch, d)
		}
		return nil
	})
	if err != nil {
		return 0, m.sweepFailed(ctx, err)
	}
	if len(batch) == 0 {
		return 0, 0
	}
	m.at("sweep-given-up")
	refs := make([]attachstore.Ref, len(batch))
	for i, d := range batch {
		refs[i] = attachstore.Ref{Space: d.SpaceID, Object: d.Object}
	}
	errs := st.DeleteBatch(refs)
	m.at("sweep-deleted")
	var gone, of []string
	for i, d := range batch {
		if errs[i] == nil {
			gone = append(gone, d.Object)
			if !slices.Contains(of, d.SpaceID) {
				of = append(of, d.SpaceID)
			}
		}
	}
	m.removeFolders(ctx, st, of)
	var failed error
	err = m.opt.Store.Tx(ctx, func(q store.Q) error {
		if err := store.AttachmentsGone(ctx, q, gone); err != nil {
			return err
		}
		for i, d := range batch {
			if errs[i] == nil {
				continue
			}
			failed = errs[i]
			if err := store.AttachmentDeleteFailed(ctx, q, d.Object, diskReason(errs[i]), now.Add(m.sweepRetryAfter(d.Tries))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, m.sweepFailed(ctx, err)
	}
	m.at("sweep-rows-gone")
	if failed != nil {
		m.log.Warn("attachments that are due could not be deleted", "failed", len(batch)-len(gone), "error", failed)
	}
	return len(gone), 0
}

// removeFolders removes the folders of those of these spaces that are purged, when
// nothing is left in them.
func (m *Manager) removeFolders(ctx context.Context, st *attachstore.Store, spaces []string) {
	if len(spaces) == 0 {
		return
	}
	there, err := store.SpacesAttachments(ctx, m.opt.Store.Q(), spaces)
	if err != nil {
		return // an empty folder is no harm
	}
	for _, id := range spaces {
		if _, ok := there[id]; ok {
			continue
		}
		if err := st.RemoveSpace(id); err != nil && !errors.Is(err, attachstore.ErrNotEmpty) {
			m.log.Warn("the empty folder of a purged space's attachments could not be removed", "space", id, "error", err)
		}
	}
}

// sweepOne does the next steps for one file in the bucket; gone reports that it was deleted. An
// error ends the round: the database or the bucket does not answer.
func (m *Manager) sweepOne(ctx context.Context, client *assetbucket.Client, cerr error, d store.DueAttachment) (gone bool, err error) {
	q := m.opt.Store.Q()
	if m.bk.worksOn(d.Object) {
		// An upload that is slower than its day, or a clock that jumped.
		return false, store.PutOffAttachment(ctx, q, d.Object, m.opt.Now().Add(time.Hour))
	}
	if d.State != store.AttachmentDeleting {
		if err := store.GiveUpAttachment(ctx, q, d, m.opt.Now()); errors.Is(err, store.ErrAttachmentState) {
			return false, nil // brought back, given up already, or listed as missing
		} else if err != nil {
			return false, err
		}
		d.Tries = 0
	} else if listed, err := store.AttachmentListedMissing(ctx, q, d.Object); err != nil || listed {
		return false, err
	}
	if err = cerr; err == nil {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err = client.Delete(dctx, client.Key(d.SpaceID, d.Object))
		cancel()
	}
	if err == nil {
		m.at("sweep-deleted")
		return true, store.AttachmentGone(ctx, q, d.Object)
	}
	if ctx.Err() != nil {
		return false, nil
	}
	reason := reasonOf(err)
	if cerr != nil {
		reason = "The bucket is not set up."
	}
	m.noteBucketState(false, err)
	if ferr := store.AttachmentDeleteFailed(ctx, q, d.Object, reason, m.opt.Now().Add(m.sweepRetryAfter(d.Tries))); ferr != nil {
		return false, ferr
	}
	if cerr != nil || assetbucket.KindOf(err) == assetbucket.KindUnavailable {
		return false, err
	}
	return false, nil
}
