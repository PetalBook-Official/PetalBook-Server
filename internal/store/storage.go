package store

// Storage records of milestone 3.1 (see docs/api.md, "Server storage"): when a
// space was last used, what its copy on the server is, the administrators'
// pin and exemption, and the queries the storage policy and the eviction ask.
// Everything the administration lists or sums comes from these columns, in one
// query: nothing here looks at a directory.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Cache states of a space's copy on the server, as stored. "" is a space that
// has not been looked at since the column was added: a full clone if it
// follows a remote.
const (
	CacheFull    = "full"
	CachePartial = "partial"
	CacheEvicted = "evicted"
	// CacheEvicting is written before the clone is moved away and replaced by
	// CacheEvicted after it; a crash in between is finished or undone at the
	// next start (spaces.Manager.recoverEvictions).
	CacheEvicting = "evicting"
	// CacheArchived: the clone and the index are both gone; only the space's row
	// and its small metadata stay (3.5, "Archive"). CacheArchiving is written
	// while the index of an evicted space is deleted, and finished at the next
	// start if a crash cut it short.
	CacheArchived  = "archived"
	CacheArchiving = "archiving"
)

// SpaceStorage is what the storage milestone records about one space.
type SpaceStorage struct {
	LastUsed   time.Time // zero: never recorded
	Cache      string
	Pinned     bool
	Exempt     bool
	IndexBytes int64
	// AssetsRepo: the space has an attachment repository.
	AssetsRepo bool
	// Kept: a tenant keeps the space from being archived.
	Kept bool
	// ArchivedAt is when it was archived (zero: it is not); RestoredAt when its
	// text last came back after an eviction or an archive (zero: never).
	ArchivedAt, RestoredAt time.Time
	// RestoreBytes is what the clone held when it left the server: what a restore fetches.
	RestoreBytes int64
	// SizeBytes is the stored size of the space, its clone (0 for one that is
	// gone) and DiskBytes: the attachments on the server's disk, which no eviction
	// or archive takes away.
	SizeBytes, DiskBytes int64
}

// GetSpaceStorage reads the storage columns of a space.
func GetSpaceStorage(ctx context.Context, q Q, id string) (SpaceStorage, error) {
	var s SpaceStorage
	var used, pinned, exempt, assets, kept, archivedAt, restoredAt int64
	err := q.QueryRow(ctx, `SELECT last_used, cache_state, pinned, exempt, index_bytes,
		(SELECT COUNT(*) FROM remotes ar WHERE ar.space_id = spaces.id AND ar.role = 'assets' AND ar.url <> ''),
		kept, archived_at, restored_at, restore_bytes, COALESCE(size_bytes, 0), disk_bytes FROM spaces WHERE id = ?`, id).
		Scan(&used, &s.Cache, &pinned, &exempt, &s.IndexBytes, &assets, &kept, &archivedAt, &restoredAt, &s.RestoreBytes, &s.SizeBytes, &s.DiskBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	if used > 0 {
		s.LastUsed = fromMS(used)
	}
	if archivedAt > 0 {
		s.ArchivedAt = fromMS(archivedAt)
	}
	if restoredAt > 0 {
		s.RestoredAt = fromMS(restoredAt)
	}
	s.Pinned, s.Exempt, s.AssetsRepo, s.Kept = pinned != 0, exempt != 0, assets != 0, kept != 0
	return s, err
}

// TouchSpaceUsed records that the space was used at this time (never moving it back).
func TouchSpaceUsed(ctx context.Context, q Q, id string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE spaces SET last_used = ? WHERE id = ? AND last_used < ?`, ms(at), id, ms(at))
	return err
}

// SetSpaceCache records the state of the space's copy ("" for unknown).
func SetSpaceCache(ctx context.Context, q Q, id, state string) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET cache_state = ? WHERE id = ?`, state, id)
		return err
	})
}

