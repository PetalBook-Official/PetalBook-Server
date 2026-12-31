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
// The states and the places are written into the statements as words (placeWord):
// as parameters neither database uses the partial indexes.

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

// placeWord is the place as a literal for a statement.
func placeWord(place string) string {
	switch place {
	case AttachmentsDisk:
		return `'disk'`
	case AttachmentsBucket:
		return `'bucket'`
	}
	panic("store: no attachment file is kept in " + place)
}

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
// a space that is not in it and did not leave it, or that keeps its attachments on
// the server's disk; ErrPlaceUnknown for a word that is not one this build serves.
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
	case AttachmentsDisk:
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
		if err := inPlace(ctx, q, spaceID, AttachmentsBucket); err != nil {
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
		if err := inPlace(ctx, q, spaceID, AttachmentsBucket); err != nil {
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

// LeaveKept records that the attachments of a space that keeps them apart in place, the
// server's disk or the bucket, are in its attachment repository at url, and gives their
// files up to be deleted at due, in one transaction. had is every live file that was seen in the repository, by object: when
// the space has another one, or one of them was removed meanwhile, nothing is done
// (ErrAttachmentState). ErrPlaceLeft when the space is not in place or has another
// repository. The removed files stay until their days are over: the undo is the server's.
func LeaveDisk(ctx context.Context, q Q, spaceID, url string, had map[string]bool, due time.Time) error {
	return LeaveKept(ctx, q, spaceID, AttachmentsDisk, url, had, due)
}

// LeaveKept is LeaveDisk for the place the space keeps them in.
func LeaveKept(ctx context.Context, q Q, spaceID, place, url string, had map[string]bool, due time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		if err := inPlace(ctx, q, spaceID, place); err != nil {
			return err
		}
		live, err := LiveAttachments(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if len(live) != len(had) {
			return fmt.Errorf("%w: %d files, not %d", ErrAttachmentState, len(live), len(had))
		}
		for _, a := range live {
			if !had[a.Object] {
				return fmt.Errorf("%w: %s was added", ErrAttachmentState, a.Path)
			}
		}
		if err := oneRow(q.Exec(ctx, `UPDATE remotes SET used = ? WHERE space_id = ? AND role = 'assets' AND url = ? AND url <> ''`, AssetsMoved, spaceID, url)); errors.Is(err, ErrNotFound) {
			return ErrPlaceLeft
		} else if err != nil {
			return err
		}
		if err := oneRow(q.Exec(ctx, `UPDATE spaces SET attachments = 'git' WHERE id = ?`, spaceID)); err != nil {
			return err
		}
		res, err := q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '', due = ? WHERE space_id = ? AND state = 'live'`, ms(due), spaceID)
		if err != nil {
			return err
		}
		// Fewer than were compared would mean that one was removed in between, whose file
		// would come back with the repository.
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != int64(len(live)) {
			return fmt.Errorf("%w: files were removed meanwhile", ErrAttachmentState)
		}
		return SettleDiskBytes(ctx, q, spaceID)
	})
}

// PendingDiskMoves are the spaces whose attachments are kept apart (in the bucket, once
// some went there) though they have an attachment repository, and whose last move into it, if any, did not end: "" or a job
// that is not there. Those whose move failed wait for a person, and those whose attachments
// came back from it (AssetsBack) stay.
func PendingDiskMoves(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT s.id FROM spaces s JOIN remotes r ON r.space_id = s.id AND r.role = 'assets' AND r.url <> '' AND r.used <> ?
		WHERE (s.attachments = 'disk' OR s.attachments = 'bucket' AND s.attachments_used <> 0) AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = r.job_id) ORDER BY s.id`, AssetsBack)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// inPlace takes the space's row for the rest of the transaction and checks that
// its attachments are in place; ErrPlaceLeft when they are not.
func inPlace(ctx context.Context, q Q, spaceID, place string) error {
	if err := LockSpace(ctx, q, spaceID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrPlaceLeft
		}
		return err
	}
	at, err := SpaceAttachments(ctx, q, spaceID)
	if err != nil {
		return err
	}
	if at != place {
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
	var out []Attachment
	err := EachLiveAttachment(ctx, q, spaceID, func(a Attachment) { out = append(out, a) })
	return out, err
}

// EachLiveAttachment calls fn for each of the space's attachments, by path. fn uses
// no database.
func EachLiveAttachment(ctx context.Context, q Q, spaceID string, fn func(Attachment)) error {
	rows, err := q.Query(ctx, `SELECT object_id, path, bytes, blob_id, sha256, created FROM attachments WHERE space_id = ? AND state = 'live' ORDER BY path`, spaceID)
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
		fn(a)
	}
	return rows.Err()
}

// AttachmentAt is the space's attachment at a path, asked of the table for one file:
// ErrNotFound when there is none.
func AttachmentAt(ctx context.Context, q Q, spaceID, path string) (*Attachment, error) {
	there, err := liveAt(ctx, q, spaceID, []string{path})
	if err != nil {
		return nil, err
	}
	a, ok := there[path]
	if !ok {
		return nil, ErrNotFound
	}
	return &a, nil
}

// HasDiskAttachments reports whether the space has an attachment on the server's disk,
// also one in the recycle bin, whose own row is gone.
func HasDiskAttachments(ctx context.Context, q Q, spaceID string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM attachments WHERE space_id = ? AND state = 'live' AND place = 'disk' LIMIT 1) a`, spaceID).Scan(&n)
	return n > 0, err
}

// SpaceAttachmentBytes is what the space's attachments weigh, from the rows.
func SpaceAttachmentBytes(ctx context.Context, q Q, spaceID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM attachments WHERE space_id = ? AND state = 'live'`, spaceID).Scan(&n)
	return n, err
}

