package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// Why a target is broken (StateError), as the API shows it. A target that
// lacks a permission says which: "missing_permission:repository_creation".
const (
	TargetSuspended       = "suspended"
	TargetNotInstalled    = "not_installed"
	TargetNotOrganization = "not_organization"
	TargetHostNotAllowed  = "host_not_allowed"
	TargetMissingPrefix   = "missing_permission:"
)

// InUseStorageTarget returns the target new spaces of an owner go to, or
// ErrNotFound when it has none. A tenant has at most one (the index
// storage_targets_in_use).
func InUseStorageTarget(ctx context.Context, q Q, owner string) (*StorageTarget, error) {
	t, err := scanTarget(q.QueryRow(ctx, `SELECT `+targetCols+` FROM storage_targets WHERE owner = ? AND in_use <> 0 LIMIT 1`, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// StorageTargetSpaceCounts is how many spaces were made at each of the targets
// (the spaces whose content remote names it); a target with none is left out.
func StorageTargetSpaceCounts(ctx context.Context, q Q, ids []string) (map[string]int, error) {
	out := map[string]int{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	marks := make([]string, len(ids))
	for i, id := range ids {
		args[i], marks[i] = id, "?"
	}
	rows, err := q.Query(ctx, `SELECT target_id, COUNT(*) FROM remotes WHERE role = 'content' AND target_id IN (`+strings.Join(marks, ",")+`) GROUP BY target_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// StorageTargetsOnInstallation lists the targets of tenants that are made
// through a GitHub installation.
func StorageTargetsOnInstallation(ctx context.Context, q Q, provider string, installation int64) ([]StorageTarget, error) {
	return queryTargets(ctx, q, `SELECT `+targetCols+` FROM storage_targets WHERE provider_id = ? AND installation_id = ? AND installation_id <> 0 AND owner <> 'site' ORDER BY created, id`,
		provider, installation)
}

// SiteTargetsOnInstallation lists the targets of the site that are made through a
// GitHub installation (the site's own installation is connected to the default
// tenant).
func SiteTargetsOnInstallation(ctx context.Context, q Q, provider string, installation int64) ([]StorageTarget, error) {
	return queryTargets(ctx, q, `SELECT `+targetCols+` FROM storage_targets WHERE provider_id = ? AND installation_id = ? AND installation_id <> 0 AND owner = ? ORDER BY created, id`,
		provider, installation, SiteOwner)
}

// RebindStorageTargets points the broken GitHub targets of a tenant that are
// on the GitHub account accountID at a new installation: the tenant installed
// the App on the same organisation again. Their remotes follow, and the
// targets are left "checking" for the caller to check. It reports the ids of
// the targets it rebound.
func RebindStorageTargets(ctx context.Context, q Q, provider, tenant, accountID string, installation int64, now time.Time) ([]string, error) {
	if tenant == "" || accountID == "" || installation <= 0 {
		return nil, nil
	}
	var ids []string
	err := atomically(ctx, q, func(q Q) error {
		ids = nil
		olds := map[string]int64{}
		rows, err := q.Query(ctx, `SELECT id, installation_id FROM storage_targets
			WHERE owner = ? AND provider_id = ? AND namespace_id = ? AND state IN (?, ?) AND installation_id <> ? ORDER BY id`,
			tenant, provider, accountID, TargetBroken, TargetChecking, installation)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var old int64
			if err := rows.Scan(&id, &old); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			olds[id] = old
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := q.Exec(ctx, `UPDATE storage_targets SET installation_id = ?, state = ?, state_error = '', updated = ? WHERE id = ?`,
				installation, TargetChecking, ms(now), id); err != nil {
				return err
			}
			if olds[id] != 0 {
				if _, err := q.Exec(ctx, `UPDATE remotes SET installation_id = ? WHERE target_id = ? AND installation_id = ?`, installation, id, olds[id]); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return ids, err
}

// BreakStorageTargets marks a tenant's GitHub targets on an installation as
// broken, with the reason, and reports which changed (those that were not
// broken for that reason already).
func BreakStorageTargets(ctx context.Context, q Q, provider, tenant string, installation int64, reason string, now time.Time) ([]string, error) {
	var ids []string
	err := atomically(ctx, q, func(q Q) error {
		ids = nil
		rows, err := q.Query(ctx, `SELECT id FROM storage_targets WHERE owner = ? AND provider_id = ? AND installation_id = ? AND installation_id <> 0
			AND (state <> ? OR state_error <> ?) ORDER BY id`, tenant, provider, installation, TargetBroken, reason)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := q.Exec(ctx, `UPDATE storage_targets SET state = ?, state_error = ?, checked_at = ?, updated = ? WHERE id = ?`,
				TargetBroken, reason, ms(now), ms(now), id); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

// RecordStorageTargetCheck records the result of a check: the state, why it is
// broken ("" otherwise), the organisation's login as it is now (an empty one
// leaves it) and when it ran. ErrNotFound when there is no such target.
func RecordStorageTargetCheck(ctx context.Context, q Q, id, state, stateError, namespace string, at time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		if namespace != "" {
			if err := renameNamespace(ctx, q, id, namespace); err != nil {
				return err
			}
		}
		res, err := q.Exec(ctx, `UPDATE storage_targets SET state = ?, state_error = ?, checked_at = ?, updated = ? WHERE id = ?`,
			state, stateError, ms(at), ms(at), id)
		return oneRow(res, err)
	})
}

// RenameTargetNamespace records the login a target's organisation has now
// (renameNamespace).
func RenameTargetNamespace(ctx context.Context, q Q, id, namespace string) error {
	return atomically(ctx, q, func(q Q) error { return renameNamespace(ctx, q, id, namespace) })
}

// renameNamespace records the login a target's organisation has now, and with it
// the names of the repositories there: they moved with the organisation.
func renameNamespace(ctx context.Context, q Q, id, namespace string) error {
	var old string
	err := q.QueryRow(ctx, `SELECT namespace FROM storage_targets WHERE id = ?`, id).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) || err == nil && old == namespace {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE storage_target_repos SET full_name = CAST(? AS TEXT) || substr(full_name, ?) WHERE target_id = ? AND lower(full_name) LIKE ? ESCAPE '\'`,
		namespace, utf8.RuneCountInString(old)+1, id, likeEscape(strings.ToLower(old))+"/%"); err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE storage_targets SET namespace = ? WHERE id = ?`, namespace, id)
	return err
}

// RebindSiteTargets points every target of the site that is on the GitHub
// account accountID at the installation: the App was installed again on the
// organisation, or the organisation is set again as the target. What the server
// has on record of the repositories there stays with them, their remotes follow,
// and what waits is looked at in the next round. It reports the target that goes
// on being used (the one in use, else the newest), "" when there is none.
func RebindSiteTargets(ctx context.Context, q Q, provider, accountID, namespace string, installation int64, now time.Time) (string, error) {
	if accountID == "" || installation <= 0 {
		return "", nil
	}
	keep := ""
	err := atomically(ctx, q, func(q Q) error {
		keep = ""
		all, err := queryTargets(ctx, q, `SELECT `+targetCols+` FROM storage_targets WHERE owner = ? AND provider_id = ? AND namespace_id = ? ORDER BY in_use DESC, created DESC, id`,
			SiteOwner, provider, accountID)
		if err != nil {
			return err
		}
		for _, t := range all {
			if keep == "" {
				keep = t.ID
			}
			if err := renameNamespace(ctx, q, t.ID, namespace); err != nil {
				return err
			}
			if err := WakeWaitingRepos(ctx, q, t.ID, now); err != nil {
				return err
			}
			if t.InstallationID == installation {
				continue
			}
			if _, err := q.Exec(ctx, `UPDATE storage_targets SET installation_id = ?, state = ?, state_error = '', updated = ? WHERE id = ?`,
				installation, TargetChecking, ms(now), t.ID); err != nil {
				return err
			}
			if t.InstallationID != 0 {
				if _, err := q.Exec(ctx, `UPDATE remotes SET installation_id = ? WHERE target_id = ? AND installation_id = ?`, installation, t.ID, t.InstallationID); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return keep, err
}
