package store

import (
	"context"
	"database/sql"
	"errors"
)

// A space's own values of the automatic cleanup of attachments no page refers
// to (Core's docs/api.md, "Attachments no page refers to", "Automatic
// cleanup"): the space layer of the two layered settings. NULL follows the
// layers above, and a row with both NULL is not kept. The daily pass finds the
// spaces that have it on from these rows and the layers' defaults, and opens
// none to ask.

// AutoClean is the space's own values; nil follows the layers above.
type AutoClean struct {
	Enabled *bool
	Days    *int
}

// GetAutoClean returns the space's own values (both nil for a space with none).
func GetAutoClean(ctx context.Context, q Q, spaceID string) (AutoClean, error) {
	var en, days sql.NullInt64
	err := q.QueryRow(ctx, `SELECT enabled, days FROM space_autoclean WHERE space_id = ?`, spaceID).Scan(&en, &days)
	if errors.Is(err, sql.ErrNoRows) {
		return AutoClean{}, nil
	}
	if err != nil {
		return AutoClean{}, err
	}
	return autoCleanOf(en, days), nil
}

func autoCleanOf(en, days sql.NullInt64) AutoClean {
	var out AutoClean
	if en.Valid {
		v := en.Int64 != 0
		out.Enabled = &v
	}
	if days.Valid {
		v := int(days.Int64)
		out.Days = &v
	}
	return out
}

// AutoCleanChange is a write: a value that is Set is stored (nil clears it).
type AutoCleanChange struct {
	Enabled    *bool
	EnabledSet bool
	Days       *int
	DaysSet    bool
}

// SetAutoClean stores a change in one transaction and returns the values now.
func SetAutoClean(ctx context.Context, q Q, spaceID string, ch AutoCleanChange) (AutoClean, error) {
	var out AutoClean
	err := Atomically(ctx, q, func(q Q) error {
		cur, err := GetAutoClean(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if ch.EnabledSet {
			cur.Enabled = ch.Enabled
		}
		if ch.DaysSet {
			cur.Days = ch.Days
		}
		out = cur
		if cur.Enabled == nil && cur.Days == nil {
			_, err := q.Exec(ctx, `DELETE FROM space_autoclean WHERE space_id = ?`, spaceID)
			return err
		}
		var en, days any
		if cur.Enabled != nil {
			en = b2i(*cur.Enabled)
		}
		if cur.Days != nil {
			days = int64(*cur.Days)
		}
		_, err = q.Exec(ctx, `INSERT INTO space_autoclean(space_id, enabled, days) VALUES (?, ?, ?)
			ON CONFLICT (space_id) DO UPDATE SET enabled = excluded.enabled, days = excluded.days`, spaceID, en, days)
		return err
	})
	return out, err
}

// Which spaces of a tenant the daily pass looks at, given what the layers above
// say.
const (
	// AutoCleanOwnOn: only the spaces that turned it on themselves (the layers'
	// default is off).
	AutoCleanOwnOn = "own_on"
	// AutoCleanUnlessOff: every space but those that turned it off themselves
	// (the layers' default is on).
	AutoCleanUnlessOff = "unless_off"
	// AutoCleanAll: every space (a layer above locks it on).
	AutoCleanAll = "all"
)

// AutoCleanSpace is a space the daily pass may clean: its own days, nil to
// follow the layers above.
type AutoCleanSpace struct {
	ID   string
	Days *int
}

// AutoCleanSpaces returns, after the id given, at most limit spaces of the
// tenant that the pass may clean, by id: not disabled, evicted, archived, and
// with no remote that needs attention, and that may have attachments: the
// background measurement found some (asset_size), it is a partial clone (whose
// measurement writes only its size, never that part) or it has not been
// measured as a whole yet. A space measured whole at none is never opened. (A
// space over a quota is judged by the caller from the marks in memory.) It reads the spaces' own rows through the
// partial index when only the spaces that turned it on count.
func AutoCleanSpaces(ctx context.Context, q Q, tenant, mode, after string, limit int) ([]AutoCleanSpace, error) {
	cond := `s.tenant_id = ? AND s.id > ? AND s.disabled = 0 AND s.cache_state NOT IN ('evicted', 'evicting', 'archived', 'archiving')
		AND s.remote_state NOT IN ('error', 'rewritten') AND (s.asset_size > 0 OR s.cache_state = 'partial'
		OR NOT EXISTS (SELECT 1 FROM space_measure sm WHERE sm.space_id = s.id AND sm.measured_at IS NOT NULL))`
	var query string
	switch mode {
	case AutoCleanOwnOn:
		query = `SELECT s.id, a.days FROM space_autoclean a JOIN spaces s ON s.id = a.space_id WHERE a.enabled = 1 AND ` + cond
	case AutoCleanUnlessOff:
		query = `SELECT s.id, a.days FROM spaces s LEFT JOIN space_autoclean a ON a.space_id = s.id WHERE (a.enabled IS NULL OR a.enabled = 1) AND ` + cond
	case AutoCleanAll:
		query = `SELECT s.id, a.days FROM spaces s LEFT JOIN space_autoclean a ON a.space_id = s.id WHERE ` + cond
	default:
		return nil, errors.New("store: unknown auto cleanup mode")
	}
	rows, err := q.Query(ctx, query+` ORDER BY s.id LIMIT ?`, tenant, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AutoCleanSpace
	for rows.Next() {
		var sp AutoCleanSpace
		var days sql.NullInt64
		if err := rows.Scan(&sp.ID, &days); err != nil {
			return nil, err
		}
		if days.Valid {
			d := int(days.Int64)
			sp.Days = &d
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}
