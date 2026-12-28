package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The drop area (docs/api.md, "Drop area" and its "As built"): what a person keeps to take on another device. A row is
// one item; a file's bytes are the file DATA/drop/<id>. Every function here takes the person and finds only their rows,
// so an id of another person's is the same as one that is gone (ErrNotFound).

// The limits and defaults of the drop area.
const (
	// DropMaxItems is how many items one person holds: it bounds the person's list, their sum and the work of every
	// statement over their rows, whatever the size of the site.
	DropMaxItems = 1000
	// DropDefaultExpiryDays is the expiry of a person who chose none.
	DropDefaultExpiryDays = 7
	// DropPage is how many items a list answers at most.
	DropPage = 50
)

var (
	// ErrDropFull: the person holds DropMaxItems items.
	ErrDropFull = errors.New("store: the drop area is full")
	// ErrInvalidCursor: a list cursor the store did not make.
	ErrInvalidCursor = errors.New("store: invalid cursor")
	// ErrInvalidExpiry: an expiry that is not 0, 1, 7 or 30 days.
	ErrInvalidExpiry = errors.New("store: invalid expiry")
)

// DropQuotaError: the item would take the person's total over the limit.
type DropQuotaError struct{ Limit, Used int64 }

func (e *DropQuotaError) Error() string { return "store: the drop area has no room for that" }

// DropItem is one row.
type DropItem struct {
	ID, UserID string
	// Kind is "text", "link" or "file".
	Kind string
	// Text is a text's; URL and Title a link's; Name and Type a file's.
	Text, URL, Title, Name, Type string
	// Bytes is what the item takes of the person's room.
	Bytes  int64
	Pinned bool
	// Expires is when the sweep deletes the item; zero for never (always, while pinned).
	Expires time.Time
	Created time.Time
	// Key is the client's own name for what it sent ("" for none): one item of a person's at most has it.
	Key string
}

// NewDropID is an id for an item made at t: it sorts by time (as notifications' do).
func NewDropID(t time.Time) string { return NewNotificationID(t) }

const dropColumns = `id, user_id, kind, body, url, title, name, type, bytes, pinned, expires, created, client_key`

func scanDrop(sc interface{ Scan(...any) error }) (DropItem, error) {
	var it DropItem
	var pinned, expires, created int64
	if err := sc.Scan(&it.ID, &it.UserID, &it.Kind, &it.Text, &it.URL, &it.Title, &it.Name, &it.Type, &it.Bytes, &pinned, &expires, &created, &it.Key); err != nil {
		return DropItem{}, err
	}
	it.Pinned = pinned == 1
	if expires > 0 {
		it.Expires = fromMS(expires)
	}
	it.Created = fromMS(created)
	return it, nil
}

func dropExpiresMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// DropUsage is the person's total in bytes and their count of items: one index-only scan of at most DropMaxItems entries.
func DropUsage(ctx context.Context, q Q, user string) (bytes, items int64, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0), COUNT(*) FROM drop_items WHERE user_id = ?`, user).Scan(&bytes, &items)
	return
}

// AddDropItem inserts an item, in one step for the person: their users row is locked (what serialises two connections on
// PostgreSQL; SQLite has one writer), then their total and count are read and judged, then the row is written. A
// *DropQuotaError when the item would take the total over maxBytes, ErrDropFull at DropMaxItems; nothing is written then.
func AddDropItem(ctx context.Context, q Q, it DropItem, maxBytes int64) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", it.UserID); err != nil {
			return err
		}
		used, n, err := DropUsage(ctx, q, it.UserID)
		if err != nil {
			return err
		}
		if n >= DropMaxItems {
			return ErrDropFull
		}
		if used+it.Bytes > maxBytes {
			return &DropQuotaError{Limit: maxBytes, Used: used}
		}
		pinned := int64(0)
		if it.Pinned {
			pinned = 1
			it.Expires = time.Time{}
		}
		_, err = q.Exec(ctx, `INSERT INTO drop_items(`+dropColumns+`, fresh) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			it.ID, it.UserID, it.Kind, it.Text, it.URL, it.Title, it.Name, it.Type, it.Bytes, pinned, dropExpiresMS(it.Expires), ms(it.Created), it.Key, ms(it.Created))
		return err
	})
}

