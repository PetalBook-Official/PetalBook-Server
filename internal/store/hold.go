package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"
)

// The hold of a restored site (internal/backup). A backup is a moment of the
// past: the mails that waited in it have most likely gone since, the jobs that
// ran in it have ended, and the server it was made from may still run. So a
// restore writes one row, the record holdRecord, and while it is there the server
// starts nothing outward by itself: no mail that waited, no reminder, no
// publishing, no move or other job from before the restore, no sync of a remote,
// no saving of a draft that was left (which would push it),
// no delete of an attachment file, on the disk or in a bucket, or at a provider, no deletion of an account that came due,
// no purge of the recycle bin. What a person does on the restored
// server works as always. An administrator ends the hold (petalbook backup
// release).
//
// Work that is added later and reaches outside by itself (sending the announcements
// that are scheduled, for one) has to wait too: WaitReleased, or runReleased in
// cmd/petalbook/serve.go.
//
// It costs a server that is not held nothing: the row is read once, at the start,
// and only a held server looks for its end (WatchHold).

// holdRecord is the key of site_records.
const holdRecord = "restore_hold"

// holdPoll is how often a held server looks whether it was released.
const holdPoll = 2 * time.Second

// Hold is what the row says.
type Hold struct {
	// Since is when the site was restored: what is older came with the backup.
	Since time.Time
	// Backup is when the backup was begun.
	Backup time.Time
}

type holdRow struct {
	Since  int64 `json:"since"`
	Backup int64 `json:"backup"`
}

// holdState is the hold as this process knows it; released is closed at its end.
type holdState struct {
	Hold
	released chan struct{}
	over     atomic.Bool
}

// closedChan is what Released gives where nothing is held.
var closedChan = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// putHold writes the row, in the transaction that loads a backup.
func putHold(ctx context.Context, q Q, h Hold, now time.Time) error {
	raw, err := json.Marshal(holdRow{Since: ms(h.Since), Backup: ms(h.Backup)})
	if err != nil {
		return err
	}
	_, err = PutRecord(ctx, q, holdRecord, string(raw), now)
	return err
}

// ReadHold reads the row from the database; ok is false where there is none. A row
// that cannot be understood holds everything there is.
func ReadHold(ctx context.Context, q Q) (h Hold, ok bool, err error) {
	raw, at, err := GetRecord(ctx, q, holdRecord)
	if errors.Is(err, ErrNotFound) {
		return Hold{}, false, nil
	}
	if err != nil {
		return Hold{}, false, err
	}
	var r holdRow
	if json.Unmarshal([]byte(raw), &r) != nil || r.Since <= 0 {
		return Hold{Since: fromMS(at), Backup: fromMS(at)}, true, nil
	}
	return Hold{Since: fromMS(r.Since), Backup: fromMS(r.Backup)}, true, nil
}

// StartHold holds this site from h.Since on, as a restore does (Load).
func (s *Store) StartHold(ctx context.Context, h Hold) error {
	if err := putHold(ctx, s.Q(), h, h.Since); err != nil {
		return err
	}
	return s.loadHold(ctx)
}

func (s *Store) loadHold(ctx context.Context) error {
	h, ok, err := ReadHold(ctx, s.Q())
	if err != nil || !ok {
		return err
	}
	s.hold.Store(&holdState{Hold: h, released: make(chan struct{})})
	return nil
}

// Held says whether this is a restored site that no administrator has released,
// and since when. It is a look in memory.
func (s *Store) Held() (Hold, bool) {
	h := s.hold.Load()
	if h == nil || h.over.Load() {
		return Hold{}, false
	}
	return h.Hold, true
}

// Released is closed once nothing is held (at once on a site that was not
// restored): what the server does by itself waits for it.
func (s *Store) Released() <-chan struct{} {
	if h := s.hold.Load(); h != nil {
		return h.released
	}
	return closedChan
}

// WaitReleased waits for the end of the hold and reports true, or false when ctx
// ended first.
func (s *Store) WaitReleased(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-s.Released():
		return ctx.Err() == nil
	}
}

func (s *Store) endHold() {
	if h := s.hold.Load(); h != nil && h.over.CompareAndSwap(false, true) {
		close(h.released)
	}
}

