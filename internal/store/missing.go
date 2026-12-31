package store

import (
	"context"
	"time"
)

// MissingAttachment is an attachment a space refers to whose file the server does
// not have. Path is below assets/; Bytes is -1 when it is not known.
type MissingAttachment struct {
	Path  string
	Bytes int64
}

// SetMissingAttachments replaces the list of the space's missing attachments.
func SetMissingAttachments(ctx context.Context, q Q, spaceID string, files []MissingAttachment) error {
	return atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM missing_attachments WHERE space_id = ?`, spaceID); err != nil {
			return err
		}
		for _, f := range files {
			if _, err := q.Exec(ctx, `INSERT INTO missing_attachments(space_id, path, bytes) VALUES (?, ?, ?)`, spaceID, f.Path, f.Bytes); err != nil {
				return err
			}
		}
		return nil
	})
}

// MissingAttachments lists at most limit of the space's missing attachments by
// path, after the path after ("" from the start). limit 0 is all of them.
func MissingAttachments(ctx context.Context, q Q, spaceID, after string, limit int) ([]MissingAttachment, error) {
	query, args := `SELECT path, bytes FROM missing_attachments WHERE space_id = ? AND path > ? ORDER BY path`, []any{spaceID, after}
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
		if err := rows.Scan(&f.Path, &f.Bytes); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// DropMissingAttachments takes the paths off the space's list: their files are there again.
func DropMissingAttachments(ctx context.Context, q Q, spaceID string, paths []string) error {
	for _, p := range paths {
		if _, err := q.Exec(ctx, `DELETE FROM missing_attachments WHERE space_id = ? AND path = ?`, spaceID, p); err != nil {
			return err
		}
	}
	return nil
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
