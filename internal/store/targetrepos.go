package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The states of a repository made at a storage target (table
// storage_target_repos).
const (
	TargetRepoMade     = "made"     // the platform made it; no space has it yet
	TargetRepoUsed     = "used"     // a space follows it
	TargetRepoReleased = "released" // its space was purged: the repository is kept, untouched
	TargetRepoLeft     = "left"     // a failed creation left it: the tenant is told, a later try may take it
	// TargetRepoBehind: a space moved out of the site's organisation and left
	// it there; the server deletes it once recycle.days have passed and no space
	// points to it.
	TargetRepoBehind = "behind"
)

// TargetRepo is a repository made at a storage target.
type TargetRepo struct {
	TargetID string
	RepoID   int64
	FullName string
	Role     string // RoleContent or RoleAssets
	SpaceID  string
	State    string
	Created  time.Time
}

// PutTargetRepo records a repository the platform has just made, as "made".
func PutTargetRepo(ctx context.Context, q Q, r TargetRepo) error {
	if r.State == "" {
		r.State = TargetRepoMade
	}
	_, err := q.Exec(ctx, `INSERT INTO storage_target_repos(target_id, repo_id, full_name, role, space_id, state, created) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (target_id, repo_id) DO UPDATE SET full_name = excluded.full_name, role = excluded.role, space_id = excluded.space_id, state = excluded.state`,
		r.TargetID, r.RepoID, r.FullName, roleOr(r.Role), r.SpaceID, r.State, ms(r.Created))
	return err
}

// UseTargetRepos flips repositories made at the target to "used" by the space,
// in the transaction that records it. Only a repository still "made" changes.
func UseTargetRepos(ctx context.Context, q Q, targetID, spaceID string, repoIDs ...int64) error {
	for _, id := range repoIDs {
		// One a sweep listed as left meanwhile is the space's after all.
		res, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ?, space_id = ? WHERE target_id = ? AND repo_id = ? AND state IN (?, ?)`,
			TargetRepoUsed, spaceID, targetID, id, TargetRepoMade, TargetRepoLeft)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			continue
		}
		// None changed: fine when it is the space's already, not when it is not there.
		var state string
		if err := q.QueryRow(ctx, `SELECT state FROM storage_target_repos WHERE target_id = ? AND repo_id = ?`, targetID, id).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if state != TargetRepoUsed {
			return ErrNotFound
		}
	}
	return nil
}

// ForgetTargetRepo drops the record of a repository (it was deleted again).
func ForgetTargetRepo(ctx context.Context, q Q, targetID string, repoID int64) error {
	_, err := q.Exec(ctx, `DELETE FROM storage_target_repos WHERE target_id = ? AND repo_id = ?`, targetID, repoID)
	return err
}

// LeaveTargetRepo marks a repository that could not be deleted as left.
func LeaveTargetRepo(ctx context.Context, q Q, targetID string, repoID int64) error {
	_, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ? WHERE target_id = ? AND repo_id = ? AND state = ?`,
		TargetRepoLeft, targetID, repoID, TargetRepoMade)
	return err
}

// ClaimLeftTargetRepo takes a repository listed as left for a new try: it is
// "made" again, as of now. False when it is not listed as left any more.
func ClaimLeftTargetRepo(ctx context.Context, q Q, targetID string, repoID int64, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ?, created = ? WHERE target_id = ? AND repo_id = ? AND state = ?`,
		TargetRepoMade, ms(now), targetID, repoID, TargetRepoLeft)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseTargetRepos marks the repositories of a space purged as released.
func ReleaseTargetRepos(ctx context.Context, q Q, spaceID string) error {
	_, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ? WHERE space_id = ? AND state = ?`, TargetRepoReleased, spaceID, TargetRepoUsed)
	return err
}

// ListTargetLeftovers lists the repositories of a target that were made and
// kept without a space, newest first.
func ListTargetLeftovers(ctx context.Context, q Q, targetID string) ([]TargetRepo, error) {
	rows, err := q.Query(ctx, `SELECT target_id, repo_id, full_name, role, space_id, state, created FROM storage_target_repos
		WHERE target_id = ? AND state = ? ORDER BY created DESC, repo_id`, targetID, TargetRepoLeft)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TargetRepo
	for rows.Next() {
		var r TargetRepo
		var cr int64
		if err := rows.Scan(&r.TargetID, &r.RepoID, &r.FullName, &r.Role, &r.SpaceID, &r.State, &cr); err != nil {
			return nil, err
		}
		r.Created = fromMS(cr)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SweepTargetRepos marks the repositories "made" before the time that no space
// took (the request that made them is gone) as left, and reports how many.
func SweepTargetRepos(ctx context.Context, q Q, before time.Time) (int, error) {
	res, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ? WHERE state = ? AND created < ?`, TargetRepoLeft, TargetRepoMade, ms(before))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// TargetUseByTenant counts, for each tenant, the remotes of the role that sit
// at a storage target of the tenant's own: for the content role, the spaces made
// at one.
func TargetUseByTenant(ctx context.Context, q Q, role string) (map[string]int, error) {
	// A space in the site's organisation is the site's, not the tenant's own target's.
	rows, err := q.Query(ctx, `SELECT s.tenant_id, COUNT(*) FROM remotes r JOIN spaces s ON s.id = r.space_id
		JOIN storage_targets t ON t.id = r.target_id
		WHERE t.owner <> 'site' AND r.role = ? GROUP BY s.tenant_id`, role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var t string
		var n int
		if err := rows.Scan(&t, &n); err != nil {
			return nil, err
		}
		out[t] = n
	}
	return out, rows.Err()
}

// TenantsWithStorageTarget lists the tenants that have a storage target of
// their own in use.
func TenantsWithStorageTarget(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT owner FROM storage_targets WHERE in_use <> 0 AND owner <> 'site'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