// SetSpaceCacheKept records the state of the space's copy unless the space is
// evicted, archived or being either: the record that a clone is partial or full, which
// is written after the space opens, never undoes an eviction marked
// meanwhile. It reports whether it wrote.
func SetSpaceCacheKept(ctx context.Context, q Q, id, state string) (wrote bool, err error) {
	err = withSpace(ctx, q, id, func(q Q) error {
		res, err := q.Exec(ctx, `UPDATE spaces SET cache_state = ? WHERE id = ? AND cache_state NOT IN (?, ?, ?, ?)`, state, id, CacheEvicted, CacheEvicting, CacheArchived, CacheArchiving)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		wrote = n > 0
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return false, nil // a space that is gone is not written
	}
	return wrote, err
}

// SetSpacePinned sets the pin of a space.
func SetSpacePinned(ctx context.Context, q Q, id string, v bool) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET pinned = ? WHERE id = ?`, b2i(v), id)
		return err
	})
}

// PinSpaceWithin pins a space if the disk of its tenant's pinned spaces, this
// one included, stays within limit (0 or less: none may be pinned). The check and
// the pin are one transaction, and the tenant's row is locked first (a write that
// changes nothing, which PostgreSQL treats as a lock), so that pins of two spaces
// of the tenant at once cannot both pass. It returns what the pins would take
// (used) and whether the space was pinned. The limit is read by the caller
// before: nothing here reads settings.
func PinSpaceWithin(ctx context.Context, q Q, id, tenant string, limit int64) (pinned bool, used int64, err error) {
	err = withSpace(ctx, q, id, func(q Q) error {
		if _, err := q.Exec(ctx, `UPDATE tenants SET updated = updated WHERE id = ?`, tenant); err != nil {
			return err
		}
		others, err := PinnedBytes(ctx, q, tenant, id)
		if err != nil {
			return err
		}
		size, err := SpaceDiskBytes(ctx, q, id)
		if err != nil {
			return err
		}
		if used = others + size; limit <= 0 || used > limit {
			return nil
		}
		_, err = q.Exec(ctx, `UPDATE spaces SET pinned = 1 WHERE id = ?`, id)
		pinned = err == nil
		return err
	})
	return pinned && err == nil, used, err
}

// SetSpaceExempt sets whether the requirement of a remote leaves the space out.
func SetSpaceExempt(ctx context.Context, q Q, id string, v bool) error {
	res, err := q.Exec(ctx, `UPDATE spaces SET exempt = ? WHERE id = ?`, b2i(v), id)
	return oneRow(res, err)
}

// StartAtFirstSignIn gives the personal space of an account that was never used
// its days from now on, when it was made at from or later: an account made ahead
// (by an administrator or a directory) has had none of them. An older space keeps
// its date, which says that it was there before the cut-off. It returns the
// space's id, "" when nothing changed.
func StartAtFirstSignIn(ctx context.Context, q Q, userID string, from, now time.Time) (string, error) {
	var id string
	err := q.QueryRow(ctx, `UPDATE spaces SET created = ? WHERE personal_of = ? AND created >= ? AND created < ?
			AND EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND u.last_active IS NULL AND u.welcome_given IS NULL)
			AND NOT EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = spaces.id AND r.url <> '') RETURNING id`,
		ms(now), userID, ms(from), ms(now), userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SetSpaceKept sets whether a tenant keeps the space from being archived.
func SetSpaceKept(ctx context.Context, q Q, id string, v bool) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET kept = ? WHERE id = ?`, b2i(v), id)
		return err
	})
}

// NoteCloneGone records that the clone of a space left the server (an eviction
// or an archive): its listing size becomes 0, and what it was is kept as what a
// restore will fetch (a space whose size was never measured keeps the earlier
// figure).
func NoteCloneGone(ctx context.Context, q Q, id string, at time.Time) error {
	return withSpace(ctx, q, id, func(q Q) error {
		if _, err := q.Exec(ctx, `UPDATE spaces SET restore_bytes = CASE WHEN COALESCE(size_bytes, 0) > disk_bytes THEN size_bytes - disk_bytes ELSE restore_bytes END, size_bytes = disk_bytes
			WHERE id = ? AND (size_bytes IS NULL OR size_bytes <> disk_bytes)`, id); err != nil {
			return err
		}
		return stampMeasured(ctx, q, id, at)
	})
}

