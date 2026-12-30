package store

// Where the spaces keep their attachments, and one row for each attachment file
// the server keeps outside a space's repository: on its own disk or in the site's
// bucket (docs/api.md "Attachments in an S3-compatible bucket").
//
// The row is there before the file and goes after it:
//
//	(none) -> writing -> live <-> removed -> deleting -> (none)
//	             \________________________________^
//
// Every step is one UPDATE that names the object and the state before, and has to
// change exactly one row: of two that come at once the second changes nothing. An
// object id is made for one file and never used again, so what is done to an
// object, however late, is never done to another file. A purge, and a space that
// left the place, take live rows to deleting too.
//
// The states and the places are written into the statements as words: as
// parameters neither database uses the partial indexes.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Where a space keeps its attachments (spaces.attachments).
const (
	// AttachmentsGit: in the space's repository, or in its attachment
	// repository when remotes has one.
	AttachmentsGit    = "git"
	AttachmentsDisk   = "disk"
	AttachmentsBucket = "bucket"
)

// The states of an attachment file.
const (
	AttachmentWriting  = "writing"
	AttachmentLive     = "live"
	AttachmentRemoved  = "removed"
	AttachmentDeleting = "deleting"
)

const (
	// AttachmentWriteFor is how long a file may be written before its row is given up.
	AttachmentWriteFor = 24 * time.Hour
	// AttachmentUndoFor is how long a removed file is kept for the undo.
	AttachmentUndoFor = 30 * 24 * time.Hour
	// attachmentBatch is how many rows one statement names.
	attachmentBatch = 500
)

var (
	// ErrPlaceUnknown: spaces.attachments has a word this build does not serve.
	ErrPlaceUnknown = errors.New("where the space keeps its attachments is not known to this version")
	// ErrPlaceLeft: the space does not keep its attachments in that place (any more).
	ErrPlaceLeft = errors.New("the space does not keep its attachments there")
	// ErrAttachmentExists: a file with other contents is live at the path.
	ErrAttachmentExists = errors.New("another file is at the path")
	// ErrAttachmentState: a file was not in the state the step starts from.
	ErrAttachmentState = errors.New("the attachment is not in the state it was taken for")
)

// SpaceAttachments is where the space keeps its attachments, as the row says it;
// ErrNotFound when there is no such space.
func SpaceAttachments(ctx context.Context, q Q, spaceID string) (string, error) {
	var place string
	err := q.QueryRow(ctx, `SELECT attachments FROM spaces WHERE id = ?`, spaceID).Scan(&place)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return place, err
}

