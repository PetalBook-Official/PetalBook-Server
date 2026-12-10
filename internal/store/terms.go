package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// What a person agreed to (5.14, part 2; table terms_acceptances): one row for
// each layer whose terms apply to them. The rules are internal/auth's.

// SiteLayer is the layer of the site's own terms; an organisation's is its id.
const SiteLayer = "site"

// TermsAcceptance is one agreement: the layer, the version in force then ("" when
// the layer had none) and the links of the terms and the privacy policy.
type TermsAcceptance struct {
	UserID, Layer, Version, TermsURL, PrivacyURL string
	At                                           time.Time
}

// PutTermsAcceptance records an agreement, replacing the person's row for the layer.
func PutTermsAcceptance(ctx context.Context, q Q, a TermsAcceptance) error {
	_, err := q.Exec(ctx, `INSERT INTO terms_acceptances(user_id, layer, version, terms_url, privacy_url, accepted) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, layer) DO UPDATE SET version = excluded.version, terms_url = excluded.terms_url, privacy_url = excluded.privacy_url, accepted = excluded.accepted`,
		a.UserID, a.Layer, a.Version, a.TermsURL, a.PrivacyURL, ms(a.At))
	return err
}

// TermsAcceptedBy is the version of each layer a person has agreed to (layer to
// version): one read by the primary key.
func TermsAcceptedBy(ctx context.Context, q Q, userID string) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT layer, version FROM terms_acceptances WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]string
	for rows.Next() {
		var layer, version string
		if err := rows.Scan(&layer, &version); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]string{}
		}
		out[layer] = version
	}
	return out, rows.Err()
}

// CountTermsAccepted is how many people have agreed to a version of a layer: one
// count over terms_acceptances_version.
func CountTermsAccepted(ctx context.Context, q Q, layer, version string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM terms_acceptances WHERE layer = ? AND version = ?`, layer, version).Scan(&n)
	return n, err
}

// Recipient is a person to be told something by mail.
type Recipient struct{ ID, Username, Name, Email string }

// TermsAudience is a page of the people a layer's terms apply to who can be
// mailed (enabled, not deleted, with a verified address), by id after the given
// one: everyone for the site, the active members for an organisation.
func TermsAudience(ctx context.Context, q Q, layer, after string, limit int) ([]Recipient, error) {
	query := `SELECT u.id, u.username, u.name, u.email FROM users u WHERE u.deleted_at IS NULL AND u.disabled = 0 AND u.email_verified = 1 AND u.email <> '' AND u.id > ?`
	args := []any{after}
	if layer != SiteLayer {
		query += ` AND EXISTS (SELECT 1 FROM tenant_members m WHERE m.user_id = u.id AND m.tenant_id = ? AND m.state = 'active')`
		args = append(args, layer)
	}
	query += ` ORDER BY u.id LIMIT ?`
	args = append(args, limit)
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recipient
	for rows.Next() {
		var r Recipient
		if err := rows.Scan(&r.ID, &r.Username, &r.Name, &r.Email); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// StartTermsNotice records that the notice of a change of a layer's terms starts
// again from the first person (the row says where it has got to).
func StartTermsNotice(ctx context.Context, q Q, layer string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO terms_notices(layer, cursor, started) VALUES (?, '', ?)
		ON CONFLICT (layer) DO UPDATE SET cursor = '', started = excluded.started`, layer, ms(now))
	return err
}

// TermsNoticeCursor is where a layer's notice has got to (the id of the last
// person it was queued for); false when there is none under way.
func TermsNoticeCursor(ctx context.Context, q Q, layer string) (cursor string, ok bool, err error) {
	err = q.QueryRow(ctx, `SELECT cursor FROM terms_notices WHERE layer = ?`, layer).Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return cursor, err == nil, err
}

// AdvanceTermsNotice moves a layer's notice on to the person it was just queued for.
func AdvanceTermsNotice(ctx context.Context, q Q, layer, cursor string) error {
	_, err := q.Exec(ctx, `UPDATE terms_notices SET cursor = ? WHERE layer = ?`, cursor, layer)
	return err
}

// EndTermsNotice forgets a layer's notice: everyone has been told.
func EndTermsNotice(ctx context.Context, q Q, layer string) error {
	_, err := q.Exec(ctx, `DELETE FROM terms_notices WHERE layer = ?`, layer)
	return err
}

// TermsNoticeLayers are the layers whose notice is under way.
func TermsNoticeLayers(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT layer FROM terms_notices ORDER BY layer`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
