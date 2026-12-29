package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// JobQueue counts the jobs of one kind that have not ended.
type JobQueue struct {
	Kind    string
	Running int
	// Waiting are the queued ones, Later those of them that wait for a time.
	Waiting, Later int
	// Ready is since when the one that could have begun for longest could
	// (zero: none could).
	Ready time.Time
}

// JobQueues counts the active jobs of each kind: the rows of the partial index
// jobs_active. A queued job is ready from its last change (it was asked for, or
// went back to the queue) or from the time it waits for.
func JobQueues(ctx context.Context, q Q, now time.Time) ([]JobQueue, error) {
	rows, err := q.Query(ctx, `SELECT kind, state, COUNT(*), SUM(CASE WHEN not_before > ? THEN 1 ELSE 0 END),
		MIN(CASE WHEN not_before > ? THEN NULL WHEN not_before > updated THEN not_before ELSE updated END)
		FROM jobs WHERE state IN ('queued', 'running') GROUP BY kind, state ORDER BY kind, state`, ms(now), ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobQueue
	for rows.Next() {
		var kind, state string
		var n, later int
		var ready sql.NullInt64
		if err := rows.Scan(&kind, &state, &n, &later, &ready); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Kind != kind {
			out = append(out, JobQueue{Kind: kind})
		}
		j := &out[len(out)-1]
		if state == JobRunning {
			j.Running = n
			continue
		}
		j.Waiting, j.Later = n, later
		if ready.Valid {
			j.Ready = fromMS(ready.Int64)
		}
	}
	return out, rows.Err()
}

// troubleCap bounds the rows TroubleJobCounts reads.
const troubleCap = 1000

// TroubleJobCounts counts, by kind, the jobs that failed or finished with
// failures since a time: a range of jobs_trouble_all, its newest troubleCap rows
// (nobody follows the revoking of Apple's tokens: those are left out).
func TroubleJobCounts(ctx context.Context, q Q, since time.Time) (map[string]int, error) {
	rows, err := q.Query(ctx, `SELECT kind, COUNT(*) FROM (SELECT kind FROM jobs
		WHERE (state = 'failed' OR (state = 'done' AND failed <> '[]')) AND updated >= ? AND kind <> ?
		ORDER BY updated DESC, id LIMIT ?) t GROUP BY kind`, ms(since), JobAppleRevoke, troubleCap)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return nil, err
		}
		out[kind] = n
	}
	return out, rows.Err()
}

// LastTroubleError is why the latest job of the kinds that failed did ("" when
// none did, or it finished with only some of its items failed).
func LastTroubleError(ctx context.Context, q Q, kinds []string, since time.Time) (string, error) {
	if len(kinds) == 0 {
		return "", nil
	}
	args := []any{ms(since)}
	for _, k := range kinds {
		args = append(args, k)
	}
	var why string
	err := q.QueryRow(ctx, `SELECT error FROM jobs WHERE (state = 'failed' OR (state = 'done' AND failed <> '[]')) AND updated >= ?
		AND kind IN (?`+strings.Repeat(", ?", len(kinds)-1)+`) ORDER BY updated DESC, id LIMIT 1`, args...).Scan(&why)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return why, err
}

// LastStartedJob is the latest job of a kind in a tenant that has begun
// (ErrNotFound: none is kept).
func LastStartedJob(ctx context.Context, q Q, tenant, kind string) (*Job, error) {
	return scanJob(q.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs WHERE tenant_id = ? AND kind = ? AND started > 0 ORDER BY created DESC, id DESC LIMIT 1`, tenant, kind))
}

// SpaceNames are the names of the spaces with these ids that are in the scope;
// those of personal spaces only with personal.
func SpaceNames(ctx context.Context, q Q, sc Scope, ids []string, personal bool) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	cond, scArgs := sc.cond("tenant_id")
	args = append(args, scArgs...)
	if !personal {
		cond += " AND personal_of IS NULL"
	}
	rows, err := q.Query(ctx, `SELECT id, name FROM spaces WHERE id IN (?`+strings.Repeat(", ?", len(ids)-1)+`) AND `+cond, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}