// SpacesAttachments is SpaceAttachments for many spaces; one that is not there is left out.
func SpacesAttachments(ctx context.Context, q Q, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), attachmentBatch)
		if err := func() error {
			rows, err := q.Query(ctx, `SELECT id, attachments FROM spaces WHERE id IN (`+placeholders(n)+`)`, withStrings(nil, ids[:n])...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, place string
				if err := rows.Scan(&id, &place); err != nil {
					return err
				}
				out[id] = place
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// --- the spaces in the bucket -------------------------------------------------------

// SpaceBucket is what the row of a space says of the bucket. Used is
// AssetsUnused, AssetsUsed or AssetsMoved; AssetsBack once they were moved back
// into the space (it stays, as an attachment repository's does, so that the last
// move can still be shown).
type SpaceBucket struct {
	SpaceID string
	Used    int
	JobID   string
}

// Active reports whether the space's attachments are in the bucket.
func (b *SpaceBucket) Active() bool { return b.Used != AssetsBack }

// GetSpaceBucket returns what the space's row says of the bucket: ErrNotFound for
// a space that is not in it and did not leave it, ErrPlaceUnknown for a word that
// is not one this build serves.
func GetSpaceBucket(ctx context.Context, q Q, spaceID string) (*SpaceBucket, error) {
	b := SpaceBucket{SpaceID: spaceID}
	var place string
	err := q.QueryRow(ctx, `SELECT attachments, attachments_used, attachments_job FROM spaces WHERE id = ?`, spaceID).Scan(&place, &b.Used, &b.JobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	switch place {
	case AttachmentsBucket:
		if b.Used == AssetsBack {
			return nil, fmt.Errorf("%w (in the bucket and moved back)", ErrPlaceUnknown)
		}
		return &b, nil
	case AttachmentsGit:
		if b.Used == AssetsBack {
			return &b, nil
		}
		return nil, ErrNotFound
	}
	return nil, fmt.Errorf("%w (%q)", ErrPlaceUnknown, place)
}

// PlaceSpaceBucket records that the space's attachments are in the bucket from
// now on; a space already there is left as it is.
func PlaceSpaceBucket(ctx context.Context, q Q, spaceID string) error {
	err := oneRow(q.Exec(ctx, `UPDATE spaces SET attachments = 'bucket', attachments_used = 0 WHERE id = ? AND attachments = 'git'`, spaceID))
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	place, err := SpaceAttachments(ctx, q, spaceID)
	if err != nil {
		return err
	}
	if place != AttachmentsBucket {
		return fmt.Errorf("%w (%q)", ErrPlaceUnknown, place)
	}
	return nil
}

// UnplaceSpaceBucket takes back a placement nothing was written under: before
// is what the row said of the bucket, nil for nothing. ErrAttachmentState when
// the space has a file there.
func UnplaceSpaceBucket(ctx context.Context, q Q, spaceID string, before *SpaceBucket) error {
	if before == nil {
		before = &SpaceBucket{}
	}
	return atomically(ctx, q, func(q Q) error {
		if err := inBucket(ctx, q, spaceID); err != nil {
			return err
		}
		live, err := LiveAttachments(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if len(live) > 0 {
			return ErrAttachmentState
		}
		return oneRow(q.Exec(ctx, `UPDATE spaces SET attachments = 'git', attachments_used = ?, attachments_job = ? WHERE id = ?`, before.Used, before.JobID, spaceID))
	})
}

// MarkBucketUsed records that an attachment went to the bucket.
func MarkBucketUsed(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `UPDATE spaces SET attachments_used = ? WHERE id = ? AND attachments = 'bucket' AND attachments_used = ?`, AssetsUsed, spaceID, AssetsUnused)
	return err
}

// MarkBucketMoved records that the space's own attachments were moved in, unless
// the space has left the bucket. With a job, only if that is still the space's
// last move.
func MarkBucketMoved(ctx context.Context, q Q, spaceID, jobID string) error {
	_, err := q.Exec(ctx, `UPDATE spaces SET attachments_used = ? WHERE id = ? AND attachments = 'bucket' AND (? = '' OR attachments_job = ?)`, AssetsMoved, spaceID, jobID, jobID)
	return err
}

// SetBucketMoveJob names the last move of the space's attachments (ErrNotFound:
// there is no such space).
func SetBucketMoveJob(ctx context.Context, q Q, spaceID, jobID string) error {
	return oneRow(q.Exec(ctx, `UPDATE spaces SET attachments_job = ? WHERE id = ?`, jobID, spaceID))
}

// LeaveBucket records that the space's attachments were moved back into the space
// (the switch landed), and gives its objects up to be deleted, in one
// transaction. had is every live object that is known to be in the space: when
// there is another one, nothing is done (ErrAttachmentState).
func LeaveBucket(ctx context.Context, q Q, spaceID string, had map[string]bool, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		if err := inBucket(ctx, q, spaceID); err != nil {
			return err
		}
		live, err := LiveAttachments(ctx, q, spaceID)
		if err != nil {
			return err
		}
		for _, a := range live {
			if !had[a.Object] {
				return fmt.Errorf("%w: %s was added", ErrAttachmentState, a.Path)
			}
		}
		if err := oneRow(q.Exec(ctx, `UPDATE spaces SET attachments = 'git', attachments_used = ? WHERE id = ?`, AssetsBack, spaceID)); err != nil {
			return err
		}
		return giveUpBucketObjects(ctx, q, spaceID, now)
	})
}

// inBucket takes the space's row for the rest of the transaction and checks that
// its attachments are in the bucket; ErrPlaceLeft when they are not.
func inBucket(ctx context.Context, q Q, spaceID string) error {
	if err := LockSpace(ctx, q, spaceID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrPlaceLeft
		}
		return err
	}
	place, err := SpaceAttachments(ctx, q, spaceID)
	if err != nil {
		return err
	}
	if place != AttachmentsBucket {
		return ErrPlaceLeft
	}
	return nil
}

