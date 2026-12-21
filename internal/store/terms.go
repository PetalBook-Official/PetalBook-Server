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

// CountTermsAccepted is how many of the people a layer applies to now have agreed
// to a version of it: for an organisation its active members, for the site every
// live account (a person who left, or who is in the recycle bin, is not counted).
// One count over terms_acceptances_version, joined by key.
func CountTermsAccepted(ctx context.Context, q Q, layer, version string) (int64, error) {
	var n int64
	query := `SELECT COUNT(*) FROM terms_acceptances t JOIN users u ON u.id = t.user_id AND u.deleted_at IS NULL`
	args := []any{layer, version}
	if layer != SiteLayer {
		query += ` JOIN tenant_members m ON m.tenant_id = t.layer AND m.user_id = t.user_id AND m.state = 'active'`
	}
	err := q.QueryRow(ctx, query+` WHERE t.layer = ? AND t.version = ?`, args...).Scan(&n)
	return n, err
}

// Recipient is a person to be told something by mail.
type Recipient struct{ ID, Username, Name, Email, Lang string }

// TermsAudience is a page of the people a layer's terms apply to who can be
// mailed (enabled, not deleted, with a verified address), by id after the given
// one: everyone for the site, the active members for an organisation (read from
// tenant_members by its key, never by a scan of the accounts).
func TermsAudience(ctx context.Context, q Q, layer, after string, limit int) ([]Recipient, error) {
	const live = ` u.deleted_at IS NULL AND u.disabled = 0 AND u.email_verified = 1 AND u.email <> ''`
	var rows *sql.Rows
	var err error
	if layer == SiteLayer {
		rows, err = q.Query(ctx, `SELECT u.id, u.username, u.name, u.email, u.lang FROM users u WHERE`+live+` AND u.id > ? ORDER BY u.id LIMIT ?`, after, limit)
	} else {
		rows, err = q.Query(ctx, `SELECT u.id, u.username, u.name, u.email, u.lang FROM tenant_members m JOIN users u ON u.id = m.user_id
			WHERE m.tenant_id = ? AND m.state = 'active' AND m.user_id > ? AND`+live+` ORDER BY m.user_id LIMIT ?`, layer, after, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recipient
	for rows.Next() {
		var r Recipient
		if err := rows.Scan(&r.ID, &r.Username, &r.Name, &r.Email, &r.Lang); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TermsNotice is where the notice of a change of a layer's terms stands.
type TermsNotice struct {
	Layer, Version, Gen, Cursor string
}

// StartTermsNotice records that the notice of a layer's terms at a version starts
// again from the first person; gen names this start.
func StartTermsNotice(ctx context.Context, q Q, layer, version, gen string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO terms_notices(layer, version, gen, cursor, started) VALUES (?, ?, ?, '', ?)
		ON CONFLICT (layer) DO UPDATE SET version = excluded.version, gen = excluded.gen, cursor = '', started = excluded.started`, layer, version, gen, ms(now))
	return err
}

// GetTermsNotice is where a layer's notice has got to; false when there is none under way.
func GetTermsNotice(ctx context.Context, q Q, layer string) (TermsNotice, bool, error) {
	n := TermsNotice{Layer: layer}
	err := q.QueryRow(ctx, `SELECT version, gen, cursor FROM terms_notices WHERE layer = ?`, layer).Scan(&n.Version, &n.Gen, &n.Cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return n, false, nil
	}
	return n, err == nil, err
}

// AdvanceTermsNotice moves a layer's notice on to the person it was just queued for,
// only while it is still the start that gen names (false: it was started again or
// ended, and the caller stops).
func AdvanceTermsNotice(ctx context.Context, q Q, layer, gen, cursor string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE terms_notices SET cursor = ? WHERE layer = ? AND gen = ?`, cursor, layer, gen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// EndTermsNotice forgets the start of a layer's notice that gen names.
func EndTermsNotice(ctx context.Context, q Q, layer, gen string) error {
	_, err := q.Exec(ctx, `DELETE FROM terms_notices WHERE layer = ? AND gen = ?`, layer, gen)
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
