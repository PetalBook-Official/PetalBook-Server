package store

// The repositories of the site's storage organisation (3.6, docs/api.md "The
// site's storage organisation"). Unlike a tenant's target, which the server
// never deletes from, the site's organisation is the server's to manage: a
// purged space's repositories are deleted there, and so are the ones a move out
// of "site" left behind, after recycle.days. These are the reads and writes
// that decision is made from; the checks that make a deletion safe (the target
// is the site's, the repository is in its organisation, no space points to it)
// are all here or in the caller's use of SiteRepoPointedTo.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// SiteRepo is a repository recorded at a target of the site.
type SiteRepo struct {
	TargetRepo
	// BehindAt is when a "behind" repository was left behind, and since when a
	// "waiting" one waits.
	BehindAt time.Time
	// Why, Reason, EmptiedAt, TryAt and Tries are of a "waiting" one (see
	// WaitRepo and EmptiedRepo).
	Why, Reason      string
	EmptiedAt, TryAt time.Time
	Tries            int
	// Namespace is the organisation of the target the repository was made at,
	// and Installation the GitHub installation of that target.
	Namespace    string
	Installation int64
	// AccountID is the id GitHub gave the organisation.
	AccountID string
}

func querySiteRepos(ctx context.Context, q Q, where, order string, args ...any) ([]SiteRepo, error) {
	rows, err := q.Query(ctx, `SELECT r.target_id, r.repo_id, r.full_name, r.role, r.space_id, r.state, r.created, r.behind_at, r.tenant_id, r.why, r.reason, r.emptied_at, r.try_at, r.tries, t.namespace, t.installation_id, t.namespace_id
		FROM storage_target_repos r JOIN storage_targets t ON t.id = r.target_id
		WHERE t.owner = 'site' AND `+where+` ORDER BY `+order, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SiteRepo
	for rows.Next() {
		var r SiteRepo
		var cr, bh, em, tr int64
		if err := rows.Scan(&r.TargetID, &r.RepoID, &r.FullName, &r.Role, &r.SpaceID, &r.State, &cr, &bh, &r.TenantID, &r.Why, &r.Reason, &em, &tr, &r.Tries, &r.Namespace, &r.Installation, &r.AccountID); err != nil {
			return nil, err
		}
		r.Created = fromMS(cr)
		if bh != 0 {
			r.BehindAt = fromMS(bh)
		}
		if em != 0 {
			r.EmptiedAt = fromMS(em)
		}
		r.TryAt = fromMS(tr)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSiteSpaceRepos lists the repositories ("used") a space has at a target
// owned by the site: what a purge of the space deletes and what a move out of
// the site leaves behind. A repository of a tenant's target is never in it.
func ListSiteSpaceRepos(ctx context.Context, q Q, spaceID string) ([]SiteRepo, error) {
	return querySiteRepos(ctx, q, `r.space_id = ? AND r.state = ?`, "r.created, r.repo_id", spaceID, TargetRepoUsed)
}

// LeaveSiteReposBehind marks the "used" repositories of the space at the site's
// targets as left behind, at the time: the space moved out of the site's
// organisation. It reports how many.
func LeaveSiteReposBehind(ctx context.Context, q Q, spaceID string, at time.Time) (int, error) {
	res, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ?, behind_at = ?
		WHERE space_id = ? AND state = ? AND target_id IN (SELECT id FROM storage_targets WHERE owner = 'site')`,
		TargetRepoBehind, ms(at), spaceID, TargetRepoUsed)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// WaitRepo records that a repository the server should delete could not be (it
// was "used", "behind" or waiting already): why it should be, in which tenant
// (for the audit), the reason it was not and when to look again. since is kept
// when it was waiting before.
func WaitRepo(ctx context.Context, q Q, r SiteRepo, why, tenant, reason string, tries int, since, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE storage_target_repos SET behind_at = CASE WHEN state = ? THEN behind_at ELSE ? END, state = ?, why = ?, tenant_id = ?, reason = ?, tries = ?, try_at = ?
		WHERE target_id = ? AND repo_id = ? AND state = ?`,
		TargetRepoWaiting, ms(since), TargetRepoWaiting, why, tenant, reason, tries, ms(next), r.TargetID, r.RepoID, r.State)
	return err
}

// EmptiedRepo records that a waiting repository's content was taken away; false
// when that was recorded before.
func EmptiedRepo(ctx context.Context, q Q, targetID string, repoID int64, at time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE storage_target_repos SET emptied_at = ? WHERE target_id = ? AND repo_id = ? AND state = ? AND emptied_at = 0`,
		ms(at), targetID, repoID, TargetRepoWaiting)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// WakeWaitingRepos has every waiting repository of the target looked at in the
// next round.
func WakeWaitingRepos(ctx context.Context, q Q, targetID string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE storage_target_repos SET try_at = ? WHERE target_id = ? AND state = ? AND try_at > ?`, ms(now), targetID, TargetRepoWaiting, ms(now))
	return err
}

// ListWaitingRepos lists every repository of the site's targets that waits to be
// deleted, the longest waiting first.
func ListWaitingRepos(ctx context.Context, q Q) ([]SiteRepo, error) {
	return querySiteRepos(ctx, q, `r.state = ?`, "r.behind_at, r.created, r.repo_id", TargetRepoWaiting)
}

// ListWaitingReposDue lists up to limit of them that are to be looked at by now,
// the longest due first.
func ListWaitingReposDue(ctx context.Context, q Q, now time.Time, limit int) ([]SiteRepo, error) {
	return querySiteRepos(ctx, q, `r.state = ? AND r.try_at <= ?`, "r.try_at, r.behind_at, r.repo_id LIMIT ?", TargetRepoWaiting, ms(now), limit)
}

// WaitingRepo is one of them; ErrNotFound when it is not waiting.
func WaitingRepo(ctx context.Context, q Q, targetID string, repoID int64) (*SiteRepo, error) {
	l, err := querySiteRepos(ctx, q, `r.target_id = ? AND r.repo_id = ? AND r.state = ?`, "r.repo_id", targetID, repoID, TargetRepoWaiting)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0], nil
}