// SetSpaceArchived is the end of an archive: the space is archived at this time
// and its index, which is gone, weighs nothing.
func SetSpaceArchived(ctx context.Context, q Q, id string, at time.Time) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET cache_state = ?, archived_at = ?, index_bytes = 0, size_bytes = disk_bytes WHERE id = ?`, CacheArchived, ms(at), id)
		return err
	})
}

// NoteRestored records that the text of a space came back at this time: the
// controller leaves it alone for protectHours, and it is no longer archived.
func NoteRestored(ctx context.Context, q Q, id string, at time.Time) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET restored_at = ?, archived_at = 0 WHERE id = ?`, ms(at), id)
		return err
	})
}

// SetSpaceIndexBytes stores a measurement of the space's index.
func SetSpaceIndexBytes(ctx context.Context, q Q, id string, n int64) error {
	return withSpace(ctx, q, id, func(q Q) error {
		_, err := q.Exec(ctx, `UPDATE spaces SET index_bytes = ? WHERE id = ?`, n, id)
		return err
	})
}

// SpacesInCacheState maps the id of each space in one of these cache states to
// its state (the evicted ones, and the ones whose eviction a crash cut short).
func SpacesInCacheState(ctx context.Context, q Q, states ...string) (map[string]string, error) {
	if len(states) == 0 {
		return map[string]string{}, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(states)), ",")
	args := make([]any, len(states))
	for i, s := range states {
		args[i] = s
	}
	rows, err := q.Query(ctx, `SELECT id, cache_state FROM spaces WHERE cache_state IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			return nil, err
		}
		out[id] = st
	}
	return out, rows.Err()
}

// CountDrafts is how many drafts the space has (written, not yet committed
// or discarded).
func CountDrafts(ctx context.Context, q Q, spaceID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM drafts WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}

// RemotePolicy is the part of the storage policy a query needs: whether spaces
// are asked for a repository of their own, which, and since when (Core's
// docs/api.md, "Requiring a remote").
type RemotePolicy struct {
	// Require is what counts, "any" or the id of a provider; "" while nothing is
	// asked (the levels off and suggest).
	Require string
	All     bool // the level all: every space is asked
	// From is the cut-off of the level new: the spaces made since then are asked,
	// and those that lost their own repository since then.
	From time.Time
	// Since is the start of the days of a space that was there before it.
	Since time.Time
	Grace time.Duration
	Now   time.Time
}

// Active reports whether anything is required.
func (p RemotePolicy) Active() bool { return p.Require != "" }

// Meets reports whether a space is in a repository of its own that counts: its
// storage mode, and the credential type and provider of the remote it can use
// ("" for none).
func (p RemotePolicy) Meets(mode, cred, provider string) bool {
	return OwnMode(mode) && Accepts(p.Require, cred, provider)
}

// OwnMode reports whether a storage mode is a repository of the space's own: the
// person's or the organization's, not the server's disk or the site's organization.
func OwnMode(mode string) bool { return mode == ModeOwn || mode == ModeTenant }

// Accepts reports whether require takes a remote with a credential of the type
// cred ("" for no remote) through the provider: "any" takes any remote, a
// provider's id a connection through that provider.
func Accepts(require, cred, provider string) bool {
	switch require {
	case "":
		return true
	case "any":
		return cred != ""
	}
	return cred == "connection" && provider == require
}

// LastDay is the end of the days of a space that is asked for a repository and
// has none that counts; ok is false for any other space. lastDaySQL and askedSQL
// say the same for a query.
func (p RemotePolicy) LastDay(f PolicyFacts) (last time.Time, ok bool) {
	if p.Meets(f.Mode, f.CredType, f.Provider) {
		return time.Time{}, false
	}
	return p.dayOf(f)
}

// Asks reports whether a space is asked for a repository of its own, whether or
// not it has one that counts.
func (p RemotePolicy) Asks(f PolicyFacts) bool {
	_, ok := p.dayOf(f)
	return ok
}

func (p RemotePolicy) dayOf(f PolicyFacts) (last time.Time, ok bool) {
	if !p.Active() || f.Exempt || f.OwnerExempt {
		return time.Time{}, false
	}
	lost := f.RemoteLost
	if !OwnMode(f.Mode) {
		lost = time.Time{}
	}
	if !p.All && f.Created.Before(p.From) && (lost.IsZero() || lost.Before(p.From)) {
		return time.Time{}, false
	}
	base := f.Created
	for _, t := range []time.Time{p.Since, lost} {
		if t.After(base) {
			base = t
		}
	}
	return base.Add(p.Grace), true
}

// ownModeSQL is OwnMode for a space s, and lostSQL when such a space lost its
// repository (0: it did not).
const (
	ownModeSQL = `s.storage_mode IN ('` + ModeOwn + `', '` + ModeTenant + `')`
	lostSQL    = `(CASE WHEN ` + ownModeSQL + ` THEN s.remote_lost_at ELSE 0 END)`
	// exemptSQL: the space is left out, by itself or for one of its owners.
	exemptSQL = `(s.exempt <> 0 OR EXISTS (SELECT 1 FROM space_members om JOIN users ou ON ou.id = om.user_id WHERE om.space_id = s.id AND om.role = 'owner' AND ou.remote_exempt <> 0))`
)

// lastDaySQL is the last day of a space s as SQL, with the arguments of its
// placeholders: the latest of its creation, since and the loss of its repository,
// plus the days; NULL for a space the level does not ask. Whether it lacks what is
// asked and is not exempt is askedSQL's.
func lastDaySQL(p RemotePolicy) (string, []any) {
	since, from := ms(p.Since), ms(p.From)
	base := `(CASE WHEN s.created >= CAST(? AS BIGINT) THEN s.created ELSE CAST(? AS BIGINT) END)`
	args := []any{since, since}
	latest := `(CASE WHEN ` + lostSQL + ` > ` + base + ` THEN ` + lostSQL + ` ELSE ` + base + ` END + CAST(? AS BIGINT))`
	args = append(append(append([]any{}, args...), args...), p.Grace.Milliseconds())
	if p.All {
		return latest, args
	}
	return `(CASE WHEN s.created >= CAST(? AS BIGINT) OR (` + lostSQL + ` <> 0 AND ` + lostSQL + ` >= CAST(? AS BIGINT)) THEN ` + latest + ` END)`,
		append([]any{from, from}, args...)
}

// meetsSQL is Meets for a space s: it is in a repository of its own that counts
// and that it can use (one whose access was lost is none).
func meetsSQL(p RemotePolicy) (string, []any) {
	via, args := `s.remote_via <> ''`, []any(nil)
	if p.Require != "any" {
		via, args = `s.remote_via = ?`, []any{p.Require}
	}
	return `(` + ownModeSQL + ` AND ` + via + ` AND NOT (s.remote_via <> 'git' AND EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '' AND NOT ` + usableRemote + `)))`, args
}

// askedSQL is the SQL that a space s lacks what is asked and is not exempt.
func askedSQL(p RemotePolicy) (string, []any) {
	meets, args := meetsSQL(p)
	return `NOT ` + meets + ` AND NOT ` + exemptSQL, args
}

// PolicyCounts counts the spaces the policy asks something of now: in their
// days, past their last one, and those it would ask were they not exempt.
func PolicyCounts(ctx context.Context, q Q, p RemotePolicy) (inGrace, overdue, exempt int, err error) {
	if !p.Active() {
		return 0, 0, 0, nil
	}
	meets, margs := meetsSQL(p)
	last, largs := lastDaySQL(p)
	err = q.QueryRow(ctx, `SELECT
		COALESCE(SUM(CASE WHEN x.free = 0 AND x.last >= CAST(? AS BIGINT) THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN x.free = 0 AND x.last < CAST(? AS BIGINT) THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(x.free), 0)
		FROM (SELECT `+last+` AS last, (CASE WHEN `+exemptSQL+` THEN 1 ELSE 0 END) AS free FROM spaces s WHERE NOT `+meets+`) x
		WHERE x.last IS NOT NULL`, concat(ms(p.Now), ms(p.Now), largs, margs)...).Scan(&inGrace, &overdue, &exempt)
	return
}

// PolicyPreview is what the spaces would be under a policy: each is in one of
// Own, Exempt, Due and Stay (Core's docs/api.md, "Before saving").
type PolicyPreview struct {
	Stay, Own, Due, Exempt int
	// Released are those of Stay that have a last day now.
	Released int
	// People and Organizations are whom the spaces of Due belong to.
	People, Organizations int
	Last                  time.Time // the latest last day of Due
}

// PreviewPolicy counts the spaces under next, a policy that is not in force, and
// compares it with now, the one that is. site is the organization whose shared
// spaces belong to their owners. what counts as an own repository is next.Require
// also when next asks nothing, which its caller says with asks.
func PreviewPolicy(ctx context.Context, q Q, now, next RemotePolicy, asks bool, home string) (PolicyPreview, error) {
	var v PolicyPreview
	meets, margs := meetsSQL(next)
	last, largs := `CAST(NULL AS BIGINT)`, []any(nil)
	if asks {
		last, largs = lastDaySQL(next)
	}
	had, hargs := `0`, []any(nil)
	if now.Active() {
		asked, aargs := askedSQL(now)
		l, lar := lastDaySQL(now)
		had, hargs = `(CASE WHEN `+asked+` AND `+l+` IS NOT NULL THEN 1 ELSE 0 END)`, concat(aargs, lar)
	}
	rows := `(SELECT s.id, s.tenant_id, (CASE WHEN s.personal_of IS NOT NULL OR s.tenant_id = ? THEN 1 ELSE 0 END) AS peoples,
		(CASE WHEN ` + meets + ` THEN 1 ELSE 0 END) AS own, (CASE WHEN ` + exemptSQL + ` THEN 1 ELSE 0 END) AS free, ` + last + ` AS last, ` + had + ` AS had FROM spaces s)`
	args := concat(home, margs, largs, hargs)
	const due = `x.own = 0 AND x.free = 0 AND x.last IS NOT NULL`
	var latest int64
	err := q.QueryRow(ctx, `SELECT
		COALESCE(SUM(x.own), 0),
		COALESCE(SUM(CASE WHEN x.own = 0 AND x.last IS NOT NULL THEN x.free ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN `+due+` THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN x.own = 0 AND x.last IS NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN x.own = 0 AND x.last IS NULL THEN x.had ELSE 0 END), 0),
		COUNT(DISTINCT CASE WHEN `+due+` AND x.peoples = 0 THEN x.tenant_id END),
		COALESCE(MAX(CASE WHEN `+due+` THEN x.last END), 0)
		FROM `+rows+` x`, args...).Scan(&v.Own, &v.Exempt, &v.Due, &v.Stay, &v.Released, &v.Organizations, &latest)
	if err != nil {
		return v, err
	}
	if latest != 0 {
		v.Last = fromMS(latest)
	}
	err = q.QueryRow(ctx, `SELECT COUNT(DISTINCT m.user_id) FROM `+rows+` x JOIN space_members m ON m.space_id = x.id AND m.role = 'owner'
		WHERE `+due+` AND x.peoples <> 0`, args...).Scan(&v.People)
	return v, err
}

func concat(parts ...any) []any {
	var out []any
	for _, p := range parts {
		if l, ok := p.([]any); ok {
			out = append(out, l...)
		} else {
			out = append(out, p)
		}
	}
	return out
}

// StorageSums is what the status of the server adds up, in one query.
type StorageSums struct {
	Local, Full, Partial, Evicted, Archived int
	CloneBytes, IndexBytes                  int64
}

// SumStorage counts the spaces by what their copy is and adds up the stored
// measurements.
func SumStorage(ctx context.Context, q Q) (StorageSums, error) {
	var s StorageSums
	err := q.QueryRow(ctx, `SELECT
		COALESCE(SUM(CASE WHEN NOT EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN s.cache_state = 'evicted' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN s.cache_state = 'partial' AND EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN s.cache_state NOT IN ('evicted', 'partial', 'archived', 'archiving') AND EXISTS (SELECT 1 FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN s.cache_state IN ('evicted', 'archived', 'archiving') OR s.size_bytes IS NULL THEN 0 ELSE s.size_bytes - s.disk_bytes END), 0),
		COALESCE(SUM(s.index_bytes), 0),
		COALESCE(SUM(CASE WHEN s.cache_state IN ('archived', 'archiving') THEN 1 ELSE 0 END), 0)
		FROM spaces s`).Scan(&s.Local, &s.Evicted, &s.Partial, &s.Full, &s.CloneBytes, &s.IndexBytes, &s.Archived)
	return s, err
}

// PolicyFacts is what the requirement of a remote looks at in one space.
type PolicyFacts struct {
	Created     time.Time
	RemoteLost  time.Time // when its GitHub remote was lost; zero if not
	TenantID    string
	Personal    bool
	Mode        string // where it is stored (ModeServer and the others)
	Exempt      bool   // the space is exempt
	OwnerExempt bool   // an owner is exempt
	CredType    string // of the remote it follows; "" when it follows none
	Provider    string // the provider that remote goes through ("git" or a provider id)
}

// GetPolicyFacts reads them: one query on the space's primary key.
func GetPolicyFacts(ctx context.Context, q Q, id string) (PolicyFacts, error) {
	var f PolicyFacts
	var created, exempt, ownerExempt, lost int64
	var personal sql.NullString
	err := q.QueryRow(ctx, `SELECT s.created, s.remote_lost_at, s.personal_of, s.exempt, s.tenant_id, s.storage_mode,
		(SELECT COUNT(*) FROM space_members om JOIN users ou ON ou.id = om.user_id WHERE om.space_id = s.id AND om.role = 'owner' AND ou.remote_exempt <> 0),
		COALESCE((SELECT r.cred_type FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '' AND `+usableRemote+`), ''),
		COALESCE((SELECT r.provider FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '' AND `+usableRemote+`), '')
		FROM spaces s WHERE s.id = ?`, id).Scan(&created, &lost, &personal, &exempt, &f.TenantID, &f.Mode, &ownerExempt, &f.CredType, &f.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	f.Created, f.Personal, f.Exempt, f.OwnerExempt = fromMS(created), personal.Valid, exempt != 0, ownerExempt != 0
	if lost > 0 {
		f.RemoteLost = fromMS(lost)
	}
	return f, err
}

// SpaceTenants is the tenant of each of the spaces by id (a space that is gone is
// not in the answer). It is for a cache's own list of spaces, which names them
// by id, so it takes no scope.
func SpaceTenants(ctx context.Context, q Q, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), 500)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		rows, err := q.Query(ctx, `SELECT id, tenant_id FROM spaces WHERE id IN (?`+strings.Repeat(",?", n-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, tenant string
			if err := rows.Scan(&id, &tenant); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = tenant
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// PinnedSpaceIDs lists the spaces an administrator keeps on the server.
func PinnedSpaceIDs(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT id FROM spaces WHERE pinned <> 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// TopBytes is a tenant or a space and the bytes it holds on the server.
type TopBytes struct {
	ID, Name string
	Bytes    int64
}

// TopSpacesByBytes lists the spaces that hold the most (the stored size of the
// clone and of the index), one query.
func TopSpacesByBytes(ctx context.Context, q Q, limit int) ([]TopBytes, error) {
	return topBytes(ctx, q, `SELECT s.id, s.name, COALESCE(s.size_bytes, 0) + s.index_bytes AS b FROM spaces s ORDER BY b DESC, s.id LIMIT ?`, limit)
}

// TopTenantsByBytes lists the tenants whose spaces hold the most, one query.
func TopTenantsByBytes(ctx context.Context, q Q, limit int) ([]TopBytes, error) {
	return topBytes(ctx, q, `SELECT t.id, t.name, SUM(COALESCE(s.size_bytes, 0) + s.index_bytes) AS b
		FROM spaces s JOIN tenants t ON t.id = s.tenant_id GROUP BY t.id, t.name ORDER BY b DESC, t.id LIMIT ?`, limit)
}

func topBytes(ctx context.Context, q Q, query string, limit int) ([]TopBytes, error) {
	rows, err := q.Query(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TopBytes
	for rows.Next() {
		var t TopBytes
		if err := rows.Scan(&t.ID, &t.Name, &t.Bytes); err != nil {
			return nil, err
		}
		if t.Bytes > 0 {
			out = append(out, t)
		}
	}
	return out, rows.Err()
}
