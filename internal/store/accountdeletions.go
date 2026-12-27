package store

// A person's deletion of their own account (docs/api.md, "Deleting your own
// account"), and the one that follows when Apple ends their only way in: the row
// of account_deletions that says it waits, until it is carried out or canceled. Each statement is one indexed read or write.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// DeletionByApple is the cause of a deletion that no person asked for: Apple said that they ended Sign in with
// Apple, which was their only way in.
const DeletionByApple = "apple"

// AppleDeletionDays is how long that one waits (the owner's decision: the person did not ask it of this server and may
// not hear of it, so it waits longer than one they asked for).
const AppleDeletionDays = 30

func appleDeletionDue(now time.Time) time.Time { return now.Add(AppleDeletionDays * 24 * time.Hour) }

// DeletionOnHold is AccountDeletion.Blocked while Sign in with Apple does not work here (HoldAppleDeletions).
const DeletionOnHold = "apple_off"

// AccountDeletion is a deletion that waits for its day.
type AccountDeletion struct {
	UserID string
	// Cause is why: "" when the person asked for it, or DeletionByApple.
	Cause string
	// Asked is when it was asked for (when the person ended it at Apple); Due when it is carried out; Next when the
	// server tries next.
	Asked, Due, Next time.Time
	// Started is when the attempt under way began (zero while none is).
	Started time.Time
	// Blocked is why the last attempt was refused ("" for none), or that it is on hold.
	Blocked string
	// The mail that says it is done: the address, the name, the username and the language, copied when an
	// attempt begins.
	MailTo, MailName, MailUser, MailLang string
}

const accountDeletionCols = `user_id, cause, asked, due, next, started, blocked, mail_to, mail_name, mail_user, mail_lang`

func scanAccountDeletion(sc interface{ Scan(...any) error }) (*AccountDeletion, error) {
	var d AccountDeletion
	var asked, due, next, started int64
	if err := sc.Scan(&d.UserID, &d.Cause, &asked, &due, &next, &started, &d.Blocked, &d.MailTo, &d.MailName, &d.MailUser, &d.MailLang); err != nil {
		return nil, mapNoRows(err)
	}
	d.Asked, d.Due, d.Next = fromMS(asked), fromMS(due), fromMS(next)
	if started > 0 {
		d.Started = fromMS(started)
	}
	return &d, nil
}

// ScheduleAccountDeletion records that the person asked for their account to be
// deleted at due (asked now). A deletion asked for again replaces the one there
// was, unless an attempt of it is under way (ErrDeletionStarted: nothing is
// changed).
func ScheduleAccountDeletion(ctx context.Context, q Q, userID string, now, due time.Time) error {
	res, err := q.Exec(ctx, `INSERT INTO account_deletions(user_id, asked, due, next) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET asked = excluded.asked, due = excluded.due, next = excluded.next, blocked = '', cause = ''
		WHERE account_deletions.started = 0`, userID, ms(now), ms(due), ms(due))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDeletionStarted
	}
	return nil
}

// RestartAppleDeletion gives a person whose deletion Apple caused all its days again: they could not sign in for a
// while, so they could not cancel it. An attempt under way ends. A deletion they asked for stays as it is.
func RestartAppleDeletion(ctx context.Context, q Q, userID string, now time.Time) error {
	due := ms(appleDeletionDue(now))
	_, err := q.Exec(ctx, `UPDATE account_deletions SET due = ?, next = ?, started = 0, blocked = '' WHERE user_id = ? AND cause = ?`, due, due, userID, DeletionByApple)
	return err
}

// HoldAppleDeletion is HoldAppleDeletions for one person.
func HoldAppleDeletion(ctx context.Context, q Q, userID string, now time.Time) error {
	due := ms(appleDeletionDue(now))
	_, err := q.Exec(ctx, `UPDATE account_deletions SET due = ?, next = ?, started = 0, blocked = ? WHERE user_id = ? AND cause = ?`, due, due, DeletionOnHold, userID, DeletionByApple)
	return err
}

