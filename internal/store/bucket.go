package store

// The site's bucket for attachments and what the server recorded of it
// (docs/api.md "Attachments in an S3-compatible bucket"): the bucket's address
// and sealed keys, the spaces that keep their attachments there, one row for
// each object written (the measurement and the table the space reads), and the
// deletes the bucket still owes.

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// SiteBucket is the site's bucket. The keys are sealed.
type SiteBucket struct {
	Endpoint, Region, Bucket, Prefix string
	PathStyle                        bool
	AccessEnc, SecretEnc             string
	State, StateError                string // "ok" or "failing", and why
	CheckedAt                        time.Time
	UpdatedBy                        string
	Created, Updated                 time.Time
}

// The states of the bucket.
const (
	BucketOK      = "ok"
	BucketFailing = "failing"
)

// GetSiteBucket returns the site's bucket, or ErrNotFound.
func GetSiteBucket(ctx context.Context, q Q) (*SiteBucket, error) {
	var b SiteBucket
	var ps, checked, created, updated int64
	err := q.QueryRow(ctx, `SELECT endpoint, region, bucket, prefix, path_style, access_enc, secret_enc, state, state_error, checked_at, updated_by, created, updated
		FROM site_bucket WHERE id = 1`).Scan(&b.Endpoint, &b.Region, &b.Bucket, &b.Prefix, &ps, &b.AccessEnc, &b.SecretEnc, &b.State, &b.StateError, &checked, &b.UpdatedBy, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.PathStyle = ps != 0
	if checked > 0 {
		b.CheckedAt = fromMS(checked)
	}
	b.Created, b.Updated = fromMS(created), fromMS(updated)
	return &b, nil
}

// PutSiteBucket stores the site's bucket, replacing the one there.
func PutSiteBucket(ctx context.Context, q Q, b SiteBucket) error {
	var checked int64
	if !b.CheckedAt.IsZero() {
		checked = ms(b.CheckedAt)
	}
	_, err := q.Exec(ctx, `INSERT INTO site_bucket(id, endpoint, region, bucket, prefix, path_style, access_enc, secret_enc, state, state_error, checked_at, updated_by, created, updated)
		VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET endpoint = excluded.endpoint, region = excluded.region, bucket = excluded.bucket, prefix = excluded.prefix, path_style = excluded.path_style,
			access_enc = excluded.access_enc, secret_enc = excluded.secret_enc, state = excluded.state, state_error = excluded.state_error, checked_at = excluded.checked_at,
			updated_by = excluded.updated_by, updated = excluded.updated`,
		b.Endpoint, b.Region, b.Bucket, b.Prefix, b2i(b.PathStyle), b.AccessEnc, b.SecretEnc, b.State, b.StateError, checked, b.UpdatedBy, ms(b.Created), ms(b.Updated))
	return err
}

// RecordBucketCheck stores what a check found.
func RecordBucketCheck(ctx context.Context, q Q, state, reason string, at time.Time) error {
	res, err := q.Exec(ctx, `UPDATE site_bucket SET state = ?, state_error = ?, checked_at = ? WHERE id = 1`, state, reason, ms(at))
	return oneRow(res, err)
}

// DeleteSiteBucket removes the site's bucket.
func DeleteSiteBucket(ctx context.Context, q Q) error {
	res, err := q.Exec(ctx, `DELETE FROM site_bucket WHERE id = 1`)
	return oneRow(res, err)
}

// BucketUse is what is kept in the bucket: the spaces that place their
// attachments there, the bytes recorded, and the deletes it still owes.
type BucketUse struct {
	Spaces  int
	Bytes   int64
	Deletes int
}

// SiteBucketUse counts what the bucket holds from the recorded rows (never by
// listing the bucket). It sums every row of bucket_objects, for the
// administrator's page and the check before a change.
func SiteBucketUse(ctx context.Context, q Q) (BucketUse, error) {
	var u BucketUse
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_buckets WHERE used <> 3`).Scan(&u.Spaces); err != nil {
		return u, err
	}
	if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM bucket_objects`).Scan(&u.Bytes); err != nil {
		return u, err
	}
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM bucket_deletes`).Scan(&u.Deletes)
	return u, err
}

// BucketHeld counts what keeps the bucket in use: a space placed in it, an
// object recorded (a space in the recycle bin keeps its objects), a delete owed.
func BucketHeld(ctx context.Context, q Q) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM space_buckets WHERE used <> 3) + (SELECT COUNT(*) FROM (SELECT 1 FROM bucket_objects LIMIT 1) o) + (SELECT COUNT(*) FROM (SELECT 1 FROM bucket_removed LIMIT 1) r) + (SELECT COUNT(*) FROM bucket_deletes)`).Scan(&n)
	return n, err
}

