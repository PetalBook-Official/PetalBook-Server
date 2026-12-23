package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// NormRepoURL is the address of a repository as one string whatever the form it
// was written in: lowercase, no scheme, no user, the scp form (git@host:o/n)
// as host/o/n, no ".git" and no trailing slash. Two addresses of one
// repository on one host are equal.
func NormRepoURL(u string) string {
	u = strings.ToLower(strings.TrimSpace(u))
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
	} else if at := strings.Index(u, "@"); at >= 0 {
		if c := strings.Index(u[at:], ":"); c >= 0 {
			u = u[at+1:at+c] + "/" + strings.TrimPrefix(u[at+c+1:], "/")
		}
	}
	if at := strings.LastIndex(strings.SplitN(u, "/", 2)[0], "@"); at >= 0 {
		u = u[at+1:]
	}
	u = strings.TrimRight(u, "/")
	u = strings.TrimSuffix(u, ".git")
	return strings.TrimRight(u, "/")
}

// RepoInUse says whether a repository is the remote of a space other than the
// one asking: it is looked for by the id the provider's host gave it where the
// row has one (whichever provider on that host the row is of), else by its
// normalised address. The row of the space exceptSpace in exceptRole is
// left out (a space may connect the repository it has again), the other role of
// that space is not: its attachments are not its own content. It also looks at
// the repositories made at a storage target for another space, in any state.
func RepoInUse(ctx context.Context, q Q, provider string, repoID int64, url, exceptSpace, exceptRole string) (bool, error) {
	norm := NormRepoURL(url)
	if repoID != 0 {
		same, err := sameHostProviders(ctx, q, provider)
		if err != nil {
			return false, err
		}
		in, ids := inList(same)
		var one int
		err = q.QueryRow(ctx, `SELECT 1 FROM remotes WHERE repo_id = ? AND NOT (space_id = ? AND role = ?) AND provider IN `+in+` LIMIT 1`,
			append([]any{repoID, exceptSpace, exceptRole}, ids...)...).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		err = q.QueryRow(ctx, `SELECT 1 FROM storage_target_repos r JOIN storage_targets t ON t.id = r.target_id
			WHERE r.repo_id = ? AND r.space_id <> '' AND r.space_id <> ? AND t.provider_id IN `+in+` LIMIT 1`, append([]any{repoID, exceptSpace}, ids...)...).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if norm == "" {
		return false, nil
	}
	tail := norm
	if i := strings.Index(norm, "/"); i >= 0 {
		tail = norm[i:]
	}
	rows, err := q.Query(ctx, `SELECT url FROM remotes WHERE url <> '' AND NOT (space_id = ? AND role = ?) AND lower(url) LIKE ? ESCAPE '\'`,
		exceptSpace, exceptRole, "%"+likeEscape(tail)+"%")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return false, err
		}
		if NormRepoURL(u) == norm {
			return true, nil
		}
	}
	return false, rows.Err()
}