// --- what the files on the disk weigh ------------------------------------------------

// spaces.disk_bytes is the sum of the bytes of the space's live rows on the disk,
// moved by the difference in the transaction that moves a row, so that nothing walks
// the disk. Every size and count of a space has it in it: size_bytes, asset_size,
// usage_bytes, usage_assets and through them the usage of its owner and tenant.
// Removed files are in none of them (RemovedBytes).

// AttachmentDiskBytes is what the space's live files on the disk weigh: the sum of
// their rows.
func AttachmentDiskBytes(ctx context.Context, q Q, spaceID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM attachments WHERE space_id = ? AND state = 'live' AND place = 'disk'`, spaceID).Scan(&n)
	return n, err
}

// addDiskBytes moves what the space's files on the disk weigh, and every count that
// has it, by delta.
func addDiskBytes(ctx context.Context, q Q, spaceID string, delta int64) error {
	if delta == 0 {
		return nil
	}
	return withSpace(ctx, q, spaceID, func(q Q) error {
		// A space never measured has no size_bytes yet, and keeps none.
		if _, err := q.Exec(ctx, `UPDATE spaces SET disk_bytes = disk_bytes + ?, size_bytes = size_bytes + ?, asset_size = asset_size + ?,
			usage_bytes = usage_bytes + ?, usage_assets = usage_assets + ? WHERE id = ?`, delta, delta, delta, delta, delta, spaceID); err != nil {
			return err
		}
		return noteTouched(ctx, q, spaceID)
	})
}

// SettleDiskBytes puts the counts of a space right from its rows, for who moves them
// in a statement of their own (files that leave the disk or come to it at once).
func SettleDiskBytes(ctx context.Context, q Q, spaceID string) error {
	return atomically(ctx, q, func(q Q) error {
		if err := LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		sum, err := AttachmentDiskBytes(ctx, q, spaceID)
		if err != nil {
			return err
		}
		var was int64
		if err := q.QueryRow(ctx, `SELECT disk_bytes FROM spaces WHERE id = ?`, spaceID).Scan(&was); err != nil {
			return err
		}
		return addDiskBytes(ctx, q, spaceID, sum-was)
	})
}

// RemovedBytes is what the removed files of these spaces still take, on the disk
// or in the bucket, until their days end; a space with none is left out.
func RemovedBytes(ctx context.Context, q Q, spaceIDs []string) (map[string]int64, error) {
	out := map[string]int64{}
	for len(spaceIDs) > 0 {
		n := min(len(spaceIDs), attachmentBatch)
		if err := func() error {
			rows, err := q.Query(ctx, `SELECT space_id, SUM(bytes) FROM attachments WHERE state = 'removed' AND space_id IN (`+placeholders(n)+`) GROUP BY space_id`, withStrings(nil, spaceIDs[:n])...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var b int64
				if err := rows.Scan(&id, &b); err != nil {
					return err
				}
				out[id] = b
			}
			return rows.Err()
		}(); err != nil {
			return nil, err
		}
		spaceIDs = spaceIDs[n:]
	}
	return out, nil
}

// WriteAttachments makes the rows of files that are about to be written to place;
// ErrPlaceLeft when the space does not keep its attachments there.
func WriteAttachments(ctx context.Context, q Q, spaceID, place string, files []Attachment, now time.Time) error {
	return writeAttachments(ctx, q, spaceID, place, place, files, now)
}

// writeAttachments is WriteAttachments for a space that keeps its attachments in from.
func writeAttachments(ctx context.Context, q Q, spaceID, from, place string, files []Attachment, now time.Time) error {
	word := placeWord(place)
	return atomically(ctx, q, func(q Q) error {
		at, err := SpaceAttachments(ctx, q, spaceID)
		if errors.Is(err, ErrNotFound) || err == nil && at != from {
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
				stmt += `(?, ?, ?, ` + word + `, 'writing', ?, ?, '', ?, ?)`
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

// FinishAttachments makes files that were written (whole, and checked) the
// space's attachments, all or none. Another upload may have put a file at one of
// the paths meanwhile: with the same contents that one stays and is in there, and
// the file written here is left to the sweeper; with others nothing is done
// (ErrAttachmentExists). ErrPlaceLeft when the space has left the place,
// ErrAttachmentState when a row was given up. now are the live files at the paths
// afterwards.
//
// instead has the objects, by path, whose file is lost: one that is still at its path
// gives it to the new file with the same contents, and is deleted (at).
func FinishAttachments(ctx context.Context, q Q, spaceID, place string, files []Attachment, instead map[string]string, at time.Time) (now []Attachment, err error) {
	err = atomically(ctx, q, func(q Q) error {
		now = nil
		if err := inPlace(ctx, q, spaceID, place); err != nil {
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
		var added int64
		for _, f := range files {
			if cur, ok := there[f.Path]; ok {
				if cur.BlobID != f.BlobID {
					return ErrAttachmentExists
				}
				if cur.Object != instead[f.Path] {
					now = append(now, cur)
					continue
				}
				if err := stepped(q.Exec(ctx, `UPDATE attachments SET state = 'deleting', due = ?, tries = 0, last_error = '' WHERE object_id = ? AND state = 'live'`, ms(at), cur.Object)); err != nil {
					return err
				}
				added -= cur.Bytes
			}
			err := stepped(q.Exec(ctx, `UPDATE attachments SET state = 'live', sha256 = ?, due = 0 WHERE object_id = ? AND space_id = ? AND state = 'writing'`, f.SHA256, f.Object, spaceID))
			if IsUnique(err) {
				return ErrAttachmentExists
			}
			if err != nil {
				return err
			}
			now = append(now, f)
			added += f.Bytes
		}
		if place != AttachmentsBucket {
			return addDiskBytes(ctx, q, spaceID, added)
		}
		return MarkBucketUsed(ctx, q, spaceID)
	})
	if err != nil {
		return nil, err
	}
	return now, nil
}

// AttachmentsUnwritten gives up files whose upload failed, to be deleted now: only
// rows that still say writing, so it is right also when it is not known whether the
// upload was finished.
func AttachmentsUnwritten(ctx context.Context, q Q, objects []string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		for len(objects) > 0 {
			n := min(len(objects), attachmentBatch)
			if _, err := q.Exec(ctx, `UPDATE attachments SET state = 'deleting', due = ?, tries = 0, last_error = '' WHERE state = 'writing' AND object_id IN (`+placeholders(n)+`)`, withStrings([]any{ms(now)}, objects[:n])...); err != nil {
				return err
			}
			objects = objects[n:]
		}
		return nil
	})
}

// --- files that come to the disk before the space does -------------------------------------

// The files of a space whose attachments are in its attachment repository, on their way to
// the server's disk: rows that say writing, and have their SHA-256 once the file is there,
// whole and flushed. They are no attachments until EnterDisk, and given up like any file
// that is written for longer than AttachmentWriteFor (KeepArrivals).

const arriving = `space_id = ? AND state <> 'live' AND state = 'writing' AND place = 'disk'`

// WriteArrivals makes the rows of such files, which are about to be written; ErrPlaceLeft
// when the space does not keep its attachments in a repository.
func WriteArrivals(ctx context.Context, q Q, spaceID string, files []Attachment, now time.Time) error {
	return writeAttachments(ctx, q, spaceID, AttachmentsGit, AttachmentsDisk, files, now)
}

// ArrivalsWritten records that the files are there; ErrAttachmentState when one was given up.
func ArrivalsWritten(ctx context.Context, q Q, files []Attachment) error {
	return atomically(ctx, q, func(q Q) error {
		for _, f := range files {
			if err := stepped(q.Exec(ctx, `UPDATE attachments SET sha256 = ? WHERE object_id = ? AND state = 'writing'`, f.SHA256, f.Object)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Arrivals are the files of the space that are being written to the disk; one that is
// there has its SHA-256.
func Arrivals(ctx context.Context, q Q, spaceID string) ([]Attachment, error) {
	rows, err := q.Query(ctx, `SELECT object_id, path, bytes, blob_id, sha256, created FROM attachments WHERE `+arriving+` ORDER BY path, object_id`, spaceID)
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

// KeepArrivals gives those files their time again from now on.
func KeepArrivals(ctx context.Context, q Q, spaceID string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE attachments SET due = ? WHERE `+arriving, ms(now.Add(AttachmentWriteFor)), spaceID)
	return err
}