// --- the spaces ---------------------------------------------------------------------

// SpaceBucket is the row of a space whose attachments are in the bucket. Used
// is AssetsUnused, AssetsUsed or AssetsMoved; AssetsBack once they were moved
// back into the space (the row stays, as an attachment repository's does, so
// that the last move can still be shown).
type SpaceBucket struct {
	SpaceID string
	Used    int
	JobID   string
	Created time.Time
}

// Active reports whether the space's attachments are in the bucket.
func (b *SpaceBucket) Active() bool { return b.Used != AssetsBack }

// PlaceSpaceBucket records that the space's attachments are in the bucket from
// now on; a space already placed is left as it is, and one that was moved back
// is placed again.
func PlaceSpaceBucket(ctx context.Context, q Q, spaceID string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO space_buckets(space_id, used, job_id, created) VALUES (?, 0, '', ?)
		ON CONFLICT (space_id) DO UPDATE SET used = 0 WHERE space_buckets.used = 3`, spaceID, ms(now))
	return err
}

// UnplaceSpaceBucket takes back a placement nothing was written under: before
// is the space's row as it was, nil for none.
func UnplaceSpaceBucket(ctx context.Context, q Q, spaceID string, before *SpaceBucket) error {
	if before == nil {
		_, err := q.Exec(ctx, `DELETE FROM space_buckets WHERE space_id = ?`, spaceID)
		return err
	}
	_, err := q.Exec(ctx, `UPDATE space_buckets SET used = ? WHERE space_id = ?`, before.Used, spaceID)
	return err
}

// GetSpaceBucket returns the space's row, or ErrNotFound.
func GetSpaceBucket(ctx context.Context, q Q, spaceID string) (*SpaceBucket, error) {
	var b SpaceBucket
	var created int64
	err := q.QueryRow(ctx, `SELECT space_id, used, job_id, created FROM space_buckets WHERE space_id = ?`, spaceID).Scan(&b.SpaceID, &b.Used, &b.JobID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.Created = fromMS(created)
	return &b, nil
}

// BucketSpaces is the id of every space placed in the bucket.
func BucketSpaces(ctx context.Context, q Q) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT space_id FROM space_buckets WHERE used <> 3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// MarkBucketUsed records that an attachment went to the bucket.
func MarkBucketUsed(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `UPDATE space_buckets SET used = ? WHERE space_id = ? AND used = ?`, AssetsUsed, spaceID, AssetsUnused)
	return err
}

// MarkBucketMoved records that the space's own attachments were moved in.
// With a job, only if that is still the space's last move and the space has not
// left the bucket.
func MarkBucketMoved(ctx context.Context, q Q, spaceID, jobID string) error {
	_, err := q.Exec(ctx, `UPDATE space_buckets SET used = ? WHERE space_id = ? AND (? = '' OR (job_id = ? AND used <> ?))`, AssetsMoved, spaceID, jobID, jobID, AssetsBack)
	return err
}

// SetBucketMoveJob names the last move of the space's attachments (ErrNotFound:
// the space is not placed).
func SetBucketMoveJob(ctx context.Context, q Q, spaceID, jobID string) error {
	res, err := q.Exec(ctx, `UPDATE space_buckets SET job_id = ? WHERE space_id = ?`, jobID, spaceID)
	return oneRow(res, err)
}

// MarkBucketBack records that the space's attachments were moved back into the
// space (the switch landed): its rows are removed and what the bucket still
// holds of it is queued to be deleted (everything under prefix, the key of the
// space's folder), in the caller's transaction.
func MarkBucketBack(ctx context.Context, q Q, spaceID, prefix string, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE space_buckets SET used = ? WHERE space_id = ?`, AssetsBack, spaceID); err != nil {
		return err
	}
	return ForgetBucketObjects(ctx, q, spaceID, prefix, now)
}

