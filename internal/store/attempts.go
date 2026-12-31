package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// JobRemoteConnect is the kind of the jobs that connect a space to a repository.
const JobRemoteConnect = "remote.connect"

// JobStorageOwn is the kind of the jobs that move a space to repositories of the
// person's own, one of many asked for together.
const JobStorageOwn = "storage.own"

// RemoteAttemptKeep is how long the credential of a connection that failed is
// kept for another try.
const RemoteAttemptKeep = 7 * 24 * time.Hour

// RemoteAttempt is what the last connection of a space keeps outside its job:
// the token it was given, sealed, never part of the job's row.
type RemoteAttempt struct {
	SpaceID, JobID, TokenEnc string
	Created                  time.Time
}

// PutRemoteAttempt records the space's connection, in place of the one before.
func PutRemoteAttempt(ctx context.Context, q Q, a RemoteAttempt) error {
	_, err := q.Exec(ctx, `INSERT INTO remote_attempts(space_id, job_id, token_enc, created) VALUES (?, ?, ?, ?)
		ON CONFLICT (space_id) DO UPDATE SET job_id = excluded.job_id, token_enc = excluded.token_enc, created = excluded.created`,
		a.SpaceID, a.JobID, a.TokenEnc, ms(a.Created))
	return err
}

// GetRemoteAttempt is the space's record (ErrNotFound when there is none).
func GetRemoteAttempt(ctx context.Context, q Q, spaceID string) (*RemoteAttempt, error) {
	a := RemoteAttempt{SpaceID: spaceID}
	var created int64
	err := q.QueryRow(ctx, `SELECT job_id, token_enc, created FROM remote_attempts WHERE space_id = ?`, spaceID).Scan(&a.JobID, &a.TokenEnc, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	a.Created = fromMS(created)
	return &a, nil
}

// DeleteRemoteAttempt forgets the record of one job of the space.
func DeleteRemoteAttempt(ctx context.Context, q Q, spaceID, jobID string) error {
	_, err := q.Exec(ctx, `DELETE FROM remote_attempts WHERE space_id = ? AND job_id = ?`, spaceID, jobID)
	return err
}

// ForgetRemoteAttempt forgets the space's record, whatever job made it.
func ForgetRemoteAttempt(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `DELETE FROM remote_attempts WHERE space_id = ?`, spaceID)
	return err
}

// PruneRemoteAttempts forgets the records made before the time, but those of a
// job that is still queued or running.
func PruneRemoteAttempts(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM remote_attempts WHERE created < ?
		AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.id = remote_attempts.job_id AND j.state IN ('queued', 'running'))`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
