package store

// The site's bucket for attachments (docs/api.md "Attachments in an S3-compatible
// bucket"): its address and sealed keys. What is kept in it is in attachments.go.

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