// EnterDisk makes the files that arrived (had, by object) the space's attachments, and the
// disk its place, in one transaction: the attachment repository at url is not read any more.
// It stays connected as one the attachments came back from (AssetsBack), or with let its row
// goes too. Other arrivals of the space are given up. ErrPlaceLeft when the space or its
// repository is another one by now, ErrAttachmentState when a file was given up: nothing is
// done then.
func EnterDisk(ctx context.Context, q Q, spaceID, url string, had map[string]bool, let bool, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		if err := inPlace(ctx, q, spaceID, AttachmentsGit); err != nil {
			return err
		}
		change := `UPDATE remotes SET used = ? WHERE used <> ?`
		args := []any{AssetsBack, AssetsBack}
		if let {
			change, args = `DELETE FROM remotes WHERE used <> ?`, args[1:]
		}
		err := oneRow(q.Exec(ctx, change+` AND space_id = ? AND role = 'assets' AND url = ? AND url <> ''`, append(args, spaceID, url)...))
		if errors.Is(err, ErrNotFound) {
			return ErrPlaceLeft
		} else if err != nil {
			return err
		}
		there, err := Arrivals(ctx, q, spaceID)
		if err != nil {
			return err
		}
		var enter, rest []string
		for _, a := range there {
			if had[a.Object] && a.SHA256 != "" {
				enter = append(enter, a.Object)
			} else {
				rest = append(rest, a.Object)
			}
		}
		if len(enter) != len(had) {
			return fmt.Errorf("%w: %d files, not %d", ErrAttachmentState, len(enter), len(had))
		}
		for len(enter) > 0 {
			n := min(len(enter), attachmentBatch)
			res, err := q.Exec(ctx, `UPDATE attachments SET state = 'live', due = 0 WHERE state = 'writing' AND object_id IN (`+placeholders(n)+`)`, withStrings(nil, enter[:n])...)
			if err != nil {
				return err
			}
			// The sweeper does not take the space's row.
			if k, err := res.RowsAffected(); err != nil {
				return err
			} else if k != int64(n) {
				return fmt.Errorf("%w: files were given up meanwhile", ErrAttachmentState)
			}
			enter = enter[n:]
		}
		if err := AttachmentsUnwritten(ctx, q, rest, now); err != nil {
			return err
		}
		if err := oneRow(q.Exec(ctx, `UPDATE spaces SET attachments = 'disk' WHERE id = ?`, spaceID)); err != nil {
			return err
		}
		return SettleDiskBytes(ctx, q, spaceID)
	})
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

