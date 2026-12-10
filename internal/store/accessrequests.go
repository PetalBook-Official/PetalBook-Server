package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Access requests (5.14, part 4; table access_requests): a view as a person or an
// administrator's export of a person's data that waits for a second
// administrator, for the person, or for the requester to go on. The rules are
// internal/api's (viewrequests.go); this is the table.

// The kinds of an access request.
const (
	AccessViewAs = "view_as"
	AccessExport = "export"
)

// The states of an access request (see the table's comment).
const (
	AccessApproval = "approval"
	AccessConsent  = "consent"
	AccessReady    = "ready"
	AccessStarted  = "started"
	AccessDenied   = "denied"
	AccessDeclined = "declined"
	AccessExpired  = "expired"
)

// AccessRequest is one row.
type AccessRequest struct {
	ID, Tenant, Kind   string
	Requester, Subject string
	Key, Reason        string
	Session, Scope     string
	Capacity           string
	SiteWide           bool
	Notify             string
	State              string
	Approver           string
	Consent            string
	Created, Expires   time.Time
	Decided, Started   time.Time
	// Body is what an export would export, as JSON (the approver is shown it).
	Body string
}

const accessCols = `id, tenant_id, kind, requester, subject, key, reason, session_id, scope, capacity, scope_wide, notify, state, approver, consent, created, expires, decided, started, body`

func scanAccess(sc interface{ Scan(...any) error }) (AccessRequest, error) {
	var r AccessRequest
	var wide, created, expires int64
	var decided, started sql.NullInt64
	err := sc.Scan(&r.ID, &r.Tenant, &r.Kind, &r.Requester, &r.Subject, &r.Key, &r.Reason, &r.Session, &r.Scope, &r.Capacity, &wide, &r.Notify, &r.State,
		&r.Approver, &r.Consent, &created, &expires, &decided, &started, &r.Body)
	if err != nil {
		return r, err
	}
	r.SiteWide = wide != 0
	r.Created, r.Expires = fromMS(created), fromMS(expires)
	if decided.Valid {
		r.Decided = fromMS(decided.Int64)
	}
	if started.Valid {
		r.Started = fromMS(started.Int64)
	}
	return r, nil
}

// InsertAccessRequest stores a new request.
func InsertAccessRequest(ctx context.Context, q Q, r AccessRequest) error {
	_, err := q.Exec(ctx, `INSERT INTO access_requests(`+accessCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?)`,
		r.ID, r.Tenant, r.Kind, r.Requester, r.Subject, r.Key, r.Reason, r.Session, r.Scope, r.Capacity, b2i(r.SiteWide), r.Notify, r.State,
		r.Approver, r.Consent, ms(r.Created), ms(r.Expires), r.Body)
	return err
}

// GetAccessRequest reads one request by id.
func GetAccessRequest(ctx context.Context, q Q, id string) (AccessRequest, error) {
	r, err := scanAccess(q.QueryRow(ctx, `SELECT `+accessCols+` FROM access_requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// FindAccessRequest is the newest request of the requester for the kind and key
// that is not over (approval, consent or ready), whatever its deadline: the
// caller says what a deadline that has passed means. ErrNotFound when none is.
func FindAccessRequest(ctx context.Context, q Q, requester, kind, key string) (AccessRequest, error) {
	r, err := scanAccess(q.QueryRow(ctx, `SELECT `+accessCols+` FROM access_requests WHERE requester = ? AND kind = ? AND key = ?
		AND state IN ('approval', 'consent', 'ready') ORDER BY created DESC LIMIT 1`, requester, kind, key))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// LastAccessRequest is the newest request of the requester for the kind and key
// in any state (what a poll shows).
func LastAccessRequest(ctx context.Context, q Q, requester, kind, key string) (AccessRequest, error) {
	r, err := scanAccess(q.QueryRow(ctx, `SELECT `+accessCols+` FROM access_requests WHERE requester = ? AND kind = ? AND key = ?
		ORDER BY created DESC LIMIT 1`, requester, kind, key))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// AccessChange is what MoveAccessRequest sets besides the state.
type AccessChange struct {
	Approver, Consent string
	Expires           time.Time // zero: unchanged
	Decided, Started  time.Time // zero: unchanged
}

// MoveAccessRequest changes the state of a request from one of the states in
// from, and only then (a compare and set): false when it was not in one, or when
// notAfter is not zero and the request's deadline is at or before it. The
// deadline check and the change are one statement, so two answers never both win.
func MoveAccessRequest(ctx context.Context, q Q, id string, from []string, to string, notAfter time.Time, ch AccessChange) (bool, error) {
	set := []string{"state = ?"}
	args := []any{to}
	if ch.Approver != "" {
		set, args = append(set, "approver = ?"), append(args, ch.Approver)
	}
	if ch.Consent != "" {
		set, args = append(set, "consent = ?"), append(args, ch.Consent)
	}
	if !ch.Expires.IsZero() {
		set, args = append(set, "expires = ?"), append(args, ms(ch.Expires))
	}
	if !ch.Decided.IsZero() {
		set, args = append(set, "decided = ?"), append(args, ms(ch.Decided))
	}
	if !ch.Started.IsZero() {
		set, args = append(set, "started = ?"), append(args, ms(ch.Started))
	}
	args = append(args, id)
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(from)), ", ")
	for _, f := range from {
		args = append(args, f)
	}
	cond := ""
	if !notAfter.IsZero() {
		cond = ` AND expires > ?`
		args = append(args, ms(notAfter))
	}
	res, err := q.Exec(ctx, `UPDATE access_requests SET `+strings.Join(set, ", ")+` WHERE id = ? AND state IN (`+marks+`)`+cond, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ListApprovalsWaiting is the requests that wait for an administrator at now,
// oldest first, except those of by (a person never decides their own), at most
// limit. Who may decide each is the caller's to say.
func ListApprovalsWaiting(ctx context.Context, q Q, now time.Time, by string, limit int) ([]AccessRequest, error) {
	return listAccess(ctx, q, `SELECT `+accessCols+` FROM access_requests WHERE state = 'approval' AND expires > ? AND requester <> ? ORDER BY created, id LIMIT ?`, ms(now), by, limit)
}

// ListConsentWaiting is the views that wait for subject's answer at now, oldest first.
func ListConsentWaiting(ctx context.Context, q Q, subject string, now time.Time) ([]AccessRequest, error) {
	return listAccess(ctx, q, `SELECT `+accessCols+` FROM access_requests WHERE subject = ? AND state = 'consent' AND expires > ? ORDER BY created, id LIMIT 100`, subject, ms(now))
}

func listAccess(ctx context.Context, q Q, query string, args ...any) ([]AccessRequest, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccessRequest
	for rows.Next() {
		r, err := scanAccess(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PruneAccessRequests deletes the requests made before t: what a week old no longer
// matters to anyone (the audit log keeps what happened).
func PruneAccessRequests(ctx context.Context, q Q, t time.Time) error {
	_, err := q.Exec(ctx, `DELETE FROM access_requests WHERE created < ?`, ms(t))
	return err
}
