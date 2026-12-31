package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// MissingAttachment is an attachment a space lacks. Path is below assets/; BlobID is
// its content id, "" when not known, and Bytes -1 when that is not known. Untold: no
// startAgain has been given knowing of it.
type MissingAttachment struct {
	Path   string
	Bytes  int64
	BlobID string
	Untold bool
}

// SetMissingAttachments replaces the list of the space's missing attachments.
func SetMissingAttachments(ctx context.Context, q Q, spaceID string, files []MissingAttachment) error {
	return atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM missing_attachments WHERE space_id = ?`, spaceID); err != nil {
			return err
		}
		return AddMissingAttachments(ctx, q, spaceID, files)
	})
}

// AddMissingAttachments puts the files on the space's list, over what it says of them.
func AddMissingAttachments(ctx context.Context, q Q, spaceID string, files []MissingAttachment) error {
	rows := make([][]any, 0, len(files))
	for _, f := range onePerPath(files) {
		rows = append(rows, []any{spaceID, f.Path, f.Bytes, f.BlobID, b2i(f.Untold)})
	}
	return insertRows(ctx, q, `INSERT INTO missing_attachments(space_id, path, bytes, blob_id, untold)`,
		`ON CONFLICT(space_id, path) DO UPDATE SET bytes = excluded.bytes, blob_id = excluded.blob_id, untold = excluded.untold`, rows)
}

// onePerPath is files with the last of each path: one statement takes a row once.
func onePerPath(files []MissingAttachment) []MissingAttachment {
	at := make(map[string]int, len(files))
	out := make([]MissingAttachment, 0, len(files))
	for _, f := range files {
		if i, ok := at[f.Path]; ok {
			out[i] = f
			continue
		}
		at[f.Path] = len(out)
		out = append(out, f)
	}
	return out
}

// rowsAtOnce is how many rows one statement writes or deletes.
const rowsAtOnce = 400

// insertRows runs insert with the rows, and tail after them, a batch a statement,
// all in one transaction.
func insertRows(ctx context.Context, q Q, insert, tail string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	return atomically(ctx, q, func(q Q) error {
		for part := range slices.Chunk(rows, rowsAtOnce) {
			one := "(" + strings.TrimSuffix(strings.Repeat("?,", len(part[0])), ",") + ")"
			args := make([]any, 0, len(part)*len(part[0]))
			for _, r := range part {
				args = append(args, r...)
			}
			if _, err := q.Exec(ctx, insert+" VALUES "+strings.TrimSuffix(strings.Repeat(one+",", len(part)), ",")+" "+tail, args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// deletePaths deletes the space's rows of table that have one of the paths, a batch a
// statement.
func deletePaths(ctx context.Context, q Q, table, spaceID string, paths []string) error {
	for part := range slices.Chunk(paths, rowsAtOnce) {
		args := []any{spaceID}
		for _, p := range part {
			args = append(args, p)
		}
		if _, err := q.Exec(ctx, `DELETE FROM `+table+` WHERE space_id = ? AND path IN (`+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// TellMissingAttachments records that somebody has gone on knowing of the space's list.
func TellMissingAttachments(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `UPDATE missing_attachments SET untold = 0 WHERE space_id = ?`, spaceID)
	return err
}

// MissingAttachments lists at most limit of the space's missing attachments by
// path, after the path after ("" from the start). limit 0 is all of them.
func MissingAttachments(ctx context.Context, q Q, spaceID, after string, limit int) ([]MissingAttachment, error) {
	query, args := `SELECT path, bytes, blob_id, untold FROM missing_attachments WHERE space_id = ? AND path > ? ORDER BY path`, []any{spaceID, after}
	if limit > 0 {
		query, args = query+` LIMIT ?`, append(args, limit)
	}
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MissingAttachment
	for rows.Next() {
		var f MissingAttachment
		var untold int64
		if err := rows.Scan(&f.Path, &f.Bytes, &f.BlobID, &untold); err != nil {
			return nil, err
		}
		f.Untold = untold != 0
		out = append(out, f)
	}
	return out, rows.Err()
}

// DropMissingAttachments takes the paths off the space's list: their files are there again.
func DropMissingAttachments(ctx context.Context, q Q, spaceID string, paths []string) error {
	return deletePaths(ctx, q, "missing_attachments", spaceID, paths)
}

// NoteAttachments records a change of the space's attachments: the files added are
// no longer missing and a move under way has to account for them too, those removed
// are neither.
func NoteAttachments(ctx context.Context, q Q, spaceID string, added []MissingAttachment, removed []string) error {
	return atomically(ctx, q, func(q Q) error {
		drop := removed
		for _, f := range added {
			drop = append(drop, f.Path)
		}
		if err := DropMissingAttachments(ctx, q, spaceID, drop); err != nil {
			return err
		}
		if err := DropAssetsMoveFiles(ctx, q, spaceID, removed); err != nil {
			return err
		}
		return addAssetsMoveFiles(ctx, q, spaceID, added)
	})
}

// PutAssetsMove keeps what the move of the space's attachments by the job jobID has
// to remember, over what an earlier one kept.
func PutAssetsMove(ctx context.Context, q Q, spaceID, jobID, secret string, at time.Time, files []MissingAttachment) error {
	return atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM assets_moves WHERE space_id = ?`, spaceID); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `INSERT INTO assets_moves(space_id, job_id, secret, created) VALUES (?, ?, ?, ?)`, spaceID, jobID, secret, ms(at)); err != nil {
			return err
		}
		return addAssetsMoveFiles(ctx, q, spaceID, files)
	})
}

