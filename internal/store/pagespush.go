package store

import (
	"context"
	"database/sql"
	"errors"
)

// PagesPush is the state of a space's pushes to GitHub Pages (schema.sql:
// pages_push). Times are milliseconds, 0 for never.
type PagesPush struct {
	SpaceID string
	// Repo, Branch, Via and User say where the files the server wrote are now;
	// Repo is empty when there are none.
	Repo, Branch, Via, User string
	// Fingerprint is that of what was pushed last.
	Fingerprint string
	PushedAt    int64
	Commit      string
	Files       int64
	Bytes       int64
	// ErrCode and ErrMsg are the last failure (empty after a success); ErrAt
	// when it happened, FailingSince when the failures began, Told when the
	// owners were told of them (0: not yet).
	ErrCode, ErrMsg string
	ErrAt           int64
	FailingSince    int64
	Told            int64
	Attempts        int64
	// NextAt is when the next try is due (0: none is waiting).
	NextAt int64
	// PagesState is on, off or unknown ("" before any push); SiteURL is the
	// address GitHub gave; PagesBranch the branch it serves.
	PagesState, SiteURL, PagesBranch string
}

const pagesPushCols = `space_id, repo, branch, via, user_id, fp, pushed_at, commit_sha, files, bytes, err_code, err_msg, err_at, failing_since, told, attempts, next_at, pages_state, site_url, pages_branch`

func (p *PagesPush) fields() []any {
	return []any{&p.SpaceID, &p.Repo, &p.Branch, &p.Via, &p.User, &p.Fingerprint, &p.PushedAt, &p.Commit, &p.Files, &p.Bytes, &p.ErrCode, &p.ErrMsg, &p.ErrAt,
		&p.FailingSince, &p.Told, &p.Attempts, &p.NextAt, &p.PagesState, &p.SiteURL, &p.PagesBranch}
}

// GetPagesPush returns the space's state; the zero state (with the id) when it has none.
func GetPagesPush(ctx context.Context, q Q, spaceID string) (PagesPush, error) {
	p := PagesPush{SpaceID: spaceID}
	err := q.QueryRow(ctx, `SELECT `+pagesPushCols+` FROM pages_push WHERE space_id = ?`, spaceID).Scan(p.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return PagesPush{SpaceID: spaceID}, nil
	}
	return p, err
}

// PutPagesPush stores the state whole.
func PutPagesPush(ctx context.Context, q Q, p PagesPush) error {
	_, err := q.Exec(ctx, `INSERT INTO pages_push(`+pagesPushCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id) DO UPDATE SET repo = excluded.repo, branch = excluded.branch, via = excluded.via, user_id = excluded.user_id, fp = excluded.fp,
		pushed_at = excluded.pushed_at, commit_sha = excluded.commit_sha, files = excluded.files, bytes = excluded.bytes, err_code = excluded.err_code,
		err_msg = excluded.err_msg, err_at = excluded.err_at, failing_since = excluded.failing_since, told = excluded.told, attempts = excluded.attempts,
		next_at = excluded.next_at, pages_state = excluded.pages_state, site_url = excluded.site_url, pages_branch = excluded.pages_branch`,
		p.SpaceID, p.Repo, p.Branch, p.Via, p.User, p.Fingerprint, p.PushedAt, p.Commit, p.Files, p.Bytes, p.ErrCode, p.ErrMsg, p.ErrAt,
		p.FailingSince, p.Told, p.Attempts, p.NextAt, p.PagesState, p.SiteURL, p.PagesBranch)
	return err
}
