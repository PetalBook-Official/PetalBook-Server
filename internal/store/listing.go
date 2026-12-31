package store

// What the server knows an attachment repository to hold: the head it last took over
// or pushed, on the repository's row, and the files (assets_listing).

import (
	"context"
	"database/sql"
	"errors"
)

// What remotes.seen_head says when it is no commit.
const (
	// ListingNoBranch: the repository had no branch.
	ListingNoBranch = "-"
	// ListingNamed: the files are those the space's pages named, no listing of the
	// repository yet.
	ListingNamed = "named"
)

// ErrListingMoved: the listing is no longer the one the change was worked out from.
var ErrListingMoved = errors.New("the listing of the attachment repository has changed meanwhile")

// AssetsListingHead is the head the space's listing is of, "" before there is one.
func AssetsListingHead(ctx context.Context, q Q, spaceID string) (string, error) {
	var head string
	err := q.QueryRow(ctx, `SELECT seen_head FROM remotes WHERE space_id = ? AND role = 'assets'`, spaceID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return head, err
}

// AssetsListing is the space's listing, by path.
func AssetsListing(ctx context.Context, q Q, spaceID string) (map[string]MissingAttachment, error) {
	rows, err := q.Query(ctx, `SELECT path, blob_id, bytes FROM assets_listing WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MissingAttachment{}
	for rows.Next() {
		var f MissingAttachment
		if err := rows.Scan(&f.Path, &f.BlobID, &f.Bytes); err != nil {
			return nil, err
		}
		out[f.Path] = f
	}
	return out, rows.Err()
}

// moveListingHead makes head what the space's listing is of, when it is of from; false
// when it is not. It comes first in a change of the listing: the row is then held.
func moveListingHead(ctx context.Context, q Q, spaceID, from, head string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE remotes SET seen_head = ? WHERE space_id = ? AND role = 'assets' AND seen_head = ?`, head, spaceID, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// TakeAssetsListing makes files, those of head, the space's listing in place of the
// one of from, in one transaction. With lost, the files of the old one that the new
// one lacks go on the list of missing ones; a file the new one has leaves that list.
// ErrListingMoved when the listing is not of from.
func TakeAssetsListing(ctx context.Context, q Q, spaceID, from, head string, files []MissingAttachment, lost bool) error {
	return atomically(ctx, q, func(q Q) error {
		if ok, err := moveListingHead(ctx, q, spaceID, from, head); err != nil || !ok {
			return errors.Join(err, ErrListingMoved)
		}
		was, err := AssetsListing(ctx, q, spaceID)
		if err != nil {
			return err
		}
		have := make(map[string]bool, len(files))
		var changed [][]any
		for _, f := range onePerPath(files) {
			have[f.Path] = true
			if old, ok := was[f.Path]; !ok || old.BlobID != f.BlobID || old.Bytes < 0 && f.Bytes >= 0 {
				changed = append(changed, []any{spaceID, f.Path, f.BlobID, f.Bytes})
			}
		}
		var gone []string
		var missing []MissingAttachment
		for path, f := range was {
			if have[path] {
				continue
			}
			gone = append(gone, path)
			f.Untold = true
			missing = append(missing, f)
		}
		if lost {
			if err := AddMissingAttachments(ctx, q, spaceID, missing); err != nil {
				return err
			}
		}
		// What the pages name is no listing: it says nothing of what is there.
		if head != ListingNamed {
			listed, err := MissingAttachments(ctx, q, spaceID, "", 0)
			if err != nil {
				return err
			}
			var back []string
			for _, f := range listed {
				if have[f.Path] {
					back = append(back, f.Path)
				}
			}
			if err := DropMissingAttachments(ctx, q, spaceID, back); err != nil {
				return err
			}
		}
		if err := deletePaths(ctx, q, "assets_listing", spaceID, gone); err != nil {
			return err
		}
		return insertListing(ctx, q, changed)
	})
}

func insertListing(ctx context.Context, q Q, rows [][]any) error {
	return insertRows(ctx, q, `INSERT INTO assets_listing(space_id, path, blob_id, bytes)`,
		`ON CONFLICT(space_id, path) DO UPDATE SET blob_id = excluded.blob_id, bytes = excluded.bytes`, rows)
}

// PushAssetsListing applies to the space's listing a push of the server's own on top
// of from, in one transaction. A listing of anything else is left as it is: the next
// one taken over has the push.
func PushAssetsListing(ctx context.Context, q Q, spaceID, from, head string, added []MissingAttachment, removed []string) error {
	return atomically(ctx, q, func(q Q) error {
		if ok, err := moveListingHead(ctx, q, spaceID, from, head); err != nil || !ok {
			return err
		}
		if err := deletePaths(ctx, q, "assets_listing", spaceID, removed); err != nil {
			return err
		}
		rows := make([][]any, 0, len(added))
		for _, f := range onePerPath(added) {
			rows = append(rows, []any{spaceID, f.Path, f.BlobID, f.Bytes})
		}
		return insertListing(ctx, q, rows)
	})
}