// addAssetsMoveFiles adds the files to the space's move, when there is one.
func addAssetsMoveFiles(ctx context.Context, q Q, spaceID string, files []MissingAttachment) error {
	if len(files) == 0 {
		return nil
	}
	var moving int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM assets_moves WHERE space_id = ?`, spaceID).Scan(&moving); err != nil || moving == 0 {
		return err
	}
	rows := make([][]any, 0, len(files))
	for _, f := range onePerPath(files) {
		rows = append(rows, []any{spaceID, f.Path, f.BlobID, f.Bytes})
	}
	return insertRows(ctx, q, `INSERT INTO assets_move_files(space_id, path, blob_id, bytes)`,
		`ON CONFLICT(space_id, path) DO UPDATE SET blob_id = excluded.blob_id, bytes = excluded.bytes`, rows)
}

// AssetsMove is what is kept of the space's move by the job jobID: its sealed secret
// and the files it has to account for, by path. ErrNotFound when none is kept.
func AssetsMove(ctx context.Context, q Q, spaceID, jobID string) (secret string, files []MissingAttachment, err error) {
	if err := q.QueryRow(ctx, `SELECT secret FROM assets_moves WHERE space_id = ? AND job_id = ?`, spaceID, jobID).Scan(&secret); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
		return "", nil, err
	}
	rows, err := q.Query(ctx, `SELECT path, blob_id, bytes FROM assets_move_files WHERE space_id = ? ORDER BY path`, spaceID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f MissingAttachment
		if err := rows.Scan(&f.Path, &f.BlobID, &f.Bytes); err != nil {
			return "", nil, err
		}
		files = append(files, f)
	}
	return secret, files, rows.Err()
}

// DropAssetsMoveFiles takes the paths off what the space's move has to account for.
func DropAssetsMoveFiles(ctx context.Context, q Q, spaceID string, paths []string) error {
	return deletePaths(ctx, q, "assets_move_files", spaceID, paths)
}

// PruneAssetsMoves deletes what is kept of moves whose job has ended or is gone.
func PruneAssetsMoves(ctx context.Context, q Q) error {
	_, err := q.Exec(ctx, `DELETE FROM assets_moves WHERE NOT EXISTS
		(SELECT 1 FROM jobs j WHERE j.id = assets_moves.job_id AND j.state IN ('queued', 'running'))`)
	return err
}

// DeleteAssetsMove forgets the space's move by the job jobID.
func DeleteAssetsMove(ctx context.Context, q Q, spaceID, jobID string) error {
	_, err := q.Exec(ctx, `DELETE FROM assets_moves WHERE space_id = ? AND job_id = ?`, spaceID, jobID)
	return err
}

// AttachmentCopies are the rows of the space's attachments the server may still
// keep a file of, in any state but being written, by content id.
func AttachmentCopies(ctx context.Context, q Q, spaceID string) (map[string][]AttachmentCopy, error) {
	rows, err := q.Query(ctx, `SELECT object_id, path, bytes, blob_id, sha256, created, place FROM attachments WHERE space_id = ? AND state <> 'writing' ORDER BY object_id`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]AttachmentCopy{}
	for rows.Next() {
		c := AttachmentCopy{Attachment: Attachment{SpaceID: spaceID}}
		var created int64
		if err := rows.Scan(&c.Object, &c.Path, &c.Bytes, &c.BlobID, &c.SHA256, &created, &c.Place); err != nil {
			return nil, err
		}
		c.Created = time.UnixMilli(created)
		out[c.BlobID] = append(out[c.BlobID], c)
	}
	return out, rows.Err()
}

// AttachmentCopy is a row of AttachmentCopies.
type AttachmentCopy struct {
	Attachment
	Place string
}

// MissingContents are the contents the lists of missing attachments name, by space.
func MissingContents(ctx context.Context, q Q) (map[string]map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT space_id, blob_id FROM missing_attachments WHERE blob_id <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var space, blob string
		if err := rows.Scan(&space, &blob); err != nil {
			return nil, err
		}
		if out[space] == nil {
			out[space] = map[string]bool{}
		}
		out[space][blob] = true
	}
	return out, rows.Err()
}
