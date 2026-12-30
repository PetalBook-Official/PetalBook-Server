package store

// What the administration's page and the check command read of the attachments on
// the server's disk. Nothing here changes a row.

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// DiskAttachments is what the rows say of the files on the server's disk.
type DiskAttachments struct {
	Files, Bytes               int64 // of the spaces
	RemovedFiles, RemovedBytes int64 // in the days they can be brought back
	Owed                       int   // deletes still to be made
	OwedError                  string
	HoldUntil                  time.Time // deletes wait until then; zero when they do not
}

// LookAtDiskAttachments counts them.
func LookAtDiskAttachments(ctx context.Context, q Q) (d DiskAttachments, err error) {
	if err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments WHERE place = 'disk' AND state = 'live'`).Scan(&d.Files, &d.Bytes); err != nil {
		return d, err
	}
	if err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments WHERE place = 'disk' AND state = 'removed'`).Scan(&d.RemovedFiles, &d.RemovedBytes); err != nil {
		return d, err
	}
	if d.Owed, err = AttachmentDeletesOwed(ctx, q, AttachmentsDisk); err != nil {
		return d, err
	}
	// The error of the delete that is due latest: the table has no time of failure.
	err = q.QueryRow(ctx, `SELECT last_error FROM attachments WHERE state <> 'live' AND state = 'deleting' AND place = 'disk' AND last_error <> '' ORDER BY due DESC LIMIT 1`).Scan(&d.OwedError)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	var until int64
	err = q.QueryRow(ctx, `SELECT hold_until FROM attachment_sweep WHERE id = 1`).Scan(&until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	if until > 0 {
		d.HoldUntil = fromMS(until)
	}
	return d, nil
}

// DiskAttachmentBytes is what the attachments of the spaces and the removed ones take on
// the server's disk. The files of a space in the recycle bin are in its item's bytes
// (RecycleBytes), but for those it had removed, which are here. It is asked every round of
// the storage controller: a sum over the spaces and one over the few removed rows.
func DiskAttachmentBytes(ctx context.Context, q Q) (n int64, err error) {
	var removed int64
	if err = q.QueryRow(ctx, `SELECT COALESCE(SUM(disk_bytes), 0) FROM spaces`).Scan(&n); err != nil {
		return 0, err
	}
	err = q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM attachments WHERE state = 'removed' AND place = 'disk'`).Scan(&removed)
	return n + removed, err
}

// AnyAttachmentOf reports whether a row of any state names the space: one in the recycle
// bin, or purged, has none of its own.
func AnyAttachmentOf(ctx context.Context, q Q, spaceID string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM attachments WHERE space_id = ? LIMIT 1) a`, spaceID).Scan(&n)
	return n > 0, err
}

// AttachmentStateOf is the state of the row of an object; ErrNotFound when it has none.
func AttachmentStateOf(ctx context.Context, q Q, object string) (state string, err error) {
	err = q.QueryRow(ctx, `SELECT state FROM attachments WHERE object_id = ?`, object).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return state, err
}

// SpacesOfDiskObjects is the space of the row of each of these objects that has one on the
// server's disk.
func SpacesOfDiskObjects(ctx context.Context, q Q, objects []string) (map[string]string, error) {
	out := make(map[string]string, len(objects))
	for len(objects) > 0 {
		n := min(len(objects), attachmentBatch)
		if err := eachRow(ctx, q, `SELECT object_id, space_id FROM attachments WHERE place = 'disk' AND object_id IN (`+placeholders(n)+`)`, withStrings(nil, objects[:n]), func(rows *sql.Rows) error {
			var object, space string
			err := rows.Scan(&object, &space)
			out[object] = space
			return err
		}); err != nil {
			return nil, err
		}
		objects = objects[n:]
	}
	return out, nil
}

// DiskFile is a live or removed row of the server's disk, as the check compares it.
type DiskFile struct {
	Object, SpaceID, Path, State, SHA256 string
	Bytes                                int64
}

const diskFileCols = `SELECT object_id, space_id, path, state, sha256, bytes FROM attachments WHERE place = 'disk' AND `

// EachDiskFile calls fn for every row whose file has to be there, of one space or ("") of
// all, reading size rows at a time; page is called after each. No query is open while fn
// runs, but for the removed files of one space: their index gives no order to page by (many
// are removed at one moment), and each page would sort all of them again.
func EachDiskFile(ctx context.Context, q Q, spaceID string, size int, fn func(DiskFile) error, page func()) error {
	if spaceID == "" {
		return diskFilePages(ctx, q, size, func(last DiskFile) (string, []any) {
			return diskFileCols + `state IN ('live', 'removed') AND object_id > ? ORDER BY object_id LIMIT ?`, []any{last.Object, size}
		}, fn, page)
	}
	if err := diskFilePages(ctx, q, size, func(last DiskFile) (string, []any) {
		return diskFileCols + `space_id = ? AND state = 'live' AND path > ? ORDER BY path LIMIT ?`, []any{spaceID, last.Path, size}
	}, fn, page); err != nil {
		return err
	}
	n := 0
	return eachRow(ctx, q, diskFileCols+`space_id = ? AND state = 'removed'`, []any{spaceID}, func(rows *sql.Rows) error {
		f, err := scanDiskFile(rows)
		if err != nil {
			return err
		}
		if n++; n%size == 0 {
			page()
		}
		return fn(f)
	})
}

// diskFilePages reads page after page: next makes the query from the last row of the page
// before.
func diskFilePages(ctx context.Context, q Q, size int, next func(last DiskFile) (string, []any), fn func(DiskFile) error, page func()) error {
	var last DiskFile
	list := make([]DiskFile, 0, size)
	for {
		list = list[:0]
		stmt, args := next(last)
		if err := eachRow(ctx, q, stmt, args, func(rows *sql.Rows) error {
			f, err := scanDiskFile(rows)
			list = append(list, f)
			return err
		}); err != nil {
			return err
		}
		for _, f := range list {
			if err := fn(f); err != nil {
				return err
			}
		}
		if len(list) < size {
			return nil
		}
		last = list[len(list)-1]
		page()
	}
}

func scanDiskFile(rows *sql.Rows) (f DiskFile, err error) {
	err = rows.Scan(&f.Object, &f.SpaceID, &f.Path, &f.State, &f.SHA256, &f.Bytes)
	return f, err
}

func eachRow(ctx context.Context, q Q, stmt string, args []any, scan func(*sql.Rows) error) error {
	rows, err := q.Query(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
