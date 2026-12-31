package store

// What the server knows an attachment repository to hold: the head it last took over
// or pushed, on the repository's row, and the files (assets_listing).

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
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

// ListingChange is what taking a listing over has to write, worked out beforehand so
// that the transaction only writes and other writers wait no longer than that.
type ListingChange struct {
	spaceID, from, head string
	files               []MissingAttachment // the listing to be
	// changed are the rows to write; gone the paths that leave the listing, all all of
	// them; lost those of gone that are now missing; back the missing ones there again.
	changed          [][]any
	gone, lost, back []string
	all              bool
	takesLost        bool
}

// LostWith is the files of was, a listing of from, that are missing once files are
// the listing and the history of from was replaced. What only the pages named and the
// server never knew the contents of is no loss of a repository that has files.
func LostWith(from string, was map[string]MissingAttachment, files []MissingAttachment) []MissingAttachment {
	have := make(map[string]bool, len(files))
	for _, f := range files {
		have[f.Path] = true
	}
	var out []MissingAttachment
	for path, f := range was {
		if have[path] || from == ListingNamed && f.BlobID == "" && len(files) > 0 {
			continue
		}
		f.Untold = true
		out = append(out, f)
	}
	return out
}

// PlanAssetsListing works out how files, those of head, take the place of the space's
// listing of from. With lost, the files of the old one that the new one lacks go on the
// list of missing ones (LostWith); a file the new one has leaves that list.
// ErrListingMoved when the listing is not of from.
func PlanAssetsListing(ctx context.Context, q Q, spaceID, from, head string, files []MissingAttachment, lost bool) (*ListingChange, error) {
	now, err := AssetsListingHead(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	if now != from {
		return nil, ErrListingMoved
	}
	was, err := AssetsListing(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	c := &ListingChange{spaceID: spaceID, from: from, head: head, files: files, takesLost: lost}
	have := make(map[string]bool, len(files))
	for _, f := range onePerPath(files) {
		have[f.Path] = true
		if old, ok := was[f.Path]; !ok || old.BlobID != f.BlobID || old.Bytes < 0 && f.Bytes >= 0 {
			c.changed = append(c.changed, []any{spaceID, f.Path, f.BlobID, f.Bytes})
		}
	}
	for path := range was {
		if !have[path] {
			c.gone = append(c.gone, path)
		}
	}
	c.all = len(have) == 0
	if lost {
		for _, f := range LostWith(from, was, files) {
			c.lost = append(c.lost, f.Path)
		}
	}
	// What the pages name is no listing: it says nothing of what is there.
	if head != ListingNamed {
		listed, err := MissingAttachments(ctx, q, spaceID, "", 0)
		if err != nil {
			return nil, err
		}
		for _, f := range listed {
			if have[f.Path] {
				c.back = append(c.back, f.Path)
			}
		}
	}
	return c, nil
}

// Write makes the change, in one transaction. ErrListingMoved when the listing is no
// longer the one it was worked out from.
func (c *ListingChange) Write(ctx context.Context, q Q) error {
	return atomically(ctx, q, func(q Q) error {
		if ok, err := moveListingHead(ctx, q, c.spaceID, c.from, c.head); err != nil || !ok {
			return errors.Join(err, ErrListingMoved)
		}
		if err := c.addLost(ctx, q); err != nil {
			return err
		}
		if err := DropMissingAttachments(ctx, q, c.spaceID, c.back); err != nil {
			return err
		}
		if c.all {
			_, err := q.Exec(ctx, `DELETE FROM assets_listing WHERE space_id = ?`, c.spaceID)
			return err
		}
		if err := deletePaths(ctx, q, "assets_listing", c.spaceID, c.gone); err != nil {
			return err
		}
		return insertListing(ctx, q, c.changed)
	})
}

// addLost puts the lost files on the list of missing ones, from the listing itself.
func (c *ListingChange) addLost(ctx context.Context, q Q) error {
	const insert = `INSERT INTO missing_attachments(space_id, path, bytes, blob_id, untold)
		SELECT space_id, path, bytes, blob_id, 1 FROM assets_listing WHERE space_id = ?`
	const over = ` ON CONFLICT(space_id, path) DO UPDATE SET bytes = excluded.bytes, blob_id = excluded.blob_id, untold = excluded.untold`
	if len(c.lost) == 0 {
		return nil
	}
	if c.all && len(c.lost) == len(c.gone) {
		_, err := q.Exec(ctx, insert+over, c.spaceID)
		return err
	}
	for part := range slices.Chunk(c.lost, rowsAtOnce) {
		args := []any{c.spaceID}
		for _, p := range part {
			args = append(args, p)
		}
		if _, err := q.Exec(ctx, insert+` AND path IN (`+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)`+over, args...); err != nil {
			return err
		}
	}
	return nil
}

// Make writes the change, inside the transaction of a caller: where the listing has
// moved since it was worked out, it is worked out again there.
func (c *ListingChange) Make(ctx context.Context, q Q) error {
	err := c.Write(ctx, q)
	if !errors.Is(err, ErrListingMoved) {
		return err
	}
	from, err := AssetsListingHead(ctx, q, c.spaceID)
	if err != nil {
		return err
	}
	again, err := PlanAssetsListing(ctx, q, c.spaceID, from, c.head, c.files, c.takesLost)
	if err != nil {
		return err
	}
	return again.Write(ctx, q)
}

// TakeAssetsListing works the change out (PlanAssetsListing) and writes it.
func TakeAssetsListing(ctx context.Context, q Q, spaceID, from, head string, files []MissingAttachment, lost bool) error {
	c, err := PlanAssetsListing(ctx, q, spaceID, from, head, files, lost)
	if err != nil {
		return err
	}
	return c.Write(ctx, q)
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
