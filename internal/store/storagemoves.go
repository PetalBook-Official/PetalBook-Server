package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// GetSpaceMode is where the space is stored now: its mode and, for "tenant",
// the storage target it is at. One read of the primary key.
func GetSpaceMode(ctx context.Context, q Q, spaceID string) (mode, target string, err error) {
	err = q.QueryRow(ctx, `SELECT storage_mode, storage_target FROM spaces WHERE id = ?`, spaceID).Scan(&mode, &target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return mode, target, err
}

// JobStorageMove is the kind of the jobs that move a space between storage
// modes or targets (3.6, docs/api.md "When the mode changes").
const JobStorageMove = "storage.move"

// JobSiteRebuild is the kind of the job that rebuilds spaces from the site's
// storage organisation (3.6, docs/api.md "The repository knows its space").
const JobSiteRebuild = "storage.rebuild"

// StorageMove is a space that is not where the organisation's rules put a new
// one: it is at Mode (and Target, for "tenant"), and the effective mode is
// not that.
type StorageMove struct {
	SpaceID string
	Name    string
	Mode    string
	// Target is the storage target a "tenant" space is at ("" for the others).
	Target   string
	Disabled bool
}

// StorageMoveFilter says which spaces of a tenant are not where new ones go.
type StorageMoveFilter struct {
	// Personal lists people's own spaces too.
	Personal bool
	Tenant   string
	// Mode and Target are the effective ones: a space whose mode is another,
	// or whose mode is "tenant" and whose target is another than Target when
	// Mode is "tenant", is listed.
	Mode, Target string
	// From, when set, narrows the list to the spaces that are in this mode now.
	From string
	// After is the cursor a page gave (ListStorageMoves' next); Limit the page's
	// size.
	After string
	Limit int
}

// ListStorageMoves lists a page of the spaces of the tenant that are not at the
// effective mode and target, in the order of the index spaces_storage (mode,
// target, id) within the tenant. It is one query over that index, which gives
// the rows in the order asked and the next page from the cursor (the last row's
// mode, target and id); nothing is sorted, and nothing outside the index's
// ranges is read. A personal space is listed only when the filter asks: it is
// nobody's organisation's to move. The next page's cursor is returned ("" at
// the end); one this list did not give is ErrBadCursor.
func ListStorageMoves(ctx context.Context, q Q, f StorageMoveFilter) ([]StorageMove, string, error) {
	limit := f.Limit
	if limit < 1 {
		limit = 50
	}
	cur := [3]string{}
	if f.After != "" {
		parts := strings.SplitN(f.After, "|", 3)
		if len(parts) != 3 {
			return nil, "", ErrBadCursor
		}
		copy(cur[:], parts)
	}
	where := []string{"tenant_id = ?", "(storage_mode, storage_target, id) > (?, ?, ?)"}
	if !f.Personal {
		where = append(where, "personal_of IS NULL")
	}
	args := []any{f.Tenant, cur[0], cur[1], cur[2]}
	// Every comparison is an equality or a range of the index's columns, so the
	// index is read at the places that match and nowhere else: "<>" would read
	// the whole tenant.
	// A mode with a target (tenant, site) is not the effective one for a space
	// of the mode at another target, which is a move too.
	if f.Mode == ModeTenant || f.Mode == ModeSite {
		var others []any
		for _, m := range []string{ModeServer, ModeOwn, ModeTenant, ModeSite} {
			if m != f.Mode {
				others = append(others, m)
			}
		}
		where = append(where, "(storage_mode IN (?, ?, ?) OR (storage_mode = ? AND (storage_target < ? OR storage_target > ?)))")
		args = append(args, others...)
		args = append(args, f.Mode, f.Target, f.Target)
	} else {
		var others []any
		for _, m := range []string{ModeServer, ModeOwn, ModeTenant, ModeSite} {
			if m != f.Mode {
				others = append(others, m)
			}
		}
		where = append(where, "storage_mode IN (?, ?, ?)")
		args = append(args, others...)
	}
	if f.From != "" {
		where = append(where, "storage_mode = ?")
		args = append(args, f.From)
	}
	args = append(args, limit+1)
	rows, err := q.Query(ctx, `SELECT id, name, storage_mode, storage_target, disabled FROM spaces WHERE `+strings.Join(where, " AND ")+` ORDER BY storage_mode, storage_target, id LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []StorageMove
	for rows.Next() {
		var m StorageMove
		var disabled int64
		if err := rows.Scan(&m.SpaceID, &m.Name, &m.Mode, &m.Target, &disabled); err != nil {
			return nil, "", err
		}
		m.Disabled = disabled != 0
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = last.Mode + "|" + last.Target + "|" + last.SpaceID
	}
	return out, next, nil
}
