package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// How many invitation mails an address had, and whether it refused them
// (schema.sql: invited_addresses). hash is the MAC of its EmailKey, made by
// internal/auth: no address is in here.

// InvitedAddressKeep is how long the count of a day is kept.
const InvitedAddressKeep = 2 * 24 * time.Hour

func dayNumber(t time.Time) int64 { return t.Unix() / (24 * 60 * 60) }

// CountInviteMail counts an invitation mail to the address and says whether it may
// be sent: false, and nothing counted, when the address refused them or had max
// today. One statement, so that two at the same moment cannot both be the last.
func CountInviteMail(ctx context.Context, q Q, hash string, now time.Time, max int) (bool, error) {
	res, err := q.Exec(ctx, `INSERT INTO invited_addresses(key_hash, day, sent) VALUES (?, ?, 1)
		ON CONFLICT (key_hash) DO UPDATE SET day = excluded.day, sent = CASE WHEN invited_addresses.day = excluded.day THEN invited_addresses.sent + 1 ELSE 1 END
		WHERE invited_addresses.refused = 0 AND (invited_addresses.day <> excluded.day OR invited_addresses.sent < ?)`, hash, dayNumber(now), max)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RefuseInviteMail notes that the address wants no invitation mail, or wants it again.
func RefuseInviteMail(ctx context.Context, q Q, hash string, refused bool, now time.Time) error {
	if !refused {
		_, err := q.Exec(ctx, `UPDATE invited_addresses SET refused = 0 WHERE key_hash = ?`, hash)
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO invited_addresses(key_hash, day, sent, refused) VALUES (?, ?, 0, 1)
		ON CONFLICT (key_hash) DO UPDATE SET refused = 1`, hash, dayNumber(now))
	return err
}

// InviteMailRefused says whether the address wants no invitation mail.
func InviteMailRefused(ctx context.Context, q Q, hash string) (bool, error) {
	var refused int64
	err := q.QueryRow(ctx, `SELECT refused FROM invited_addresses WHERE key_hash = ?`, hash).Scan(&refused)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return refused != 0, err
}

// SweepInvitedAddresses forgets the counts of past days. A refusal stays.
func SweepInvitedAddresses(ctx context.Context, q Q, now time.Time) error {
	_, err := q.Exec(ctx, `DELETE FROM invited_addresses WHERE refused = 0 AND day < ?`, dayNumber(now.Add(-InvitedAddressKeep)))
	return err
}
