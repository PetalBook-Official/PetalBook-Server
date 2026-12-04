package store

import (
	"context"
	"strings"
	"time"
)

// DraftInfo describes a draft without its text.
type DraftInfo struct {
	SpaceID  string
	PageID   string
	UserID   string
	Username string
	Version  string
	BaseRev  string
	Updated  time.Time
	Chars    int
}

// ListHeldDrafts lists the drafts the sweeper has set aside (stale, or for a
// page that is gone), oldest first, for an administrator to look at.
func ListHeldDrafts(ctx context.Context, q Q) ([]DraftInfo, error) {
	rows, err := q.Query(ctx, `SELECT d.space_id, d.page_id, d.user_id, u.username, d.version, d.base_rev, d.updated, LENGTH(d.body)
		FROM drafts d JOIN users u ON u.id = d.user_id WHERE d.held = 1 ORDER BY d.updated, d.space_id, d.page_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DraftInfo
	for rows.Next() {
		var d DraftInfo
		var updated int64
		if err := rows.Scan(&d.SpaceID, &d.PageID, &d.UserID, &d.Username, &d.Version, &d.BaseRev, &updated, &d.Chars); err != nil {
			return nil, err
		}
		d.Updated = fromMS(updated)
		out = append(out, d)
	}
	return out, rows.Err()
}

// PageDrafts returns every user's draft of one page, with the username.
func PageDrafts(ctx context.Context, q Q, spaceID, pageID string) ([]Draft, []string, error) {
	rows, err := q.Query(ctx, `SELECT `+prefixed("d", draftCols)+`, u.username FROM drafts d JOIN users u ON u.id = d.user_id
		WHERE d.space_id = ? AND d.page_id = ? ORDER BY d.updated`, spaceID, pageID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ds []Draft
	var names []string
	for rows.Next() {
		var d Draft
		var created, updated, held, due int64
		var name string
		if err := rows.Scan(&d.SpaceID, &d.PageID, &d.UserID, &d.Version, &d.BaseRev, &d.Meta, &d.Body, &created, &updated, &held, &due, &name); err != nil {
			return nil, nil, err
		}
		d.Created, d.Updated, d.Held, d.Due = fromMS(created), fromMS(updated), held != 0, fromMS(due)
		ds, names = append(ds, d), append(names, name)
	}
	return ds, names, rows.Err()
}

func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ", ")
	for i, c := range parts {
		parts[i] = alias + "." + c
	}
	return strings.Join(parts, ", ")
}

// SpaceDrafts returns every user's drafts in a space, held or not, with the
// username (empty if the user is gone), oldest first. It reads the texts, so
// it is for the rare deletion of a space, never for a request.
func SpaceDrafts(ctx context.Context, q Q, spaceID string) ([]Draft, []string, error) {
	rows, err := q.Query(ctx, `SELECT `+prefixed("d", draftCols)+`, COALESCE(u.username, '') FROM drafts d LEFT JOIN users u ON u.id = d.user_id
		WHERE d.space_id = ? ORDER BY d.updated, d.page_id, d.user_id`, spaceID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ds []Draft
	var names []string
	for rows.Next() {
		var d Draft
		var created, updated, held, due int64
		var name string
		if err := rows.Scan(&d.SpaceID, &d.PageID, &d.UserID, &d.Version, &d.BaseRev, &d.Meta, &d.Body, &created, &updated, &held, &due, &name); err != nil {
			return nil, nil, err
		}
		d.Created, d.Updated, d.Held, d.Due = fromMS(created), fromMS(updated), held != 0, fromMS(due)
		ds, names = append(ds, d), append(names, name)
	}
	return ds, names, rows.Err()
}