// HoldAppleDeletions puts the deletions that Apple caused for the people of an Apple provider on hold, or (works) gives
// those on hold all their days again: while its sign-in does not work here nobody can cancel. One that has begun goes
// on. It says how many it changed. The table holds only the accounts that wait for their day.
func HoldAppleDeletions(ctx context.Context, q Q, providerID string, works bool, now time.Time) (int64, error) {
	due, set, was := ms(appleDeletionDue(now)), DeletionOnHold, `blocked <> ?`
	if works {
		set, was = "", `blocked = ?`
	}
	res, err := q.Exec(ctx, `UPDATE account_deletions SET due = ?, next = ?, blocked = ? WHERE cause = ? AND started = 0 AND `+was+`
		AND EXISTS (SELECT 1 FROM linked_accounts l WHERE l.user_id = account_deletions.user_id AND l.provider_id = ? AND l.signin = 1)
		AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = account_deletions.user_id AND u.delete_pending <> '' AND u.disabled = 1)`,
		due, due, set, DeletionByApple, DeletionOnHold, providerID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ScheduleAppleDeletion records that the account is to be deleted at due, since the person ended their only way in at
// Apple (at). It says whether it did: a deletion that is there already stays as it is, whoever caused it.
func ScheduleAppleDeletion(ctx context.Context, q Q, userID string, at, due time.Time) (bool, error) {
	res, err := q.Exec(ctx, `INSERT INTO account_deletions(user_id, cause, asked, due, next) VALUES (?, ?, ?, ?, ?) ON CONFLICT (user_id) DO NOTHING`,
		userID, DeletionByApple, ms(at), ms(due), ms(due))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ErrDeletionStarted: the deletion of the account is being carried out.
var ErrDeletionStarted = errors.New("the deletion of the account is under way")

// GetAccountDeletion is the person's deletion, or ErrNotFound.
func GetAccountDeletion(ctx context.Context, q Q, userID string) (*AccountDeletion, error) {
	return scanAccountDeletion(q.QueryRow(ctx, `SELECT `+accountDeletionCols+` FROM account_deletions WHERE user_id = ?`, userID))
}

// AddressLeaving says whether the address is one of a person whose account's
// deletion waits: one read by the unique
// index of the addresses.
func AddressLeaving(ctx context.Context, q Q, email string) (bool, error) {
	key, ok := EmailKey(email)
	if !ok {
		return false, nil
	}
	var leaving bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_emails e JOIN account_deletions d ON d.user_id = e.user_id
		WHERE e.email_key = ? AND e.email_key <> '')`, key).Scan(&leaving)
	return leaving, err
}

// CancelAccountDeletion deletes the person's deletion while no attempt of it is
// under way, and says whether there was one, and its cause (a sign-in cancels
// it): one write by the primary key.
func CancelAccountDeletion(ctx context.Context, q Q, userID string) (cause string, canceled bool, err error) {
	err = q.QueryRow(ctx, `DELETE FROM account_deletions WHERE user_id = ? AND started = 0 RETURNING cause`, userID).Scan(&cause)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return cause, err == nil, err
}

// DueAccountDeletions are, earliest first, at most limit people whose deletion
// the server tries now (next at or before now).
func DueAccountDeletions(ctx context.Context, q Q, now time.Time, limit int) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT user_id FROM account_deletions WHERE next <= ? ORDER BY next, user_id LIMIT ?`, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// StartAccountDeletion marks that an attempt of a deletion that is due begins
// (a sign-in no longer cancels it), and copies what its last mail needs (the
// fields of mail that are empty in the row; a row that has them keeps them). It
// says whether the deletion is there and due; an attempt already under way (a
// run cut short) goes on.
func StartAccountDeletion(ctx context.Context, q Q, userID string, now time.Time, mail AccountDeletion) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE account_deletions SET started = CASE WHEN started = 0 THEN ? ELSE started END,
		mail_to = CASE WHEN mail_to = '' THEN ? ELSE mail_to END, mail_name = CASE WHEN mail_to = '' THEN ? ELSE mail_name END,
		mail_user = CASE WHEN mail_to = '' THEN ? ELSE mail_user END, mail_lang = CASE WHEN mail_to = '' THEN ? ELSE mail_lang END
		WHERE user_id = ? AND due <= ?`, ms(now), mail.MailTo, mail.MailName, mail.MailUser, mail.MailLang, userID, ms(now))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// BlockAccountDeletion records that an attempt was refused for reason: the
// attempt ends (a sign-in cancels the deletion again) and the next is a day
// later. It says whether the reason is new (the person is told once).
func BlockAccountDeletion(ctx context.Context, q Q, userID, reason string, next time.Time) (bool, error) {
	var was string
	if err := q.QueryRow(ctx, `SELECT blocked FROM account_deletions WHERE user_id = ?`, userID).Scan(&was); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if _, err := q.Exec(ctx, `UPDATE account_deletions SET blocked = ?, started = 0, next = ? WHERE user_id = ?`, reason, ms(next), userID); err != nil {
		return false, err
	}
	return was != reason, nil
}

// FinishAccountDeletion removes the row of a deletion that is done.
func FinishAccountDeletion(ctx context.Context, q Q, userID string) error {
	_, err := q.Exec(ctx, `DELETE FROM account_deletions WHERE user_id = ?`, userID)
	return err
}

// DeletionMark is when an account is deleted, and why (AccountDeletion.Cause).
type DeletionMark struct {
	Due   time.Time
	Cause string
}

// AccountDeletionsDue are the marks of the deletions of the given people who
// have one (the administration's list marks them): one read by the primary
// key.
func AccountDeletionsDue(ctx context.Context, q Q, ids []string) (map[string]DeletionMark, error) {
	out := map[string]DeletionMark{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.Query(ctx, `SELECT user_id, due, cause FROM account_deletions WHERE user_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, cause string
		var due int64
		if err := rows.Scan(&id, &due, &cause); err != nil {
			return nil, err
		}
		out[id] = DeletionMark{fromMS(due), cause}
	}
	return out, rows.Err()
}

// SoleAdminOrgs are the organisations (not the personal home) where the person
// is the only active administrator while other active members are there: who
// would be left without anyone to manage them. One query over the person's
// memberships.
func SoleAdminOrgs(ctx context.Context, q Q, userID string) ([]TenantRef, error) {
	rows, err := q.Query(ctx, `SELECT t.id, t.slug, t.name FROM tenant_members m JOIN tenants t ON t.id = m.tenant_id
		WHERE m.user_id = ? AND m.role = 'admin' AND m.state = 'active' AND m.tenant_id <> ?
		AND NOT EXISTS (SELECT 1 FROM tenant_members o JOIN users u ON u.id = o.user_id WHERE o.tenant_id = m.tenant_id AND o.user_id <> m.user_id
			AND o.role = 'admin' AND o.state = 'active' AND u.disabled = 0 AND u.deleted_at IS NULL)
		AND EXISTS (SELECT 1 FROM tenant_members o JOIN users u ON u.id = o.user_id WHERE o.tenant_id = m.tenant_id AND o.user_id <> m.user_id
			AND o.state = 'active' AND u.deleted_at IS NULL)
		ORDER BY t.slug`, userID, DefaultTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TenantRef
	for rows.Next() {
		var r TenantRef
		if err := rows.Scan(&r.ID, &r.Slug, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PostponeAccountDeletion moves an attempt that failed to next, behind the deletions that are due. With release the
// attempt is undone (started = 0): the account was not disabled yet, so a sign-in cancels it again.
func PostponeAccountDeletion(ctx context.Context, q Q, userID string, next time.Time, release bool) error {
	if release {
		_, err := q.Exec(ctx, `UPDATE account_deletions SET next = ?, started = 0 WHERE user_id = ?`, ms(next), userID)
		return err
	}
	_, err := q.Exec(ctx, `UPDATE account_deletions SET next = ? WHERE user_id = ?`, ms(next), userID)
	return err
}