// SpaceItemBusy says whether the space is in the recycle bin and not at rest
// there: it is being purged or restored, or that was cut short and is taken up
// again.
func SpaceItemBusy(ctx context.Context, q Q, spaceID string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM recycle_items WHERE space_id = ? AND job_id <> '' LIMIT 1`, spaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ReleaseBehindRepo marks a repository left behind, or waiting, as released: the
// server no longer deletes it (something points to it, or it is not the site's).
func ReleaseBehindRepo(ctx context.Context, q Q, targetID string, repoID int64) error {
	_, err := q.Exec(ctx, `UPDATE storage_target_repos SET state = ? WHERE target_id = ? AND repo_id = ? AND state IN (?, ?)`,
		TargetRepoReleased, targetID, repoID, TargetRepoBehind, TargetRepoWaiting)
	return err
}

// SpaceTenantAny is the tenant of a space that is live or in the recycle bin
// ("" when it is neither: it was purged).
func SpaceTenantAny(ctx context.Context, q Q, spaceID string) (string, error) {
	if spaceID == "" {
		return DefaultTenantID, nil
	}
	var t string
	err := q.QueryRow(ctx, `SELECT tenant_id FROM spaces WHERE id = ?`, spaceID).Scan(&t)
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = q.QueryRow(ctx, `SELECT tenant_id FROM recycle_items WHERE space_id = ? LIMIT 1`, spaceID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultTenantID, nil
	}
	return t, err
}

// SiteTargetHolds is how many spaces a target of the site is still needed by: the
// spaces that follow it (live), and the ones that have repositories there that the
// server keeps record of (in the recycle bin, or repositories a move left behind
// or a purge left there and are to be deleted). A target held by any is never deleted.
func SiteTargetHolds(ctx context.Context, q Q, targetID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (
		SELECT space_id AS sid FROM remotes WHERE target_id = ?
		UNION
		SELECT space_id AS sid FROM storage_target_repos WHERE target_id = ? AND state IN (?, ?, ?) AND space_id <> ''
	) h`, targetID, targetID, TargetRepoUsed, TargetRepoBehind, TargetRepoWaiting).Scan(&n)
	return n, err
}

// PersonInTenant says whether the person is in the tenant as a space's owner may
// be: an active member of it, or, for the default tenant, a person of the
// personal home.
func PersonInTenant(ctx context.Context, q Q, userID, tenantID string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND u.disabled = 0 AND `+inTenantSQL("u", "CAST(? AS TEXT)"), userID, tenantID, tenantID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SpaceKnown says whether the server has the space: it is live, or in the
// recycle bin (and may be restored).
func SpaceKnown(ctx context.Context, q Q, spaceID string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM spaces WHERE id = ?`, spaceID).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	err = q.QueryRow(ctx, `SELECT 1 FROM recycle_items WHERE space_id = ? LIMIT 1`, spaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListBehindRepos lists up to limit repositories at the site's targets left
// behind before the time, the oldest first: the ones due to be deleted.
func ListBehindRepos(ctx context.Context, q Q, before time.Time, limit int) ([]SiteRepo, error) {
	return querySiteRepos(ctx, q, `r.state = ? AND r.behind_at < ?`, "r.behind_at, r.repo_id LIMIT ?", TargetRepoBehind, ms(before), limit)
}

// SiteRepoPointedTo says whether anything other than the repository's own
// record points at it: a remote of a space, the same repository kept ("used")
// for another space, or a space in the recycle bin whose records name it. The
// records of exceptSpace (the space being purged, or the one that left it
// behind) and the recycle item exceptItem are left out. This is the last look
// before the server deletes a repository of the site's organisation: a
// repository anything points to is never deleted.
func SiteRepoPointedTo(ctx context.Context, q Q, repo SiteRepo, url, exceptSpace, exceptItem string) (bool, error) {
	var one int
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`SELECT 1 FROM remotes WHERE repo_id = ? AND provider = (SELECT provider_id FROM storage_targets WHERE id = ?) AND space_id <> ? LIMIT 1`, []any{repo.RepoID, repo.TargetID, exceptSpace}},
		{`SELECT 1 FROM storage_target_repos WHERE repo_id = ? AND target_id = ? AND state = ? AND space_id <> ? AND space_id <> '' LIMIT 1`,
			[]any{repo.RepoID, repo.TargetID, TargetRepoUsed, exceptSpace}},
	} {
		err := q.QueryRow(ctx, stmt.sql, stmt.args...).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	norm := NormRepoURL(url)
	if norm == "" {
		return false, nil
	}
	// The address without its host, as the scp form ("host:owner/name") and the
	// URL form ("host/owner/name") both have it.
	tail := norm
	if i := strings.Index(norm, "/"); i >= 0 {
		tail = norm[i+1:]
	}
	// A remote that names the repository by its address.
	rows, err := q.Query(ctx, `SELECT url FROM remotes WHERE url <> '' AND space_id <> ? AND lower(url) LIKE ? ESCAPE '\'`, exceptSpace, "%"+likeEscape(tail)+"%")
	if err != nil {
		return false, err
	}
	found := false
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return false, err
		}
		if NormRepoURL(u) == norm {
			found = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || found {
		return found, err
	}
	// A space in the recycle bin: its records hold its remotes (address and
	// repository id); the repository's name narrows which are read.
	name := tail[strings.LastIndex(tail, "/")+1:]
	items, err := q.Query(ctx, `SELECT records FROM recycle_items WHERE kind = 'space' AND id <> ? AND space_id <> ? AND lower(records) LIKE ? ESCAPE '\'`,
		exceptItem, exceptSpace, "%"+likeEscape(name)+"%")
	if err != nil {
		return false, err
	}
	defer items.Close()
	for items.Next() {
		var rec string
		if err := items.Scan(&rec); err != nil {
			return false, err
		}
		if recordsNameRepo(rec, norm, repo.RepoID) {
			return true, nil
		}
	}
	return false, items.Err()
}