// BucketUse is what is kept in the bucket: the spaces that place their
// attachments there, and the bytes recorded.
type BucketUse struct {
	Spaces int
	Bytes  int64
}

// SiteBucketUse counts what the bucket holds from the rows (never by listing the
// bucket). It reads the row of every object there, for the administrator's page.
func SiteBucketUse(ctx context.Context, q Q) (BucketUse, error) {
	var u BucketUse
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM spaces WHERE attachments = 'bucket'`).Scan(&u.Spaces); err != nil {
		return u, err
	}
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM attachments WHERE place = 'bucket' AND state = 'live'`).Scan(&u.Bytes)
	return u, err
}

// BucketHeld reports whether the bucket is in use: a space placed in it, or an
// object that may be there (of a space in the recycle bin, a removed one, one
// still to be deleted).
func BucketHeld(ctx context.Context, q Q) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM (SELECT 1 FROM spaces WHERE attachments = 'bucket' LIMIT 1) s) + (SELECT COUNT(*) FROM (SELECT 1 FROM attachments WHERE place = 'bucket' LIMIT 1) a)`).Scan(&n)
	return n > 0, err
}

// --- the files ------------------------------------------------------------------------

// Attachment is one attachment file.
type Attachment struct {
	Object  string
	SpaceID string
	Path    string // below assets/
	Bytes   int64
	BlobID  string
	SHA256  string
	Created time.Time
}

// LiveAttachments lists the space's attachments, by path.
func LiveAttachments(ctx context.Context, q Q, spaceID string) ([]Attachment, error) {
	rows, err := q.Query(ctx, `SELECT object_id, path, bytes, blob_id, sha256, created FROM attachments WHERE space_id = ? AND state = 'live' ORDER BY path`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		a := Attachment{SpaceID: spaceID}
		var created int64
		if err := rows.Scan(&a.Object, &a.Path, &a.Bytes, &a.BlobID, &a.SHA256, &created); err != nil {
			return nil, err
		}
		a.Created = fromMS(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// SpaceAttachmentBytes is what the space's attachments weigh, from the rows.
func SpaceAttachmentBytes(ctx context.Context, q Q, spaceID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM attachments WHERE space_id = ? AND state = 'live'`, spaceID).Scan(&n)
	return n, err
}

// WriteBucketAttachments makes the rows of files that are about to be written to
// the bucket; ErrPlaceLeft when the space does not keep its attachments there.
func WriteBucketAttachments(ctx context.Context, q Q, spaceID string, files []Attachment, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		place, err := SpaceAttachments(ctx, q, spaceID)
		if errors.Is(err, ErrNotFound) || err == nil && place != AttachmentsBucket {
			return ErrPlaceLeft
		}
		if err != nil {
			return err
		}
		due := ms(now.Add(AttachmentWriteFor))
		for len(files) > 0 {
			n := min(len(files), attachmentBatch)
			stmt := `INSERT INTO attachments(object_id, space_id, path, place, state, bytes, blob_id, sha256, created, due) VALUES `
			args := make([]any, 0, 7*n)
			for i, f := range files[:n] {
				if i > 0 {
					stmt += `, `
				}
				stmt += `(?, ?, ?, 'bucket', 'writing', ?, ?, '', ?, ?)`
				args = append(args, f.Object, spaceID, f.Path, f.Bytes, f.BlobID, ms(now), due)
			}
			if _, err := q.Exec(ctx, stmt, args...); err != nil {
				return err
			}
			files = files[n:]
		}
		return nil
	})
}

