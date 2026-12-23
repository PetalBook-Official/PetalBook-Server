package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Requests to join made by an account that exists (3.7): the same rows as a
// sign-up's request (join_requests), with user_id set and no password.

// DeclinedTenants are the organisations a person left or was taken out of, where
// a domain's automatic join does not put them back (join_declined): a read by
// the primary key's prefix.
func DeclinedTenants(ctx context.Context, q Q, userID string) (map[string]bool, error) {
	ids, err := strCol(ctx, q, `SELECT tenant_id FROM join_declined WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// PendingJoinOf is the person's pending request to join a tenant that has not
// expired, or ErrNotFound: one read of the index on (tenant, person).
func PendingJoinOf(ctx context.Context, q Q, tenantID, userID string, now time.Time) (JoinRequest, error) {
	r, err := scanJoin(q.QueryRow(ctx, `SELECT `+joinSelect+` FROM join_requests WHERE tenant_id = ? AND user_id = ? AND state = 'pending' AND expires > ?`,
		tenantID, userID, ms(now)))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// WithdrawAccountJoin withdraws a person's own pending request; false when it is
// not theirs or not pending.
func WithdrawAccountJoin(ctx context.Context, q Q, userID, id string, now time.Time) (JoinRequest, bool, error) {
	r, err := scanJoin(q.QueryRow(ctx, `SELECT `+joinSelect+` FROM join_requests WHERE id = ? AND user_id = ? AND user_id <> ''`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, ErrNotFound
	} else if err != nil {
		return r, false, err
	}
	res, err := q.Exec(ctx, `UPDATE join_requests SET state = 'withdrawn', decided_at = ?
		WHERE id = ? AND user_id = ? AND state = 'pending' AND expires > ?`, ms(now), id, userID, ms(now))
	if err != nil {
		return r, false, err
	}
	n, err := res.RowsAffected()
	return r, n > 0, err
}

// JoinAskedBy reports whether an account has any request to join the tenant on
// record, whatever became of it (join_requests_user).
func JoinAskedBy(ctx context.Context, q Q, tenantID, userID string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM join_requests WHERE user_id = ? AND tenant_id = ? LIMIT 1`, userID, tenantID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