// AttachmentContents are the paths and contents (path, blob id) the space has a row for,
// live, removed or on its way out: what it can have had in a repository. A file whose
// writing never ended is none of them.
func AttachmentContents(ctx context.Context, q Q, spaceID string) (map[[2]string]bool, error) {
	rows, err := q.Query(ctx, `SELECT path, blob_id FROM attachments WHERE space_id = ? AND state <> 'writing'`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]bool{}
	for rows.Next() {
		var at [2]string
		if err := rows.Scan(&at[0], &at[1]); err != nil {
			return nil, err
		}
		out[at] = true
	}
	return out, rows.Err()
}

// --- removed, and the undo --------------------------------------------------------------

// RemovedAttachment is a file a cleanup removed, which can still be brought back.
type RemovedAttachment struct {
	Attachment
	Place     string // AttachmentsDisk or AttachmentsBucket: where its file is
	RemovedAt time.Time
	RemovedBy string
	Removal   string
}

// EachRemovedOnDisk calls fn for each of the space's removed files that are still on the
// server's disk, the last removed last: its object, contents and size. fn uses no database.
func EachRemovedOnDisk(ctx context.Context, q Q, spaceID string, fn func(Attachment)) error {
	rows, err := q.Query(ctx, `SELECT object_id, bytes, blob_id FROM attachments WHERE space_id = ? AND state = 'removed' AND place = 'disk' ORDER BY removed_at`, spaceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		a := Attachment{SpaceID: spaceID}
		if err := rows.Scan(&a.Object, &a.Bytes, &a.BlobID); err != nil {
			return err
		}
		fn(a)
	}
	return rows.Err()
}