// ForgetBucketObjects removes the rows of the space's objects and queues the
// deletion of everything under prefix (a purge, or a move back), in the
// caller's transaction. The prefix is deleted whatever the rows say: an object
// is written before its row, so one may be there that no row names.
func ForgetBucketObjects(ctx context.Context, q Q, spaceID, prefix string, now time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM bucket_objects WHERE space_id = ?`, spaceID); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM bucket_removed WHERE space_id = ?`, spaceID); err != nil {
		return err
	}
	return QueueBucketDelete(ctx, q, prefix, "prefix", now)
}

// --- the objects --------------------------------------------------------------------

// BucketObject is one attachment written to the bucket.
type BucketObject struct {
	Path    string
	Bytes   int64
	BlobID  string
	Created time.Time
}

// BucketObjects lists the space's objects.
func BucketObjects(ctx context.Context, q Q, spaceID string) ([]BucketObject, error) {
	rows, err := q.Query(ctx, `SELECT path, bytes, blob_id, created FROM bucket_objects WHERE space_id = ? ORDER BY path`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BucketObject
	for rows.Next() {
		var o BucketObject
		var created int64
		if err := rows.Scan(&o.Path, &o.Bytes, &o.BlobID, &created); err != nil {
			return nil, err
		}
		o.Created = fromMS(created)
		out = append(out, o)
	}
	return out, rows.Err()
}

// PutBucketObjects records objects that are in the bucket now, in the caller's
// transaction. An object recorded already keeps its time. A file that was removed
// from the same path is not among the removed any more: its object is this one.
func PutBucketObjects(ctx context.Context, q Q, spaceID string, objs []BucketObject, now time.Time) error {
	for _, o := range objs {
		if _, err := q.Exec(ctx, `INSERT INTO bucket_objects(space_id, path, bytes, blob_id, created) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (space_id, path) DO UPDATE SET bytes = excluded.bytes, blob_id = excluded.blob_id`, spaceID, o.Path, o.Bytes, o.BlobID, ms(now)); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM bucket_removed WHERE space_id = ? AND path = ?`, spaceID, o.Path); err != nil {
			return err
		}
	}
	return nil
}

// RemoveBucketObjects deletes the rows of objects and queues their deletion
// from the bucket (keys are the whole keys, in the order of paths), in the
// caller's transaction.
func RemoveBucketObjects(ctx context.Context, q Q, spaceID string, paths, keys []string, now time.Time) error {
	for i, p := range paths {
		if _, err := q.Exec(ctx, `DELETE FROM bucket_objects WHERE space_id = ? AND path = ?`, spaceID, p); err != nil {
			return err
		}
		if err := QueueBucketDelete(ctx, q, keys[i], "object", now); err != nil {
			return err
		}
	}
	return nil
}

// BucketObjectNeeded reports whether the space has the object at the path: a file
// of its table, or a removed one that can still be restored. A delete owed for its
// key is not made then.
func BucketObjectNeeded(ctx context.Context, q Q, spaceID, path string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM bucket_objects WHERE space_id = ? AND path = ?) + (SELECT COUNT(*) FROM bucket_removed WHERE space_id = ? AND path = ?)`,
		spaceID, path, spaceID, path).Scan(&n)
	return n > 0, err
}

// SpaceBucketBytes is what the space's objects weigh, from the rows.
func SpaceBucketBytes(ctx context.Context, q Q, spaceID string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM bucket_objects WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}

// --- the deletes owed ----------------------------------------------------------------

// BucketDelete is a delete the bucket still owes.
type BucketDelete struct {
	Key, Kind string
	Tries     int
}

// QueueBucketDelete records a delete to be made, due at once; one queued
// already is made due again at once.
func QueueBucketDelete(ctx context.Context, q Q, key, kind string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO bucket_deletes(key, kind, tries, next_at, created) VALUES (?, ?, 0, ?, ?)
		ON CONFLICT (key) DO UPDATE SET next_at = excluded.next_at`, key, kind, ms(now), ms(now))
	return err
}

// DueBucketDeletes returns up to limit deletes that are due, oldest due first.
func DueBucketDeletes(ctx context.Context, q Q, now time.Time, limit int) ([]BucketDelete, error) {
	rows, err := q.Query(ctx, `SELECT key, kind, tries FROM bucket_deletes WHERE next_at <= ? ORDER BY next_at, key LIMIT ?`, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BucketDelete
	for rows.Next() {
		var d BucketDelete
		if err := rows.Scan(&d.Key, &d.Kind, &d.Tries); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// BucketDeleteDone removes a delete that was made.
func BucketDeleteDone(ctx context.Context, q Q, key string) error {
	_, err := q.Exec(ctx, `DELETE FROM bucket_deletes WHERE key = ?`, key)
	return err
}

// BucketDeleteFailed records a failed try: it is due again at next.
func BucketDeleteFailed(ctx context.Context, q Q, key, reason string, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE bucket_deletes SET tries = tries + 1, next_at = ?, last_error = ? WHERE key = ?`, ms(next), reason, key)
	return err
}

