package store

import (
	"context"
	"time"
)

// ArchivedAt maps the id of each archived space (or one being archived) to when
// it was archived, for the manager's set of them: a list of spaces says since
// when from memory, with no query for each.
func ArchivedAt(ctx context.Context, q Q) (map[string]time.Time, error) {
	rows, err := q.Query(ctx, `SELECT id, archived_at FROM spaces WHERE cache_state IN ('archived', 'archiving')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		if at > 0 {
			out[id] = fromMS(at)
		} else {
			out[id] = time.Time{}
		}
	}
	return out, rows.Err()
}