// GetDropItem reads one of the person's items; ErrNotFound for another's, one that is gone and one that has expired.
func GetDropItem(ctx context.Context, q Q, user, id string, now time.Time) (DropItem, error) {
	it, err := scanDrop(q.QueryRow(ctx, `SELECT `+dropColumns+` FROM drop_items WHERE id = ? AND user_id = ? AND (expires = 0 OR expires > ?)`, id, user, ms(now)))
	if errors.Is(err, sql.ErrNoRows) {
		return DropItem{}, ErrNotFound
	}
	return it, err
}

// The statements on keys say client_key <> '' themselves: without it neither database can use the index of the keys
// for a key that is a parameter.

// ListDropByKeys reads the person's items that have one of the keys, in the order of the list. Expired ones are not
// among them. The caller bounds the number of keys.
func ListDropByKeys(ctx context.Context, q Q, user string, keys []string, now time.Time) ([]DropItem, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := []any{user}
	for _, k := range keys {
		args = append(args, k)
	}
	rows, err := q.Query(ctx, `SELECT `+dropColumns+` FROM drop_items WHERE user_id = ? AND client_key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",")+`) AND client_key <> '' AND (expires = 0 OR expires > ?)`, append(args, ms(now))...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DropItem
	for rows.Next() {
		it, err := scanDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	// Sorted here: at most a handful, and an ORDER BY would have the database walk the person's list instead.
	slices.SortFunc(out, func(a, b DropItem) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		return strings.Compare(b.ID, a.ID)
	})
	return out, rows.Err()
}

// FreeDropKey deletes the person's item with the key if it has expired: it is gone from the API, and its key is free
// for a new one. The items returned (none or one) have files for the caller to delete.
func FreeDropKey(ctx context.Context, q Q, user, key string, now time.Time) ([]DropItem, error) {
	rows, err := q.Query(ctx, `DELETE FROM drop_items WHERE user_id = ? AND client_key = ? AND client_key <> '' AND expires > 0 AND expires <= ? RETURNING `+dropColumns, user, key, ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DropItem
	for rows.Next() {
		it, err := scanDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// DropCursor is what a list asks for to go on after the item: its place in the order (pinned first, then by id).
func DropCursor(it DropItem) string {
	p := "0"
	if it.Pinned {
		p = "1"
	}
	return p + ":" + it.ID
}

// ListDropItems reads up to limit of the person's items, pinned first then newest first, after the cursor ("" for the
// start). An item that has expired is not listed.
func ListDropItems(ctx context.Context, q Q, user, cursor string, limit int, now time.Time) ([]DropItem, error) {
	where, args := `user_id = ? AND (expires = 0 OR expires > ?)`, []any{user, ms(now)}
	if cursor != "" {
		p, id, ok := strings.Cut(cursor, ":")
		if !ok || (p != "0" && p != "1") || id == "" || len(id) > 64 {
			return nil, ErrInvalidCursor
		}
		pin, _ := strconv.ParseInt(p, 10, 64)
		where += ` AND (pinned < ? OR (pinned = ? AND id < ?))`
		args = append(args, pin, pin, id)
	}
	rows, err := q.Query(ctx, `SELECT `+dropColumns+` FROM drop_items WHERE `+where+` ORDER BY pinned DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DropItem
	for rows.Next() {
		it, err := scanDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// WithDropLock runs f in one transaction that holds the person's lock, the one an addition and a change of their expiry
// take: what f reads of the person's drop area (their expiry) is still true when it writes. f must use the q it is given.
func WithDropLock(ctx context.Context, q Q, user string, f func(q Q) error) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", user); err != nil {
			return err
		}
		return f(q)
	})
}