// PutOffBucketDelete makes a delete due at next without counting a failed try.
func PutOffBucketDelete(ctx context.Context, q Q, key string, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE bucket_deletes SET next_at = ? WHERE key = ?`, ms(next), key)
	return err
}

// BucketDeletesOwed counts the deletes not made yet.
func BucketDeletesOwed(ctx context.Context, q Q) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM bucket_deletes`).Scan(&n)
	return n, err
}

// NextBucketDeleteAt is when the next delete is due (false: none is owed).
func NextBucketDeleteAt(ctx context.Context, q Q) (time.Time, bool, error) {
	var at sql.NullInt64
	if err := q.QueryRow(ctx, `SELECT MIN(next_at) FROM bucket_deletes`).Scan(&at); err != nil {
		return time.Time{}, false, err
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	return fromMS(at.Int64), true, nil
}

// RecycledHadBucket reports whether the space of a recycle item had its
// attachments in the bucket when it was deleted (the item keeps the row). It
// reads the item's records, the size of the space's drafts.
func RecycledHadBucket(ctx context.Context, q Q, itemID string) (bool, error) {
	var raw string
	if err := q.QueryRow(ctx, `SELECT records FROM recycle_items WHERE id = ?`, itemID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	rec, err := decodeRecords(raw)
	if err != nil {
		return false, err
	}
	return len(rec.Tables["space_buckets"].Rows) > 0, nil
}

// --- the removed, kept for the undo ----------------------------------------------------

// BucketRemoved is an attachment a cleanup removed, whose object is still in the
// bucket.
type BucketRemoved struct {
	Path      string
	Bytes     int64
	BlobID    string
	Created   time.Time
	RemovedAt time.Time
	RemovedBy string
	Removal   string
}

// RemoveBucketObjectsKept takes the objects off the space's table (so they stop
// counting and reading) and keeps them as removed, in the caller's transaction.
// Paths the table does not have are left out.
func RemoveBucketObjectsKept(ctx context.Context, q Q, spaceID string, paths []string, by, removal string, now time.Time) error {
	for _, p := range paths {
		var bytes, created int64
		var blob string
		err := q.QueryRow(ctx, `SELECT bytes, blob_id, created FROM bucket_objects WHERE space_id = ? AND path = ?`, spaceID, p).Scan(&bytes, &blob, &created)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO bucket_removed(space_id, path, bytes, blob_id, created, removed_at, removed_by, removal) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (space_id, path) DO UPDATE SET bytes = excluded.bytes, blob_id = excluded.blob_id, created = excluded.created, removed_at = excluded.removed_at,
				removed_by = excluded.removed_by, removal = excluded.removal`, spaceID, p, bytes, blob, created, ms(now), by, removal); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM bucket_objects WHERE space_id = ? AND path = ?`, spaceID, p); err != nil {
			return err
		}
	}
	return nil
}

// BucketRemovedSince lists the space's removed attachments from since on, newest first.
func BucketRemovedSince(ctx context.Context, q Q, spaceID string, since time.Time) ([]BucketRemoved, error) {
	rows, err := q.Query(ctx, `SELECT path, bytes, blob_id, created, removed_at, removed_by, removal FROM bucket_removed WHERE space_id = ? AND removed_at >= ? ORDER BY removed_at DESC, path`, spaceID, ms(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BucketRemoved
	for rows.Next() {
		var r BucketRemoved
		var created, at int64
		if err := rows.Scan(&r.Path, &r.Bytes, &r.BlobID, &created, &at, &r.RemovedBy, &r.Removal); err != nil {
			return nil, err
		}
		r.Created, r.RemovedAt = fromMS(created), fromMS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RestoreBucketRemoved puts removed attachments back on the space's table, in
// the caller's transaction; ErrNotFound when one is not among the removed.
func RestoreBucketRemoved(ctx context.Context, q Q, spaceID string, paths []string) ([]BucketObject, error) {
	var out []BucketObject
	for _, p := range paths {
		var o BucketObject
		var created int64
		err := q.QueryRow(ctx, `SELECT bytes, blob_id, created FROM bucket_removed WHERE space_id = ? AND path = ?`, spaceID, p).Scan(&o.Bytes, &o.BlobID, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		o.Path, o.Created = p, fromMS(created)
		if _, err := q.Exec(ctx, `INSERT INTO bucket_objects(space_id, path, bytes, blob_id, created) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (space_id, path) DO UPDATE SET bytes = excluded.bytes, blob_id = excluded.blob_id`, spaceID, p, o.Bytes, o.BlobID, created); err != nil {
			return nil, err
		}
		if _, err := q.Exec(ctx, `DELETE FROM bucket_removed WHERE space_id = ? AND path = ?`, spaceID, p); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

// ExpiredBucketRemoved returns up to limit removed attachments removed before
// the time, as (space, path).
func ExpiredBucketRemoved(ctx context.Context, q Q, before time.Time, limit int) ([][2]string, error) {
	rows, err := q.Query(ctx, `SELECT space_id, path FROM bucket_removed WHERE removed_at < ? ORDER BY removed_at LIMIT ?`, ms(before), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var sp [2]string
		if err := rows.Scan(&sp[0], &sp[1]); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// DropBucketRemoved deletes the rows of the attachments removed before the time
// and queues the deletion of their objects (keys, in the order of the pairs), in
// the caller's transaction. One that was restored, added again or removed again
// since the pairs were read is left as it is.
func DropBucketRemoved(ctx context.Context, q Q, pairs [][2]string, keys []string, before, now time.Time) error {
	for i, sp := range pairs {
		err := oneRow(q.Exec(ctx, `DELETE FROM bucket_removed WHERE space_id = ? AND path = ? AND removed_at < ?`, sp[0], sp[1], ms(before)))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := QueueBucketDelete(ctx, q, keys[i], "object", now); err != nil {
			return err
		}
	}
	return nil
}