// recordsNameRepo says whether the records of a recycled space have a remote at
// the address or with the repository id. Records that cannot be read count as
// naming it: a deletion is never made on a guess.
func recordsNameRepo(raw, norm string, repoID int64) bool {
	rec, err := decodeRecords(raw)
	if err != nil {
		return true
	}
	rt := rec.Tables["remotes"]
	for _, r := range rt.Rows {
		if i := rt.col("url"); i >= 0 && i < len(r) {
			if s, ok := r[i].(string); ok && s != "" && NormRepoURL(s) == norm {
				return true
			}
		}
		if i := rt.col("repo_id"); i >= 0 && i < len(r) && repoID != 0 {
			if n, _ := jsonValue(r[i]).(int64); n == repoID {
				return true
			}
		}
	}
	return false
}

// HasUsableSiteTarget says whether the site has a storage target in use that has
// not failed its check: "site" is among the storage modes only while it does.
func HasUsableSiteTarget(ctx context.Context, q Q) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM storage_targets WHERE owner = 'site' AND in_use <> 0 AND state <> ? LIMIT 1`, TargetBroken).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SetSiteSpaceSize stores the size GitHub reports for a "site" space's
// repositories (text and attachments), read in the background, as the bytes the
// quotas count: the difference is added to the usage rows in one transaction (as
// RecordMeasurement does for a space on the server). size_bytes stays what the
// server's clone weighs, which is the pressure controller's. It does nothing
// for a space that is not at the site, and says so.
func (s *Store) SetSiteSpaceSize(ctx context.Context, spaceID string, bytes int64, at time.Time) (t Touched, counted bool, err error) {
	err = s.Tx(ctx, func(q Q) error {
		if err := LockSpace(ctx, q, spaceID); err != nil {
			return err
		}
		before, err := readSpaceUsage(ctx, q, spaceID)
		if err != nil {
			return err
		}
		if before.location != LocationSite {
			return nil
		}
		counted = true
		if err := stampMeasured(ctx, q, spaceID, at); err != nil {
			return err
		}
		res, err := q.Exec(ctx, `UPDATE spaces SET usage_bytes = ? WHERE id = ? AND usage_bytes <> ?`, bytes, spaceID, bytes)
		if err != nil {
			return err
		}
		t = Touched{UserID: before.user, TenantID: before.tenant}
		if n, _ := res.RowsAffected(); n > 0 {
			after, err := readSpaceUsage(ctx, q, spaceID)
			if err != nil {
				return err
			}
			return addUsage(ctx, q, after.changed(before)...)
		}
		return nil
	})
	return t, counted, err
}

// SpaceLocation is where the space's bytes live (server, own, tenant or site).
func SpaceLocation(ctx context.Context, q Q, spaceID string) (string, error) {
	var loc string
	err := q.QueryRow(ctx, `SELECT location FROM spaces WHERE id = ?`, spaceID).Scan(&loc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return loc, err
}

// QueueSizeNow puts the space first in the queue of the background
// measurement (it is measured at the next turn): a space that just moved into
// the site's organisation is measured there before anything else.
func QueueSizeNow(ctx context.Context, q Q, spaceID string) error {
	if err := queueMeasure(ctx, q, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE space_measure SET size_at = NULL WHERE space_id = ?`, spaceID)
	return err
}
