package store

import (
	"context"
	"time"
)

// A link made by an organization's own single sign-on by its domain rule (3.7:
// the identity's address is verified, on the organization's verified domain,
// and a verified address of an existing personal account) is scoped: signing in
// through it gives a session for that organization only. The person makes it
// theirs by linking the identity themself, signed in as the account.

// MarkLinkScoped marks a link just inserted as made by the organization's rule.
func MarkLinkScoped(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `UPDATE linked_accounts SET scoped = 1, signin_since = 0 WHERE id = ?`, id)
	return err
}

// LinkScoped says whether a link was made by an organization's rule and not yet
// taken over by the person.
func LinkScoped(ctx context.Context, q Q, id string) (bool, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT scoped FROM linked_accounts WHERE id = ?`, id).Scan(&n)
	return n != 0, mapNoRows(err)
}

// ClearLinkScoped makes a scoped link the person's own from now on: they proved the
// account is theirs by linking the same identity while signed in to it.
func ClearLinkScoped(ctx context.Context, q Q, id, userID string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE linked_accounts SET scoped = 0, signin_since = ? WHERE id = ? AND user_id = ?`, ms(now), id, userID)
	return err
}
