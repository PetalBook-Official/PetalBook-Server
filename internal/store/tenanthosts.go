package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The hosts an organisation is served at besides its slug host (5.14; table
// tenant_hosts). The rules of claiming and verifying are internal/tenanthosts';
// this is their rows.

// ErrHostClaimed: another tenant holds the host verified.
var ErrHostClaimed = errors.New("another tenant holds the host verified")

// HostRow is one tenant's claim of a host. A zero time is 0 in the row.
type HostRow struct {
	TenantID     string
	Host         string
	CodeHash     string
	CodeExpires  time.Time
	VerifiedAt   time.Time
	CheckedAt    time.Time
	MissingSince time.Time
	// LastCheck is the latest check as JSON ("" before the first).
	LastCheck   string
	NextCheckAt time.Time
	CreatedBy   string
	Created     time.Time
	Updated     time.Time
}

// Verified says whether the claim holds the host.
func (r HostRow) Verified() bool { return !r.VerifiedAt.IsZero() }

const hostCols = `tenant_id, host, code_hash, code_expires, verified_at, checked_at, missing_since, last_check, next_check_at, created_by, created, updated`

func scanHost(sc interface{ Scan(...any) error }) (HostRow, error) {
	var r HostRow
	var ce, va, ca, mi, nx, cr, up int64
	err := sc.Scan(&r.TenantID, &r.Host, &r.CodeHash, &ce, &va, &ca, &mi, &r.LastCheck, &nx, &r.CreatedBy, &cr, &up)
	r.CodeExpires, r.VerifiedAt, r.CheckedAt, r.MissingSince, r.NextCheckAt = optFromMS(ce), optFromMS(va), optFromMS(ca), optFromMS(mi), optFromMS(nx)
	r.Created, r.Updated = fromMS(cr), fromMS(up)
	return r, err
}

func queryHosts(ctx context.Context, q Q, query string, args ...any) ([]HostRow, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HostRow{}
	for rows.Next() {
		r, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InsertHost stores a new claim. A claim of the host the tenant has already is ErrExists.
func InsertHost(ctx context.Context, q Q, r HostRow) error {
	_, err := q.Exec(ctx, `INSERT INTO tenant_hosts(`+hostCols+`) VALUES (?, ?, ?, ?, 0, 0, 0, '', 0, ?, ?, ?)`,
		r.TenantID, r.Host, r.CodeHash, optMS(r.CodeExpires), r.CreatedBy, ms(r.Created), ms(r.Updated))
	if IsUnique(err) {
		return ErrExists
	}
	return err
}

// GetHost returns a tenant's claim, or ErrNotFound.
func GetHost(ctx context.Context, q Q, tenantID, host string) (HostRow, error) {
	r, err := scanHost(q.QueryRow(ctx, `SELECT `+hostCols+` FROM tenant_hosts WHERE tenant_id = ? AND host = ?`, tenantID, host))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// TenantHosts lists a tenant's claims by host.
func TenantHosts(ctx context.Context, q Q, tenantID string) ([]HostRow, error) {
	return queryHosts(ctx, q, `SELECT `+hostCols+` FROM tenant_hosts WHERE tenant_id = ? ORDER BY tenant_id, host`, tenantID)
}

// CountTenantHosts counts a tenant's claims.
func CountTenantHosts(ctx context.Context, q Q, tenantID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_hosts WHERE tenant_id = ?`, tenantID).Scan(&n)
	return n, err
}

// VerifiedHosts is every verified claim, oldest first: the in-memory map is made of it.
func VerifiedHosts(ctx context.Context, q Q) ([]HostRow, error) {
	return queryHosts(ctx, q, `SELECT `+hostCols+` FROM tenant_hosts WHERE verified_at > 0 ORDER BY verified_at, host`)
}

// VerifiedHostHolder is the claim that holds the host verified, or ErrNotFound
// (one lookup by tenant_hosts_verified).
func VerifiedHostHolder(ctx context.Context, q Q, host string) (HostRow, error) {
	r, err := scanHost(q.QueryRow(ctx, `SELECT `+hostCols+` FROM tenant_hosts WHERE host = ? AND verified_at > 0`, host))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// RecordHostCheck stores a check by hand: what it saw, and, when it found the
// record of a verified claim, that it is not missing.
func RecordHostCheck(ctx context.Context, q Q, tenantID, host, lastCheck string, at time.Time, found bool) error {
	_, err := q.Exec(ctx, `UPDATE tenant_hosts SET last_check = ?, checked_at = ?, updated = ?,
		missing_since = CASE WHEN ? = 1 THEN 0 ELSE missing_since END WHERE tenant_id = ? AND host = ?`,
		lastCheck, ms(at), ms(at), b2i(found), tenantID, host)
	return err
}

// SetHostCode gives a claim that is not verified a new code; false when there
// is no such claim, or it is verified.
func SetHostCode(ctx context.Context, q Q, tenantID, host, hash string, expires, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE tenant_hosts SET code_hash = ?, code_expires = ?, updated = ? WHERE tenant_id = ? AND host = ? AND verified_at = 0`,
		hash, ms(expires), ms(now), tenantID, host)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// VerifyHost marks a claim verified, if its code is still valid and no other
// tenant holds the host verified: one statement, and the unique index settles
// two tenants that race. ErrHostClaimed when another holds it; false when the
// claim is gone, verified already, or its code expired.
func VerifyHost(ctx context.Context, q Q, tenantID, host, lastCheck string, now, next time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE tenant_hosts SET verified_at = ?, missing_since = 0, checked_at = ?, last_check = ?, next_check_at = ?, updated = ?
		WHERE tenant_id = ? AND host = ? AND verified_at = 0 AND code_expires > ?
		AND NOT EXISTS (SELECT 1 FROM tenant_hosts o WHERE o.host = ? AND o.verified_at > 0)`,
		ms(now), ms(now), lastCheck, ms(next), ms(now), tenantID, host, ms(now), host)
	if IsUnique(err) {
		return false, ErrHostClaimed
	}
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	if h, err := VerifiedHostHolder(ctx, q, host); err == nil && h.TenantID != tenantID {
		return false, ErrHostClaimed
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	return false, nil
}

// DueHosts are the verified claims whose recheck is due at now, soonest first.
func DueHosts(ctx context.Context, q Q, now time.Time, limit int) ([]HostRow, error) {
	return queryHosts(ctx, q, `SELECT `+hostCols+` FROM tenant_hosts WHERE verified_at > 0 AND next_check_at <= ?
		ORDER BY next_check_at, tenant_id, host LIMIT ?`, ms(now), limit)
}

// NextHostCheck is when the soonest recheck is due; false when no claim is verified.
func NextHostCheck(ctx context.Context, q Q) (time.Time, bool, error) {
	var next sql.NullInt64
	err := q.QueryRow(ctx, `SELECT MIN(next_check_at) FROM tenant_hosts WHERE verified_at > 0`).Scan(&next)
	if err != nil || !next.Valid {
		return time.Time{}, false, err
	}
	return fromMS(next.Int64), true, nil
}

// RecheckHost stores what a recheck found, if the claim is still the one it
// read (verified at the same time); it reports whether it wrote.
func RecheckHost(ctx context.Context, q Q, r HostRow, lastCheck string, at, missingSince, next time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE tenant_hosts SET last_check = ?, checked_at = ?, missing_since = ?, next_check_at = ?, updated = ?
		WHERE tenant_id = ? AND host = ? AND verified_at = ?`,
		lastCheck, ms(at), optMS(missingSince), ms(next), ms(at), r.TenantID, r.Host, ms(r.VerifiedAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// PostponeHostCheck moves a verified claim's recheck to next.
func PostponeHostCheck(ctx context.Context, q Q, r HostRow, next time.Time) error {
	_, err := q.Exec(ctx, `UPDATE tenant_hosts SET next_check_at = ? WHERE tenant_id = ? AND host = ? AND verified_at = ?`,
		ms(next), r.TenantID, r.Host, ms(r.VerifiedAt))
	return err
}

// DeleteHost removes a tenant's claim if it is still the one read (verified at
// the same time: a claim verified since is left alone when verifiedAt is not
// zero); false when it had none.
func DeleteHost(ctx context.Context, q Q, tenantID, host string) (bool, error) {
	res, err := q.Exec(ctx, `DELETE FROM tenant_hosts WHERE tenant_id = ? AND host = ?`, tenantID, host)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteHostIf removes a verified claim that a recheck found gone for good, if
// it is still the one read.
func DeleteHostIf(ctx context.Context, q Q, r HostRow) (bool, error) {
	res, err := q.Exec(ctx, `DELETE FROM tenant_hosts WHERE tenant_id = ? AND host = ? AND verified_at = ?`, r.TenantID, r.Host, ms(r.VerifiedAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- the tickets that carry a session to another host (5.14) ---

// ErrHandoffGone: no such ticket, used, expired, or for another host.
var ErrHandoffGone = errors.New("the ticket is not good")

// InsertHandoff stores a ticket (id is its hash) for a session and a host, and
// sweeps the ones that have expired (indexed by expires).
func InsertHandoff(ctx context.Context, q Q, id, sessionID, host string, now, expires time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM session_handoffs WHERE expires <= ?`, ms(now)); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO session_handoffs(id, session_id, host, expires) VALUES (?, ?, ?, ?)`, id, sessionID, host, ms(expires))
	return err
}

// TakeHandoff uses a ticket once: it returns the session it is bound to and
// removes it, if it is for host and has not expired. The delete is the one
// that decides: of two requests that race, one gets the ticket.
func TakeHandoff(ctx context.Context, q Q, id, host string, now time.Time) (sessionID string, err error) {
	var exp int64
	var h string
	err = q.QueryRow(ctx, `SELECT session_id, host, expires FROM session_handoffs WHERE id = ?`, id).Scan(&sessionID, &h, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrHandoffGone
	}
	if err != nil {
		return "", err
	}
	// Whoever asks, a ticket is used up by the asking: a wrong host or a late
	// one does not leave it to be tried again.
	res, err := q.Exec(ctx, `DELETE FROM session_handoffs WHERE id = ?`, id)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 0 || h != host || exp <= ms(now) {
		return "", ErrHandoffGone
	}
	return sessionID, nil
}

// PeekHandoff is the session a ticket is bound to, without using the ticket up:
// the confirmation page asks whom it would sign in. ErrHandoffGone when there is
// no such ticket, it is for another host, or it has expired.
func PeekHandoff(ctx context.Context, q Q, id, host string, now time.Time) (string, error) {
	var sid, h string
	var exp int64
	err := q.QueryRow(ctx, `SELECT session_id, host, expires FROM session_handoffs WHERE id = ?`, id).Scan(&sid, &h, &exp)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (h != host || exp <= ms(now))) {
		return "", ErrHandoffGone
	}
	return sid, err
}