// FinishBucketAttachments makes files that were written (whole, and checked) the
// space's attachments, all or none. Another upload may have put a file at one of
// the paths meanwhile: with the same contents that one stays and is in there, and
// the file written here is left to the sweeper; with others nothing is done
// (ErrAttachmentExists). ErrPlaceLeft when the space has left the bucket,
// ErrAttachmentState when a row was given up. now are the live files at the paths
// afterwards.
func FinishBucketAttachments(ctx context.Context, q Q, spaceID string, files []Attachment) (now []Attachment, err error) {
	err = atomically(ctx, q, func(q Q) error {
		now = nil
		if err := inBucket(ctx, q, spaceID); err != nil {
			return err
		}
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		there, err := liveAt(ctx, q, spaceID, paths)
		if err != nil {
			return err
		}
		for _, f := range files {
			if cur, ok := there[f.Path]; ok {
				if cur.BlobID != f.BlobID {
					return ErrAttachmentExists
				}
				now = append(now, cur)
				continue
			}
			err := stepped(q.Exec(ctx, `UPDATE attachments SET state = 'live', sha256 = ?, due = 0 WHERE object_id = ? AND space_id = ? AND state = 'writing'`, f.SHA256, f.Object, spaceID))
			if IsUnique(err) {
				return ErrAttachmentExists
			}
			if err != nil {
				return err
			}
			now = append(now, f)
		}
		return MarkBucketUsed(ctx, q, spaceID)
	})
	if err != nil {
		return nil, err
	}
	return now, nil
}

// liveAt are the live files at these paths.
func liveAt(ctx context.Context, q Q, spaceID string, paths []string) (map[string]Attachment, error) {
	out := map[string]Attachment{}
	for len(paths) > 0 {
		n := min(len(paths), attachmentBatch)
		if err := func() error {
			rows, err := q.Query(ctx, `SELECT object_id, path, bytes, blob_id, sha256, created FROM attachments WHERE space_id = ? AND state = 'live' AND path IN (`+placeholders(n)+`)`,
				withStrings([]any{spaceID}, paths[:n])...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				a := Attachment{SpaceID: spaceID}
				var created int64
				if err := rows.Scan(&a.Object, &a.Path, &a.Bytes, &a.BlobID, &a.SHA256, &created); err != nil {
					return err
				}
				a.Created = fromMS(created)
				out[a.Path] = a
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
		paths = paths[n:]
	}
	return out, nil
}

// stepped is ErrAttachmentState unless the statement changed exactly one row.
func stepped(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAttachmentState
	}
	return nil
}

// --- removed, and the undo --------------------------------------------------------------

// RemovedAttachment is a file a cleanup removed, which can still be brought back.
type RemovedAttachment struct {
	Attachment
	RemovedAt time.Time
	RemovedBy string
	Removal   string
}

// RemoveAttachments takes live files away and keeps them for the undo, all or
// none; ErrAttachmentState when one is not live (any more).
func RemoveAttachments(ctx context.Context, q Q, spaceID string, objects []string, by, removal string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		for _, o := range objects {
			if err := stepped(q.Exec(ctx, `UPDATE attachments SET state = 'removed', removed_at = ?, removed_by = ?, removal = ?, due = ?, tries = 0, last_error = ''
				WHERE object_id = ? AND space_id = ? AND state = 'live'`, ms(now), by, removal, ms(now.Add(AttachmentUndoFor)), o, spaceID)); err != nil {
				return err
			}
		}
		return nil
	})
}

const removedCols = `object_id, path, bytes, blob_id, sha256, created, removed_at, removed_by, removal`

