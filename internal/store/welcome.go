package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The welcome pages' record of a person (Core's docs/api.md, "Welcome pages"):
// the organisation the account was made in, whether it has been dealt with, and
// how many copies gave up. The columns are on users; nothing else reads them.

// WelcomeMaxTries is how many jobs that gave up an account may have before no
// sign-in queues another.
const WelcomeMaxTries = 3

// Welcome is what a person's row says about their welcome pages.
type Welcome struct {
	// Tenant is the organisation the account was made in, "" for the personal home.
	Tenant string
	// Given is when the account was dealt with: the copy committed, or nothing to
	// give. The zero time: not yet.
	Given time.Time
	// Tries is the number of jobs that gave up.
	Tries int
	// Live: the account exists, is not disabled and is not in the recycle bin.
	Live bool
}

// GetWelcome reads a person's welcome row: one primary-key lookup. ErrNotFound
// when there is no such account.
func GetWelcome(ctx context.Context, q Q, userID string) (Welcome, error) {
	var w Welcome
	var given sql.NullInt64
	var disabled int64
	var deleted sql.NullInt64
	err := q.QueryRow(ctx, `SELECT welcome_tenant, welcome_given, welcome_tries, disabled, deleted_at FROM users WHERE id = ?`, userID).
		Scan(&w.Tenant, &given, &w.Tries, &disabled, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return Welcome{}, ErrNotFound
	}
	if err != nil {
		return Welcome{}, err
	}
	if given.Valid {
		w.Given = fromMS(given.Int64)
	}
	w.Live = disabled == 0 && !deleted.Valid
	return w, nil
}

// SetWelcomeTenant records the organisation an account was made in, in the
// transaction that makes it.
func SetWelcomeTenant(ctx context.Context, q Q, userID, tenant string) error {
	res, err := q.Exec(ctx, `UPDATE users SET welcome_tenant = ? WHERE id = ?`, tenant, userID)
	return oneRow(res, err)
}

// MarkWelcomeGiven sets welcome_given, once: it reports whether this call set
// it (false when it was set already, so a second run changes nothing).
func MarkWelcomeGiven(ctx context.Context, q Q, userID string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE users SET welcome_given = ? WHERE id = ? AND welcome_given IS NULL`, ms(now), userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// WelcomeGaveUp adds one to the jobs of the account that gave up, while the
// account has not been dealt with.
func WelcomeGaveUp(ctx context.Context, q Q, userID string) error {
	_, err := q.Exec(ctx, `UPDATE users SET welcome_tries = welcome_tries + 1 WHERE id = ? AND welcome_given IS NULL`, userID)
	return err
}

// WelcomeDue reports whether a sign-in of the person should queue the job: the
// account is live, has not been dealt with and has not used up its tries. One
// primary-key lookup.
func WelcomeDue(ctx context.Context, q Q, userID string) (bool, error) {
	w, err := GetWelcome(ctx, q, userID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return w.Live && w.Given.IsZero() && w.Tries < WelcomeMaxTries, nil
}

// SpaceBrief is what the welcome pages need to know of a space: where it
// belongs and whether it is a personal one.
type SpaceBrief struct {
	ID, Name, TenantID string
	Personal           bool
}

// GetSpaceBrief reads a space's row whoever asks: ErrNotFound when it does not
// exist (a space in the recycle bin has no row).
func GetSpaceBrief(ctx context.Context, q Q, id string) (SpaceBrief, error) {
	var b SpaceBrief
	var personal sql.NullString
	err := q.QueryRow(ctx, `SELECT id, name, tenant_id, personal_of FROM spaces WHERE id = ?`, id).
		Scan(&b.ID, &b.Name, &b.TenantID, &personal)
	if errors.Is(err, sql.ErrNoRows) {
		return SpaceBrief{}, ErrNotFound
	}
	if err != nil {
		return SpaceBrief{}, err
	}
	b.Personal = personal.Valid
	return b, nil
}

// PersonalSpaceOf is the id of a person's personal space, "" when they have none.
func PersonalSpaceOf(ctx context.Context, q Q, userID string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT id FROM spaces WHERE personal_of = ?`, userID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