// RemoveAttachments takes live files away and keeps them for the undo, all or
// none; ErrAttachmentState when one is not live (any more). Removed files do not
// count.
func RemoveAttachments(ctx context.Context, q Q, spaceID string, objects []string, by, removal string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		// The space's row first, as FinishAttachments takes it.
		if err := LockSpace(ctx, q, spaceID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var onDisk int64
		for _, o := range objects {
			var bytes int64
			var place string
			err := q.QueryRow(ctx, `UPDATE attachments SET state = 'removed', removed_at = ?, removed_by = ?, removal = ?, due = ?, tries = 0, last_error = ''
				WHERE object_id = ? AND space_id = ? AND state = 'live' RETURNING bytes, place`, ms(now), by, removal, ms(now.Add(AttachmentUndoFor)), o, spaceID).Scan(&bytes, &place)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrAttachmentState
			}
			if err != nil {
				return err
			}
			if place == AttachmentsDisk {
				onDisk += bytes
			}
		}
		return addDiskBytes(ctx, q, spaceID, -onDisk)
	})
}

const removedCols = `object_id, path, bytes, blob_id, sha256, created, removed_at, removed_by, removal, place`

func scanRemoved(row interface{ Scan(...any) error }, spaceID string) (RemovedAttachment, error) {
	r := RemovedAttachment{Attachment: Attachment{SpaceID: spaceID}}
	var created, at int64
	err := row.Scan(&r.Object, &r.Path, &r.Bytes, &r.BlobID, &r.SHA256, &created, &at, &r.RemovedBy, &r.Removal, &r.Place)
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
// with no removal the one removed last; with an Object that one and no other.
type AttachmentUndo struct{ Path, Removal, Object string }

// FindRemoved is the removed file each of undo names, in order: ErrNotFound when one
// is not among the removed.
func FindRemoved(ctx context.Context, q Q, spaceID string, undo []AttachmentUndo) ([]RemovedAttachment, error) {
	out := make([]RemovedAttachment, 0, len(undo))
	for _, u := range undo {
		r, err := scanRemoved(q.QueryRow(ctx, `SELECT `+removedCols+` FROM attachments WHERE space_id = ? AND state = 'removed' AND path = ? AND (? = '' OR removal = ?) AND (? = '' OR object_id = ?)
			ORDER BY removed_at DESC, object_id LIMIT 1`, spaceID, u.Path, u.Removal, u.Removal, u.Object, u.Object), spaceID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// RestoreAttachments brings removed files back, all or none: ErrNotFound when one
// is not among the removed, ErrAttachmentExists when there is a file at its path
// again, ErrPlaceLeft when the space does not keep its attachments in place any more: a
// file made live there would be nobody's. The answer are the files.
func RestoreAttachments(ctx context.Context, q Q, spaceID, place string, undo []AttachmentUndo) (back []Attachment, err error) {
	err = atomically(ctx, q, func(q Q) error {
		back = nil
		if err := inPlace(ctx, q, spaceID, place); err != nil {
			return err
		}
		var onDisk int64
		for _, u := range undo {
			rs, err := FindRemoved(ctx, q, spaceID, []AttachmentUndo{u})
			if err != nil {
				return err
			}
			r := rs[0]
			var at string
			err = q.QueryRow(ctx, `UPDATE attachments SET state = 'live', removed_at = 0, removed_by = '', removal = '', due = 0 WHERE object_id = ? AND state = 'removed' RETURNING place`, r.Object).Scan(&at)
			if errors.Is(err, sql.ErrNoRows) {
				err = ErrAttachmentState
			}
			if err == nil && at == AttachmentsDisk {
				onDisk += r.Bytes
			}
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
		return addDiskBytes(ctx, q, spaceID, onDisk)
	})
	if err != nil {
		return nil, err
	}
	return back, nil
}

// GiveUpRemoved has removed files deleted now: they were put back somewhere else. One that
// is not removed any more stays as it is.
func GiveUpRemoved(ctx context.Context, q Q, objects []string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		for _, o := range objects {
			if _, err := q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '', due = ? WHERE object_id = ? AND state = 'removed'`, ms(now), o); err != nil {
				return err
			}
		}
		return nil
	})
}

// --- deleting ---------------------------------------------------------------------------

// PurgeAttachments gives up every file a purged space has, wherever it is. It refuses
// while there is such a space (ErrAttachmentState). It reports how many files that
// are. What was being written to the disk is left to its time: nothing makes it an
// attachment any more, and no index leads to the rows of one space there.
func PurgeAttachments(ctx context.Context, q Q, spaceID string, now time.Time) (int64, error) {
	var n int64
	err := atomically(ctx, q, func(q Q) error {
		n = 0
		if _, err := SpaceAttachments(ctx, q, spaceID); !errors.Is(err, ErrNotFound) {
			return errors.Join(err, ErrAttachmentState)
		}
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE place = 'bucket' AND space_id = ?`, spaceID).Scan(&n); err != nil {
			return err
		}
		if err := giveUpBucketObjects(ctx, q, spaceID, now); err != nil {
			return err
		}
		// The list of files it lacked goes too: it kept their copies, in the bin as well.
		if _, err := q.Exec(ctx, `DELETE FROM missing_attachments WHERE space_id = ?`, spaceID); err != nil {
			return err
		}
		for _, from := range []string{`state = 'live'`, `state = 'removed'`} {
			res, err := q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '', due = ? WHERE space_id = ? AND `+from+` AND place = 'disk'`, ms(now), spaceID)
			if err != nil {
				return err
			}
			k, err := res.RowsAffected()
			if err != nil {
				return err
			}
			n += k
		}
		return nil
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

// notListedMissing holds for a row whose contents the list of missing attachments of its
// space does not name. A copy of a file on that list is all there may be of it: it is
// not deleted until the file leaves the list (put aside, back again, or the space
// gone). A write that was never finished is no copy.
const notListedMissing = `(state = 'writing' OR NOT EXISTS (SELECT 1 FROM missing_attachments m WHERE m.space_id = attachments.space_id AND m.blob_id = attachments.blob_id))`

// DueAttachment is a file the sweeper has to look at.
type DueAttachment struct {
	Object, SpaceID, State string
	Tries                  int
}

// DueAttachments returns up to limit files in place whose time has come, the longest
// due first.
func DueAttachments(ctx context.Context, q Q, place string, now time.Time, limit int) ([]DueAttachment, error) {
	rows, err := q.Query(ctx, `SELECT object_id, space_id, state, tries FROM attachments WHERE state <> 'live' AND due <= ? AND place = `+placeWord(place)+` AND `+notListedMissing+` ORDER BY due LIMIT ?`, ms(now), limit)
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
	return stepped(q.Exec(ctx, `UPDATE attachments SET state = 'deleting', tries = 0, last_error = '' WHERE object_id = ? AND `+from+` AND due <= ? AND `+notListedMissing, d.Object, ms(now)))
}

// AttachmentListedMissing reports whether the list of missing files has come to name
// the contents of a file that is due: it must not be deleted then.
func AttachmentListedMissing(ctx context.Context, q Q, object string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE object_id = ? AND NOT `+notListedMissing, object).Scan(&n)
	return n > 0, err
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

// AttachmentsGone is AttachmentGone for many files.
func AttachmentsGone(ctx context.Context, q Q, objects []string) error {
	for len(objects) > 0 {
		n := min(len(objects), attachmentBatch)
		if _, err := q.Exec(ctx, `DELETE FROM attachments WHERE state = 'deleting' AND object_id IN (`+placeholders(n)+`)`, withStrings(nil, objects[:n])...); err != nil {
			return err
		}
		objects = objects[n:]
	}
	return nil
}

// AttachmentDeleteFailed records a delete that failed: it is due again at next.
func AttachmentDeleteFailed(ctx context.Context, q Q, object, reason string, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE attachments SET tries = tries + 1, last_error = ?, due = ? WHERE object_id = ? AND state = 'deleting'`, reason, ms(next), object)
	return err
}

// AttachmentDeletesOwed counts the files in place that are given up and not deleted
// yet.
func AttachmentDeletesOwed(ctx context.Context, q Q, place string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM attachments WHERE state <> 'live' AND state = 'deleting' AND place = `+placeWord(place)+` AND `+notListedMissing).Scan(&n)
	return n, err
}

// NextAttachmentDue is when the sweeper has something to do next in place (false:
// nothing).
func NextAttachmentDue(ctx context.Context, q Q, place string) (time.Time, bool, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT due FROM attachments WHERE state <> 'live' AND place = `+placeWord(place)+` AND `+notListedMissing+` ORDER BY due LIMIT 1`).Scan(&at)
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
		if !jumped {
			// Not the hold: the sweeper of the other place may have set it since it was read.
			_, err = q.Exec(ctx, `UPDATE attachment_sweep SET seen_at = ? WHERE id = 1`, ms(now))
			return err
		}
		_, err = q.Exec(ctx, `UPDATE attachment_sweep SET seen_at = ?, hold_until = ? WHERE id = 1`, ms(now), until)
		return err
	})
	return hold, jumped, err
}

// --- the folder on the server's disk ------------------------------------------------------

// AttachmentStoreID is the id of the folder the files on the server's disk are in;
// ErrNotFound while there is none.
func AttachmentStoreID(ctx context.Context, q Q) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT store_id FROM attachment_store WHERE id = 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// SetAttachmentStoreID records the folder that was made. The answer is the id the
// database has now: another one when a folder was recorded before.
func SetAttachmentStoreID(ctx context.Context, q Q, id string) (now string, err error) {
	if _, err := q.Exec(ctx, `INSERT INTO attachment_store(id, store_id) VALUES (1, ?) ON CONFLICT (id) DO NOTHING`, id); err != nil {
		return "", err
	}
	return AttachmentStoreID(ctx, q)
}

// AnyOnDisk reports whether a row says that a file is on the server's disk.
func AnyOnDisk(ctx context.Context, q Q) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM attachments WHERE place = 'disk' LIMIT 1) a`).Scan(&n)
	return n > 0, err
}