// SetDropPinned pins or unpins one of the person's items, at now. A pinned item has no expiry; an unpinned one gets
// unpinnedUntil (zero for never) and its days begin again at now (a later change of the expiry counts from there).
// ErrNotFound for an item that is not the person's, is gone or has expired.
func SetDropPinned(ctx context.Context, q Q, user, id string, pinned bool, now, unpinnedUntil time.Time) (DropItem, error) {
	stmt, args := `UPDATE drop_items SET pinned = 0, expires = ?, fresh = ? WHERE id = ? AND user_id = ? RETURNING `+dropColumns, []any{dropExpiresMS(unpinnedUntil), ms(now), id, user}
	if pinned { // a pin leaves the start where it was
		stmt, args = `UPDATE drop_items SET pinned = 1, expires = 0 WHERE id = ? AND user_id = ? RETURNING `+dropColumns, []any{id, user}
	}
	it, err := scanDrop(q.QueryRow(ctx, stmt, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return DropItem{}, ErrNotFound
	}
	return it, err
}

// DeleteDropItem deletes one of the person's items and returns it (its file is the caller's to delete).
func DeleteDropItem(ctx context.Context, q Q, user, id string) (DropItem, error) {
	it, err := scanDrop(q.QueryRow(ctx, `DELETE FROM drop_items WHERE id = ? AND user_id = ? RETURNING `+dropColumns, id, user))
	if errors.Is(err, sql.ErrNoRows) {
		return DropItem{}, ErrNotFound
	}
	return it, err
}

// DropExpiryDays is the person's choice of days an item is kept (0 for never).
func DropExpiryDays(ctx context.Context, q Q, user string) (int, error) {
	var d int
	err := q.QueryRow(ctx, `SELECT expiry_days FROM drop_prefs WHERE user_id = ?`, user).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return DropDefaultExpiryDays, nil
	}
	return d, err
}

// SetDropExpiryDays stores the choice (0, 1, 7 or 30; ErrInvalidExpiry otherwise) and makes it the expiry of the
// person's items that are not pinned, in one statement over their rows (at most DropMaxItems): the item's start (when it was
// made or last unpinned) + days, or never.
func SetDropExpiryDays(ctx context.Context, q Q, user string, days int) error {
	if days != 0 && days != 1 && days != 7 && days != 30 {
		return ErrInvalidExpiry
	}
	return atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", user); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO drop_prefs(user_id, expiry_days) VALUES (?, ?) ON CONFLICT(user_id) DO UPDATE SET expiry_days = excluded.expiry_days`, user, days); err != nil {
			return err
		}
		if days == 0 {
			_, err := q.Exec(ctx, `UPDATE drop_items SET expires = 0 WHERE user_id = ? AND pinned = 0 AND expires <> 0`, user)
			return err
		}
		_, err := q.Exec(ctx, `UPDATE drop_items SET expires = fresh + ? WHERE user_id = ? AND pinned = 0`, int64(days)*24*int64(time.Hour/time.Millisecond), user)
		return err
	})
}

// DeleteExpiredDrop deletes up to limit items whose time is past, of one person (user) or of everyone (""), the
// soonest first, and returns them for their files to be deleted. A pinned item is never one of them. One statement.
func DeleteExpiredDrop(ctx context.Context, q Q, user string, now time.Time, limit int) ([]DropItem, error) {
	where, args := `expires > 0 AND expires < ? AND pinned = 0`, []any{ms(now)}
	if user != "" {
		where += ` AND user_id = ?`
		args = append(args, user)
	}
	rows, err := q.Query(ctx, `DELETE FROM drop_items WHERE id IN (SELECT id FROM drop_items WHERE `+where+` ORDER BY expires LIMIT ?) RETURNING `+dropColumns, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DropItem
	for rows.Next() {
		it, err := scanDrop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// DropFilesOfUser lists the ids (the names of the files) of the person's file items.
func DropFilesOfUser(ctx context.Context, q Q, user string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT id FROM drop_items WHERE user_id = ? AND kind = 'file'`, user)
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

// DropFilesKnown says which of the file names are those of a file item.
func DropFilesKnown(ctx context.Context, q Q, names []string) (map[string]bool, error) {
	known := map[string]bool{}
	for len(names) > 0 {
		n := min(len(names), 200)
		chunk := names[:n]
		names = names[n:]
		args := make([]any, n)
		for i, f := range chunk {
			args[i] = f
		}
		rows, err := q.Query(ctx, `SELECT id FROM drop_items WHERE kind = 'file' AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			known[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return known, nil
}

// DeleteDropOfUser deletes the person's items and their choice (the account's purge; the files are the caller's).
func DeleteDropOfUser(ctx context.Context, q Q, user string) error {
	for _, stmt := range []string{`DELETE FROM drop_items WHERE user_id = ?`, `DELETE FROM drop_prefs WHERE user_id = ?`} {
		if _, err := q.Exec(ctx, stmt, user); err != nil {
			return err
		}
	}
	return nil
}
