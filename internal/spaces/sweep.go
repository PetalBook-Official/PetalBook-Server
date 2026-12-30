package spaces

// The sweeper of attachments (internal/store/attachments.go): it deletes the files
// whose row says so and then the row, and gives up those whose time has come, a
// removed one after the days of the undo and one whose upload never ended after a
// day. It goes by the rows alone, and an object id is never used again: a delete that
// is made twice, late, or after a stop takes nothing else.

import (
	"context"
	"errors"
	"time"

	"petalbook.app/server/internal/assetbucket"
	"petalbook.app/server/internal/store"
)

// sweepBatch is how many files the sweeper takes at a time.
const sweepBatch = 100

// kickSweeper tells the sweeper there is something to do.
func (m *Manager) kickSweeper() {
	select {
	case m.bk.wakeCh() <- struct{}{}:
	default:
	}
}

func (b *bucketState) wakeCh() chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.wake == nil {
		b.wake = make(chan struct{}, 1)
	}
	return b.wake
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

// startSweeper starts the sweeper's loop.
func (m *Manager) startSweeper() {
	m.bk.mu.Lock()
	if m.bk.started {
		m.bk.mu.Unlock()
		return
	}
	m.bk.started = true
	m.bk.mu.Unlock()
	wake := m.bk.wakeCh()
	m.goBg(func() {
		ctx := m.closedCtx()
		// A restored site deletes nothing before an administrator says so: the
		// server the backup was made of may still have the same files.
		if !m.opt.Store.WaitReleased(ctx) {
			return
		}
		for {
			_, again := m.SweepAttachments(ctx)
			wait := 10 * time.Minute
			if at, ok, err := store.NextAttachmentDue(ctx, m.opt.Store.Q()); err == nil && ok {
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
	})
}

// SweepAttachments does what is due, once, and returns how many files it deleted. A
// delete that fails is tried again later (a minute, doubling to an hour), and when it
// is the bucket that does not answer the round ends with it. again is how long to
// wait at least before the next round when this one could not go on.
func (m *Manager) SweepAttachments(ctx context.Context) (deleted int, again time.Duration) {
	m.bk.sweeping.Lock()
	defer m.bk.sweeping.Unlock()
	hold, jumped, err := store.SweepRound(ctx, m.opt.Store.Q(), m.opt.Now())
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("the attachments that are due could not be looked at", "error", err)
		}
		return 0, time.Minute
	}
	if jumped {
		m.log.Warn("the clock jumped, or the server did not run for days: no attachment is deleted for a day; check the clock", "until", hold)
	}
	if !hold.IsZero() {
		return 0, max(hold.Sub(m.opt.Now()), time.Minute)
	}
	for ctx.Err() == nil {
		due, err := store.DueBucketAttachments(ctx, m.opt.Store.Q(), m.opt.Now(), sweepBatch)
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("the attachments that are due could not be read", "error", err)
			}
			return deleted, time.Minute
		}
		if len(due) == 0 {
			return deleted, 0
		}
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
	}
	return deleted, 0
}

// sweepOne does the next steps for one file; gone reports that it was deleted. An
// error ends the round: the database or the bucket does not answer.
func (m *Manager) sweepOne(ctx context.Context, client *assetbucket.Client, cerr error, d store.DueAttachment) (gone bool, err error) {
	q := m.opt.Store.Q()
	if m.bk.worksOn(d.Object) {
		// An upload that is slower than its day, or a clock that jumped.
		return false, store.PutOffAttachment(ctx, q, d.Object, m.opt.Now().Add(time.Hour))
	}
	if d.State != store.AttachmentDeleting {
		if err := store.GiveUpAttachment(ctx, q, d, m.opt.Now()); errors.Is(err, store.ErrAttachmentState) {
			return false, nil // brought back, or given up already: the next look says which
		} else if err != nil {
			return false, err
		}
		d.Tries = 0
	}
	if err = cerr; err == nil {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		err = client.Delete(dctx, client.Key(d.SpaceID, d.Object))
		cancel()
	}
	if err == nil {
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