func scanRemoved(row interface{ Scan(...any) error }, spaceID string) (RemovedAttachment, error) {
	r := RemovedAttachment{Attachment: Attachment{SpaceID: spaceID}}
	var created, at int64
	err := row.Scan(&r.Object, &r.Path, &r.Bytes, &r.BlobID, &r.SHA256, &created, &at, &r.RemovedBy, &r.Removal)
	r.Created, r.RemovedAt = fromMS(created), fromMS(at)
	return r, err
}

// RemovedAttachments lists the space's files removed from since on, newest first.
func RemovedAttachments(ctx context.Context, q Q, spaceID string, since time.Time) ([]RemovedAttachment, error) {
	rows, err := q.Query(ctx, `SELECT `+removedCols+` FROM attachments WHERE space_id = ? AND state = 'removed' AND removed_at >= ? ORDER BY removed_at DESC, path, object_id`, spaceID, ms(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RemovedAttachment
	for rows.Next() {
		r, err := scanRemoved(rows, spaceID)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AttachmentUndo names a removed file: the one removal took from the path, or
// with no removal the one removed last.
type AttachmentUndo struct{ Path, Removal string }

// RestoreAttachments brings removed files back, all or none: ErrNotFound when one
// is not among the removed, ErrAttachmentExists when there is a file at its path
// again. The answer are the files.
func RestoreAttachments(ctx context.Context, q Q, spaceID string, undo []AttachmentUndo) (back []Attachment, err error) {
	err = atomically(ctx, q, func(q Q) error {
		back = nil
		for _, u := range undo {
			r, err := scanRemoved(q.QueryRow(ctx, `SELECT `+removedCols+` FROM attachments WHERE space_id = ? AND state = 'removed' AND path = ? AND (? = '' OR removal = ?)
				ORDER BY removed_at DESC, object_id LIMIT 1`, spaceID, u.Path, u.Removal, u.Removal), spaceID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			err = stepped(q.Exec(ctx, `UPDATE attachments SET state = 'live', removed_at = 0, removed_by = '', removal = '', due = 0 WHERE object_id = ? AND state = 'removed'`, r.Object))
			switch {
			case IsUnique(err):
				return ErrAttachmentExists
			case errors.Is(err, ErrAttachmentState):
				return ErrNotFound // the days ended meanwhile
			case err != nil:
				return err
			}
			back = append(back, r.Attachment)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return back, nil
}

// --- deleting ---------------------------------------------------------------------------

// PurgeBucketAttachments gives up everything a purged space has in the bucket. It
// refuses while there is such a space (ErrAttachmentState). It reports how many
// files that are.
func PurgeBucketAttachments(ctx context.Context, q Q, spaceID string, now time.Time) (int, error) {
	n := 0
	err := atomically(ctx, q, func(q Q) error {
		if _, err := SpaceAttachments(ctx, q, spaceID); !errors.Is(err, ErrNotFound) {
			return errors.Join(err, ErrAttachmentState)
		}
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE place = 'bucket' AND space_id = ?`, spaceID).Scan(&n); err != nil {
			return err
		}
		return giveUpBucketObjects(ctx, q, spaceID, now)
	})
	return n, err
}

// giveUpBucketObjects makes every object of the space one to be deleted, now. One
// that was being written keeps its time: the bucket may still be at it, though
// nobody waits for it, and a delete before that would leave the object behind.
func giveUpBucketObjects(ctx context.Context, q Q, spaceID string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '', due = CASE WHEN state = 'writing' THEN due ELSE ? END
		WHERE place = 'bucket' AND space_id = ? AND state <> 'deleting'`, ms(now), spaceID)
	return err
}

// DueAttachment is a file the sweeper has to look at.
type DueAttachment struct {
	Object, SpaceID, State string
	Tries                  int
}

// DueBucketAttachments returns up to limit files in the bucket whose time has
// come, the longest due first.
func DueBucketAttachments(ctx context.Context, q Q, now time.Time, limit int) ([]DueAttachment, error) {
	rows, err := q.Query(ctx, `SELECT object_id, space_id, state, tries FROM attachments WHERE state <> 'live' AND due <= ? AND place = 'bucket' ORDER BY due LIMIT ?`, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueAttachment
	for rows.Next() {
		var d DueAttachment
		if err := rows.Scan(&d.Object, &d.SpaceID, &d.State, &d.Tries); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GiveUpAttachment makes a file that is due (state is writing or removed, as it was
// read) one to be deleted; ErrAttachmentState when it is not that any more, and
// then it must not be deleted.
func GiveUpAttachment(ctx context.Context, q Q, d DueAttachment, now time.Time) error {
	var from string
	switch d.State {
	case AttachmentWriting:
		from = `state = 'writing'`
	case AttachmentRemoved:
		from = `state = 'removed'`
	default:
		return ErrAttachmentState
	}
	return stepped(q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '' WHERE object_id = ? AND `+from+` AND due <= ?`, d.Object, ms(now)))
}

// PutOffAttachment makes a file due later: it is still being written.
func PutOffAttachment(ctx context.Context, q Q, object string, until time.Time) error {
	_, err := q.Exec(ctx, `UPDATE attachments SET due = ? WHERE object_id = ? AND state IN ('writing', 'deleting')`, ms(until), object)
	return err
}

// AttachmentGone removes the row of a file that was deleted.
func AttachmentGone(ctx context.Context, q Q, object string) error {
	_, err := q.Exec(ctx, `DELETE FROM attachments WHERE object_id = ? AND state = 'deleting'`, object)
	return err
}

// AttachmentDeleteFailed records a delete that failed: it is due again at next.
func AttachmentDeleteFailed(ctx context.Context, q Q, object, reason string, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE attachments SET tries = tries + 1, last_error = ?, due = ? WHERE object_id = ? AND state = 'deleting'`, reason, ms(next), object)
	return err
}

// BucketDeletesOwed counts the files in the bucket that are given up and not
// deleted yet.
func BucketDeletesOwed(ctx context.Context, q Q) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE state <> 'live' AND state = 'deleting' AND place = 'bucket'`).Scan(&n)
	return n, err
}

// NextAttachmentDue is when the sweeper has something to do next (false: nothing).
func NextAttachmentDue(ctx context.Context, q Q) (time.Time, bool, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT due FROM attachments WHERE state <> 'live' AND place = 'bucket' ORDER BY due LIMIT 1`).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return fromMS(at), true, nil
}

const (
	// a clock that went back by more than sweepBack, or on by more than sweepOn
	// since the sweeper's last round, is not believed for sweepHold.
	sweepBack = 10 * time.Minute
	sweepOn   = 48 * time.Hour
	sweepHold = 24 * time.Hour
	// sweepSeen is how old the last round's time may be before it is written again.
	sweepSeen = time.Minute
)

// SweepRound records a round of the sweeper and reports until when it may delete
// nothing (zero: it may). Where the clock jumped since the last round the days of
// the undo cannot be trusted: jumped is true once, and nothing is deleted for a day,
// in which a wrong clock is noticed.
func SweepRound(ctx context.Context, q Q, now time.Time) (hold time.Time, jumped bool, err error) {
	err = atomically(ctx, q, func(q Q) error {
		hold, jumped = time.Time{}, false
		var seen, until int64
		err := q.QueryRow(ctx, `SELECT seen_at, hold_until FROM attachment_sweep WHERE id = 1`).Scan(&seen, &until)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = q.Exec(ctx, `INSERT INTO attachment_sweep(id, seen_at) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`, ms(now))
			return err
		}
		if err != nil {
			return err
		}
		gone := now.Sub(fromMS(seen))
		if gone < -sweepBack || gone > sweepOn {
			jumped, until = true, ms(now.Add(sweepHold))
		}
		if until > ms(now) {
			hold = fromMS(until)
		}
		if !jumped && gone.Abs() < sweepSeen {
			return nil
		}
		_, err = q.Exec(ctx, `UPDATE attachment_sweep SET seen_at = ?, hold_until = ? WHERE id = 1`, ms(now), until)
		return err
	})
	return hold, jumped, err
}
