package store

// What the prefetch of a returning person's spaces looks at (3.5, docs/api.md
// "Restoring when people come back"), and the stored waits of the storage
// pressure controller. One query each, never a scan of the server.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// PrefetchSpace is an evicted or archived space a person reaches, with what
// decides its place in the prefetch queue.
type PrefetchSpace struct {
	ID, TenantID string
	LastUsed     time.Time
	// RestoreBytes is what a restore fetches (what the clone held when it left).
	RestoreBytes int64
	Favourite    bool
}

// prefetchChunk is how many space ids one query takes.
const prefetchChunk = 500

// PrefetchSpaces says, of the ids (spaces the person reaches that the server
// holds as evicted or archived), which are really so and whose remote is ok
// (a restore of any other would fail), whether the person has a favourite in
// each, when each was last used and what its restore fetches. One query for
// every 500 ids.
func PrefetchSpaces(ctx context.Context, q Q, userID string, ids []string) ([]PrefetchSpace, error) {
	var out []PrefetchSpace
	for len(ids) > 0 {
		n := min(len(ids), prefetchChunk)
		args := make([]any, 0, n+1)
		args = append(args, userID)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", n), ",")
		rows, err := q.Query(ctx, `SELECT s.id, s.tenant_id, s.last_used, s.restore_bytes,
			CASE WHEN EXISTS (SELECT 1 FROM favorites f WHERE f.user_id = ? AND f.space_id = s.id) THEN 1 ELSE 0 END
			FROM spaces s WHERE s.id IN (`+marks+`) AND s.cache_state IN ('evicted', 'archived')
			AND s.remote_via <> '' AND s.remote_state = 'ok' AND s.pinned = 0`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p PrefetchSpace
			var used, fav int64
			if err := rows.Scan(&p.ID, &p.TenantID, &used, &p.RestoreBytes, &fav); err != nil {
				rows.Close()
				return nil, err
			}
			if used > 0 {
				p.LastUsed = fromMS(used)
			}
			p.Favourite = fav != 0
			out = append(out, p)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// UserLastActive is when the person last used the server (zero: never, or no
// such person): one primary-key lookup.
func UserLastActive(ctx context.Context, q Q, userID string) (time.Time, error) {
	var at *int64
	err := q.QueryRow(ctx, `SELECT last_active FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&at)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	if at == nil || *at <= 0 {
		return time.Time{}, nil
	}
	return fromMS(*at), nil
}

// ListRecords returns the keys and values of the site records whose key begins
// with prefix (which holds no wildcard of LIKE).
func ListRecords(ctx context.Context, q Q, prefix string) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT key, value FROM site_records WHERE key LIKE ?`, prefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// DeleteRecord removes a site record (none: nothing happens).
func DeleteRecord(ctx context.Context, q Q, key string) error {
	_, err := q.Exec(ctx, `DELETE FROM site_records WHERE key = ?`, key)
	return err
}
