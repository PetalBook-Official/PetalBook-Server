package store

import (
	"context"
	"strings"
	"time"
)

// What a person keeps of a space for their own switcher (space_prefs, see the
// schema): when they pinned it and when they last opened it.

// SpacePref is one person's pin and last visit of one space; a zero time is
// none.
type SpacePref struct {
	PinnedAt, VisitedAt time.Time
}

// SpacePrefs are the prefs of one person, by space id: one query, whatever
// the number of spaces (only the spaces they pinned or visited have a row).
func SpacePrefs(ctx context.Context, q Q, userID string) (map[string]SpacePref, error) {
	rows, err := q.Query(ctx, `SELECT space_id, pinned_at, visited_at FROM space_prefs WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SpacePref{}
	for rows.Next() {
		var id string
		var pin, visit *int64
		if err := rows.Scan(&id, &pin, &visit); err != nil {
			return nil, err
		}
		var p SpacePref
		if pin != nil {
			p.PinnedAt = fromMS(*pin)
		}
		if visit != nil {
			p.VisitedAt = fromMS(*visit)
		}
		out[id] = p
	}
	return out, rows.Err()
}

// PinSpace pins a space for a person, unless they already have max pinned among
// the spaces they reach (reachable: a pin of one they cannot reach is not
// counted). It says whether the pin is there afterwards; false is the limit.
// Pinning a pinned space changes nothing. Call it in a transaction: the
// person's row is the lock, so two pins of one person cannot both pass the
// limit. ErrNotFound when the person or the space is gone.
func PinSpace(ctx context.Context, q Q, userID, spaceID string, reachable map[string]bool, max int, now time.Time) (bool, error) {
	if err := lockRow(ctx, q, "users", userID); err != nil {
		return false, err
	}
	prefs, err := SpacePrefs(ctx, q, userID)
	if err != nil {
		return false, err
	}
	if !prefs[spaceID].PinnedAt.IsZero() {
		return true, nil
	}
	n := 0
	for id, p := range prefs {
		if !p.PinnedAt.IsZero() && reachable[id] {
			n++
		}
	}
	if n >= max {
		return false, nil
	}
	// The space's own row is the check that it is there.
	res, err := q.Exec(ctx, `INSERT INTO space_prefs(user_id, space_id, pinned_at, visited_at)
		SELECT ?, s.id, ?, NULL FROM spaces s WHERE s.id = ?
		ON CONFLICT (user_id, space_id) DO UPDATE SET pinned_at = excluded.pinned_at`, userID, ms(now), spaceID)
	if err := oneRow(res, err); err != nil {
		return false, err
	}
	return true, nil
}

// UnpinSpace removes a person's pin of a space (nothing when there is none);
// a row that holds nothing else (no visit, not added to their list) goes.
func UnpinSpace(ctx context.Context, q Q, userID, spaceID string) error {
	if _, err := q.Exec(ctx, `UPDATE space_prefs SET pinned_at = NULL WHERE user_id = ? AND space_id = ?`, userID, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM space_prefs WHERE user_id = ? AND space_id = ? AND pinned_at IS NULL AND visited_at IS NULL AND added_at IS NULL`, userID, spaceID)
	return err
}

// Visit is the time a person last opened a space.
type Visit struct {
	UserID, SpaceID string
	At              time.Time
}

// RecordVisits writes visits, each as an upsert that only moves visited_at
// forward. A visit of a person or a space that is gone since is skipped, so it
// cannot fail the others. Call it in a transaction.
func RecordVisits(ctx context.Context, q Q, visits []Visit) error {
	for _, v := range visits {
		if _, err := q.Exec(ctx, `INSERT INTO space_prefs(user_id, space_id, pinned_at, visited_at)
			SELECT u.id, s.id, NULL, ? FROM users u, spaces s WHERE u.id = ? AND u.deleted_at IS NULL AND s.id = ?
			ON CONFLICT (user_id, space_id) DO UPDATE SET visited_at = excluded.visited_at
			WHERE space_prefs.visited_at IS NULL OR space_prefs.visited_at < excluded.visited_at`, ms(v.At), v.UserID, v.SpaceID); err != nil {
			return err
		}
	}
	return nil
}

// SpaceSizes are the last stored measurements (size_bytes, the figure the
// administrators' list calls sizeBytes) of the given spaces, by id; a space
// never measured is not in the map. One query for up to sizesChunk spaces, so a
// person's list costs one whatever their number of spaces.
func SpaceSizes(ctx context.Context, q Q, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	for len(ids) > 0 {
		n := min(len(ids), sizesChunk)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		ids = ids[n:]
		rows, err := q.Query(ctx, `SELECT id, size_bytes FROM spaces WHERE size_bytes IS NOT NULL AND id IN (?`+strings.Repeat(", ?", n-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var size int64
			if err := rows.Scan(&id, &size); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = size
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sizesChunk is how many ids one SpaceSizes query takes (well under the
// parameter limits of both databases).
const sizesChunk = 500