// WatchHold looks for the end of the hold, which another process writes, until it
// came or ctx ends. The serving process runs it; it returns at once where nothing
// is held.
func (s *Store) WatchHold(ctx context.Context) {
	if _, held := s.Held(); !held {
		return
	}
	t := time.NewTicker(holdPoll)
	defer t.Stop()
	for {
		if _, ok, err := ReadHold(ctx, s.Q()); err == nil && !ok {
			s.endHold()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// HeldWork counts what waits for the end of a hold.
type HeldWork struct {
	Mails, TermsNotices, Reminders, Drafts, Jobs, Publishing, AccountDeletions int64
	// DiskDeletes and BucketDeletes are attachment files that are given up, or whose
	// time came meanwhile.
	DiskDeletes, BucketDeletes int64
}

// ReadHeldWork counts it.
func ReadHeldWork(ctx context.Context, q Q, h Hold, now time.Time) (HeldWork, error) {
	var w HeldWork
	for _, c := range []struct {
		to    *int64
		query string
		args  []any
	}{
		{&w.Mails, `SELECT COUNT(*) FROM mail_outbox WHERE queued < ? AND queued >= ? AND handed = 0`, []any{ms(h.Since), ms(now.Add(-MailOutboxKeep))}},
		{&w.TermsNotices, `SELECT COUNT(*) FROM terms_notices WHERE started < ?`, []any{ms(h.Since)}},
		{&w.Reminders, `SELECT COUNT(*) FROM todos WHERE next_fire <= ? OR mail_at IS NOT NULL`, []any{ms(now)}},
		{&w.Drafts, `SELECT COUNT(*) FROM drafts WHERE held = 0 AND due <= ?`, []any{ms(now)}},
		{&w.Jobs, `SELECT COUNT(*) FROM jobs WHERE state IN ('queued', 'running') AND created < ?`, []any{ms(h.Since)}},
		{&w.Publishing, `SELECT COUNT(*) FROM space_publish WHERE gh_repo <> ''`, nil},
		{&w.DiskDeletes, `SELECT COUNT(*) FROM attachments WHERE state <> 'live' AND (state = 'deleting' OR due <= ?) AND place = 'disk'`, []any{ms(now)}},
		{&w.BucketDeletes, `SELECT COUNT(*) FROM attachments WHERE state <> 'live' AND (state = 'deleting' OR due <= ?) AND place = 'bucket'`, []any{ms(now)}},
		{&w.AccountDeletions, `SELECT COUNT(*) FROM account_deletions WHERE due <= ?`, []any{ms(now)}},
	} {
		if err := q.QueryRow(ctx, c.query, c.args...).Scan(c.to); err != nil {
			return w, err
		}
	}
	return w, nil
}

// heldReminderLate is how far back the due time of a reminder is put that must not
// be mailed: well past the hour after which one is told in the app only
// (todos.LateAfter).
const heldReminderLate = 2 * time.Hour

// ReleaseHold ends the hold; it reports false where there was none. Without
// sendMail the messages the backup brought are dropped first, in the same
// transaction: they may have gone from the server the backup was made of. The
// reminders that came due are then told in the app only. A serving process sees
// the end within seconds (WatchHold).
func (s *Store) ReleaseHold(ctx context.Context, sendMail bool, now time.Time) (bool, error) {
	found := false
	err := s.Tx(ctx, func(q Q) error {
		h, ok, err := ReadHold(ctx, q)
		if err != nil || !ok {
			return err
		}
		found = true
		if !sendMail {
			for _, st := range []struct {
				query string
				args  []any
			}{
				{`DELETE FROM mail_outbox WHERE queued < ?`, []any{ms(h.Since)}},
				{`DELETE FROM terms_notices WHERE started < ?`, []any{ms(h.Since)}},
				{`UPDATE todos SET mail_at = NULL WHERE mail_at IS NOT NULL`, nil},
				{`UPDATE todos SET next_fire = ? WHERE next_fire > ? AND next_fire <= ?`, []any{ms(now.Add(-heldReminderLate)), ms(now.Add(-heldReminderLate)), ms(now)}},
			} {
				if _, err := q.Exec(ctx, st.query, st.args...); err != nil {
					return err
				}
			}
		}
		_, err = q.Exec(ctx, `DELETE FROM site_records WHERE key = ?`, holdRecord)
		return err
	})
	if err != nil {
		return false, err
	}
	s.endHold()
	return found, nil
}
