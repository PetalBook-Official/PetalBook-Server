package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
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
	// LeftOut is what the last push left out, as JSON: a list of {path, reason}.
	LeftOut string
	// Waiting is the back-off of the tries for attachments that could not be
	// had, as JSON; "" when none is waited for.
	Waiting string
}

const pagesPushCols = `space_id, repo, branch, via, user_id, fp, pushed_at, commit_sha, files, bytes, err_code, err_msg, err_at, failing_since, told, attempts, next_at, pages_state, site_url, pages_branch, left_out, waiting`

func (p *PagesPush) fields() []any {
	return []any{&p.SpaceID, &p.Repo, &p.Branch, &p.Via, &p.User, &p.Fingerprint, &p.PushedAt, &p.Commit, &p.Files, &p.Bytes, &p.ErrCode, &p.ErrMsg, &p.ErrAt,
		&p.FailingSince, &p.Told, &p.Attempts, &p.NextAt, &p.PagesState, &p.SiteURL, &p.PagesBranch, &p.LeftOut, &p.Waiting}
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
	_, err := q.Exec(ctx, `INSERT INTO pages_push(`+pagesPushCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id) DO UPDATE SET repo = excluded.repo, branch = excluded.branch, via = excluded.via, user_id = excluded.user_id, fp = excluded.fp,
		pushed_at = excluded.pushed_at, commit_sha = excluded.commit_sha, files = excluded.files, bytes = excluded.bytes, err_code = excluded.err_code,
		err_msg = excluded.err_msg, err_at = excluded.err_at, failing_since = excluded.failing_since, told = excluded.told, attempts = excluded.attempts,
		next_at = excluded.next_at, pages_state = excluded.pages_state, site_url = excluded.site_url, pages_branch = excluded.pages_branch, left_out = excluded.left_out, waiting = excluded.waiting`,
		p.SpaceID, p.Repo, p.Branch, p.Via, p.User, p.Fingerprint, p.PushedAt, p.Commit, p.Files, p.Bytes, p.ErrCode, p.ErrMsg, p.ErrAt,
		p.FailingSince, p.Told, p.Attempts, p.NextAt, p.PagesState, p.SiteURL, p.PagesBranch, p.LeftOut, p.Waiting)
	return err
}

// PagesFile is what the server keeps of one path it wrote: the name of the
// content (Git's blob name), and whether the file was in the branch already (it
// is never removed then).
type PagesFile struct {
	SHA     string
	Adopted bool
	// Unsure: the push that wrote SHA is not known to have landed; Was is what
	// the path held before it ("" for a new one).
	Unsure bool
	Was    string
	Size   int64
}

// PagesFiles is what the server wrote to a target, by path: its own record, kept
// here and never read from the branch.
func PagesFiles(ctx context.Context, q Q, repo, branch string) (map[string]PagesFile, error) {
	rows, err := q.Query(ctx, `SELECT path, sha, adopted, unsure, was, size FROM pages_files WHERE repo = ? AND branch = ?`, strings.ToLower(repo), branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]PagesFile{}
	for rows.Next() {
		var p string
		var f PagesFile
		var ad, un int64
		if err := rows.Scan(&p, &f.SHA, &ad, &un, &f.Was, &f.Size); err != nil {
			return nil, err
		}
		f.Adopted, f.Unsure = ad != 0, un != 0
		out[p] = f
	}
	return out, rows.Err()
}

// SetPagesFiles makes the record of a target what now is: the paths that went
// are removed, the ones that changed or came are written. old is what PagesFiles gave.
func SetPagesFiles(ctx context.Context, q Q, repo, branch string, old, now map[string]PagesFile) error {
	repo = strings.ToLower(repo)
	return Atomically(ctx, q, func(q Q) error {
		for p := range old {
			if _, ok := now[p]; !ok {
				if _, err := q.Exec(ctx, `DELETE FROM pages_files WHERE repo = ? AND branch = ? AND path = ?`, repo, branch, p); err != nil {
					return err
				}
			}
		}
		for p, f := range now {
			if old[p] == f {
				continue
			}
			if _, err := q.Exec(ctx, `INSERT INTO pages_files(repo, branch, path, sha, adopted, unsure, was, size) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (repo, branch, path) DO UPDATE SET sha = excluded.sha, adopted = excluded.adopted, unsure = excluded.unsure, was = excluded.was, size = excluded.size`,
				repo, branch, p, f.SHA, b2i(f.Adopted), b2i(f.Unsure), f.Was, f.Size); err != nil {
				return err
			}
		}
		return nil
	})
}

// PagesTarget is what the server keeps of a target besides its files (schema.sql: pages_targets).
type PagesTarget struct {
	Repo, Branch, SpaceID, Name, Tenant string
	// Users are the people whose GitHub connections may be tried, in order; Owners are those to tell.
	Users, Owners []string
	Attempts      int64
	NextAt        int64
	ErrMsg        string
	Told          int64
	// InstallTenant and InstallUser say whose installation of the App may push there.
	InstallTenant, InstallUser string
	// Sealed is the sealed copy of a deleted person's connection, SealedAt (ms) when it was made.
	Sealed       string
	SealedAt     int64
	FailingSince int64
	AdminTold    int64
}

func join(l []string) string { return strings.Join(l, ",") }
func split(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

const pagesTargetCols = `repo, branch, space_id, name, tenant, users, owners, attempts, next_at, err_msg, told, install_tenant, install_user, sealed, sealed_at, failing_since, admin_told`

func scanPagesTarget(sc interface{ Scan(...any) error }) (PagesTarget, error) {
	var t PagesTarget
	var users, owners string
	err := sc.Scan(&t.Repo, &t.Branch, &t.SpaceID, &t.Name, &t.Tenant, &users, &owners, &t.Attempts, &t.NextAt, &t.ErrMsg, &t.Told, &t.InstallTenant, &t.InstallUser, &t.Sealed, &t.SealedAt, &t.FailingSince, &t.AdminTold)
	t.Users, t.Owners = split(users), split(owners)
	return t, err
}

// GetPagesTarget returns a target's record; ErrNotFound for none.
func GetPagesTarget(ctx context.Context, q Q, repo, branch string) (PagesTarget, error) {
	t, err := scanPagesTarget(q.QueryRow(ctx, `SELECT `+pagesTargetCols+` FROM pages_targets WHERE repo = ? AND branch = ?`, strings.ToLower(repo), branch))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// PutPagesTarget stores a target's record (the state of a removal included).
// The sealed copy of a target that is there already stays as it is: only the
// functions for copies (pagescopies.go) change it.
func PutPagesTarget(ctx context.Context, q Q, t PagesTarget) error {
	_, err := q.Exec(ctx, `INSERT INTO pages_targets(`+pagesTargetCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo, branch) DO UPDATE SET space_id = excluded.space_id, name = excluded.name, tenant = excluded.tenant, users = excluded.users,
		owners = excluded.owners, attempts = excluded.attempts, next_at = excluded.next_at, err_msg = excluded.err_msg, told = excluded.told,
		install_tenant = excluded.install_tenant, install_user = excluded.install_user,
		failing_since = excluded.failing_since, admin_told = excluded.admin_told`,
		strings.ToLower(t.Repo), t.Branch, t.SpaceID, t.Name, t.Tenant, join(t.Users), join(t.Owners), t.Attempts, t.NextAt, t.ErrMsg, t.Told, t.InstallTenant, t.InstallUser, t.Sealed, t.SealedAt, t.FailingSince, t.AdminTold)
	return err
}

// DeletePagesTarget forgets a target and what was written there.
func DeletePagesTarget(ctx context.Context, q Q, repo, branch string) error {
	repo = strings.ToLower(repo)
	return Atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM pages_files WHERE repo = ? AND branch = ?`, repo, branch); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM pages_targets WHERE repo = ? AND branch = ?`, repo, branch)
		return err
	})
}

// OrphanPagesTargets are the targets no space holds any more (it was recycled,
// purged, deleted, or its target changed or turned off): their files are to be removed.
func OrphanPagesTargets(ctx context.Context, q Q) ([]PagesTarget, error) {
	rows, err := q.Query(ctx, `SELECT `+pagesTargetCols+` FROM pages_targets t WHERE NOT EXISTS
		(SELECT 1 FROM space_publish p WHERE lower(p.gh_repo) = t.repo AND p.gh_branch = t.branch) ORDER BY repo, branch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PagesTarget
	for rows.Next() {
		t, err := scanPagesTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PagesTargetHolder is the space that has the repository and branch as its
// target ("" for none).
func PagesTargetHolder(ctx context.Context, q Q, repo, branch string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT space_id FROM space_publish WHERE lower(gh_repo) = ? AND gh_branch = ?`, strings.ToLower(repo), branch).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// PagesTargetsOfUser are the targets whose credentials include the person's connection.
func PagesTargetsOfUser(ctx context.Context, q Q, userID string) ([]PagesTarget, error) {
	rows, err := q.Query(ctx, `SELECT `+pagesTargetCols+` FROM pages_targets WHERE (',' || users || ',') LIKE ?`, "%,"+userID+",%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PagesTarget
	for rows.Next() {
		t, err := scanPagesTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SiteAdminIDs are the administrators of the whole server.
func SiteAdminIDs(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT id FROM users WHERE site_admin = 1 AND deleted_at IS NULL ORDER BY id`)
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
