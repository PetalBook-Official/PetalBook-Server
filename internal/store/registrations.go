package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Registration is a sign-up waiting for its link to be followed (docs/api.md,
// "Registration"). Only the hash of the token is kept, and the password only as
// a hash.
type Registration struct {
	ID           string
	TenantID     string
	Name         string
	Email        string
	PasswordHash string
	TokenHash    string
	// Terms is the JSON of what was accepted (when, and which addresses); ""
	// when no terms were asked.
	Terms   string
	Created time.Time
	Expires time.Time
	// OrgName and OrgSlug are set when the registration makes an organisation
	// (OrgSlug <> ""); the slug is held, unique, until the row ends. TenantID is
	// then the default tenant, which keeps the foreign key.
	OrgName string
	OrgSlug string
	// JoinDomain is the domain (its key) by which the registration joins
	// TenantID (3.6 d5), "" for one that joins by the tenant's open registration.
	JoinDomain string
}

const registrationCols = `id, tenant_id, name, email, password_hash, token_hash, terms, created, expires, org_name, org_slug, join_domain`

// InsertRegistration stores a registration. A pending one that has expired and
// holds the same slug of an organisation is removed first; one that is live is
// a unique violation (see UniqueOn). Run it in a transaction.
func InsertRegistration(ctx context.Context, q Q, r Registration, now time.Time) error {
	if r.OrgSlug != "" {
		if _, err := q.Exec(ctx, `DELETE FROM registrations WHERE org_slug = ? AND expires <= ?`, r.OrgSlug, ms(now)); err != nil {
			return err
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO registrations(`+registrationCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.TenantID, r.Name, r.Email, r.PasswordHash, r.TokenHash, r.Terms, ms(r.Created), ms(r.Expires), r.OrgName, r.OrgSlug, r.JoinDomain)
	return err
}

// PendingOrgSlug reports whether a live registration holds the organisation slug.
func PendingOrgSlug(ctx context.Context, q Q, slug string, now time.Time) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM registrations WHERE org_slug = ? AND expires > ?`, slug, ms(now)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// DeleteOrgRegistrations cancels every pending registration that makes an
// organisation (organisation creation was switched off).
func DeleteOrgRegistrations(ctx context.Context, q Q) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM registrations WHERE org_slug <> ''`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CountPendingRegistrations is how many live registrations a tenant has (those
// that join it; the ones that make an organisation are CountPendingOrgRegistrations).
func CountPendingRegistrations(ctx context.Context, q Q, tenant string, now time.Time) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM registrations WHERE tenant_id = ? AND org_slug = '' AND expires > ?`, tenant, ms(now)).Scan(&n)
	return
}

// CountPendingOrgRegistrations is how many live registrations make an organisation.
func CountPendingOrgRegistrations(ctx context.Context, q Q, now time.Time) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM registrations WHERE org_slug <> '' AND expires > ?`, ms(now)).Scan(&n)
	return
}

// FindRegistration returns the live registration with this token hash, or ErrNotFound.
func FindRegistration(ctx context.Context, q Q, tokenHash string, now time.Time) (*Registration, error) {
	var r Registration
	var created, expires int64
	err := q.QueryRow(ctx, `SELECT `+registrationCols+` FROM registrations WHERE token_hash = ? AND expires > ?`, tokenHash, ms(now)).
		Scan(&r.ID, &r.TenantID, &r.Name, &r.Email, &r.PasswordHash, &r.TokenHash, &r.Terms, &created, &expires, &r.OrgName, &r.OrgSlug, &r.JoinDomain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.Created, r.Expires = fromMS(created), fromMS(expires)
	return &r, err
}

// DeleteRegistration removes a registration; false when it is already gone
// (someone used the link first).
func DeleteRegistration(ctx context.Context, q Q, id string) (bool, error) {
	res, err := q.Exec(ctx, `DELETE FROM registrations WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// DeleteRegistrationsOf cancels the pending registrations that join a tenant:
// every one, or with joins false only those that do not come by an email-domain
// join.
func DeleteRegistrationsOf(ctx context.Context, q Q, tenant string, joins bool) (int64, error) {
	where := ""
	if !joins {
		where = " AND join_domain = ''"
	}
	res, err := q.Exec(ctx, `DELETE FROM registrations WHERE tenant_id = ? AND org_slug = ''`+where, tenant)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TenantsWithRegistrations lists the tenants that have a pending registration.
func TenantsWithRegistrations(ctx context.Context, q Q) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT tenant_id FROM registrations`)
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

// DeleteExpiredRegistrations is the background clean-up.
func DeleteExpiredRegistrations(ctx context.Context, q Q, now time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM registrations WHERE expires <= ?`, ms(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EmailToken is a link sent to an address: Kind is TokenVerify, TokenReset,
// TokenWelcome or TokenWelcomeMail.
type EmailToken struct {
	Hash    string
	Kind    string
	UserID  string
	Email   string
	Created time.Time
	Expires time.Time
}

// The kinds of email token.
const (
	TokenVerify = "verify"
	TokenReset  = "reset"
	// TokenWelcome and TokenWelcomeMail set the first password of an account an
	// administrator made. The first is the link the administrator copies and
	// hands over; the second is mailed to the address, so following it also
	// proves the address (a copied link proves nothing about it).
	TokenWelcome     = "welcome"
	TokenWelcomeMail = "welcome_mail"
	// TokenPrimaryClaim is the link of an address the person asked to make
	// their primary one (PATCH
	// /api/account): it has no row until the link is followed, and an account
	// has one at a time (a new one replaces the earlier).
	TokenPrimaryClaim = "claim_primary"
)

// ReplaceEmailToken stores a token and removes the person's earlier tokens of
// the kind (asking again makes the earlier links unusable); a verification
// link replaces only the earlier links of its own address, so that confirming
// one address of an account leaves the link of another working. Run it in a
// transaction.
func ReplaceEmailToken(ctx context.Context, q Q, t EmailToken) error {
	var err error
	if t.Kind == TokenVerify {
		_, err = q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND kind = ? AND email = ?`, t.UserID, t.Kind, t.Email)
	} else {
		_, err = q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND kind = ?`, t.UserID, t.Kind)
	}
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO email_tokens(hash, kind, user_id, email, created, expires, used) VALUES (?, ?, ?, ?, ?, ?, 0)`,
		t.Hash, t.Kind, t.UserID, t.Email, ms(t.Created), ms(t.Expires))
	return err
}

// RenewEmailToken starts the time of the person's waiting link of a kind and
// address again, the link itself unchanged; false when none waits.
func RenewEmailToken(ctx context.Context, q Q, userID, kind, email string, now, expires time.Time) (bool, error) {
	return MoveEmailToken(ctx, q, userID, kind, email, kind, email, now, expires)
}

// MoveEmailToken is RenewEmailToken for a link that is to be of the kind toKind
// from now on, for toEmail: another spelling of the same mailbox.
func MoveEmailToken(ctx context.Context, q Q, userID, kind, email, toKind, toEmail string, now, expires time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE email_tokens SET kind = ?, email = ?, created = ?, expires = ? WHERE user_id = ? AND kind = ? AND email = ? AND used = 0 AND expires > ?`,
		toKind, toEmail, ms(now), ms(expires), userID, kind, email, ms(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// FindEmailToken returns the token with this hash if it is of the kind, unused
// and not expired at now, else ErrNotFound.
func FindEmailToken(ctx context.Context, q Q, kind, hash string, now time.Time) (*EmailToken, error) {
	var t EmailToken
	var created, expires int64
	err := q.QueryRow(ctx, `SELECT hash, kind, user_id, email, created, expires FROM email_tokens WHERE hash = ? AND kind = ? AND used = 0 AND expires > ?`,
		hash, kind, ms(now)).Scan(&t.Hash, &t.Kind, &t.UserID, &t.Email, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	t.Created, t.Expires = fromMS(created), fromMS(expires)
	return &t, err
}

// UseEmailToken marks a token used; false when someone used it first or it
// expired: the update is the single point where two uses are told apart.
func UseEmailToken(ctx context.Context, q Q, hash string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE email_tokens SET used = ? WHERE hash = ? AND used = 0 AND expires > ?`, ms(now), hash, ms(now))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// DeleteEmailTokens removes a person's tokens of a kind ("" for every kind): a
// password change makes reset links unusable, an address change verify links.
func DeleteEmailTokens(ctx context.Context, q Q, userID, kind string) error {
	if kind == "" {
		_, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ?`, userID)
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND kind = ?`, userID, kind)
	return err
}

// DeleteResetTokens removes every link that sets a password for the person: a
// reset link, and the links that set the first password of an account an
// administrator made. A password set another way makes them all unusable.
func DeleteResetTokens(ctx context.Context, q Q, userID string) error {
	_, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND kind IN (?, ?, ?)`, userID, TokenReset, TokenWelcome, TokenWelcomeMail)
	return err
}

// DeleteEmailTokensFor removes a person's tokens, of every kind, sent to one
// address (the address was removed from the account).
func DeleteEmailTokensFor(ctx context.Context, q Q, userID, email string) error {
	_, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND email = ?`, userID, email)
	return err
}

// DropEmailClaims withdraws a person's claims of an address, in any spelling of
// it: the links that would confirm it or make it their primary address.
func DropEmailClaims(ctx context.Context, q Q, userID, email string) error {
	key, ok := EmailKey(email)
	if !ok {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT email FROM email_tokens WHERE user_id = ? AND kind IN (?, ?)`, userID, TokenVerify, TokenPrimaryClaim)
	if err != nil {
		return err
	}
	defer rows.Close()
	var same []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return err
		}
		if k, ok := EmailKey(e); ok && k == key {
			same = append(same, e)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, e := range same {
		if _, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE user_id = ? AND email = ? AND kind IN (?, ?)`, userID, e, TokenVerify, TokenPrimaryClaim); err != nil {
			return err
		}
	}
	return nil
}

// CountEmailTokens is how many unused, unexpired tokens of a kind a person has
// (the claims of addresses another account holds unverified wait as tokens).
func CountEmailTokens(ctx context.Context, q Q, userID, kind string, now time.Time) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM email_tokens WHERE user_id = ? AND kind = ? AND used = 0 AND expires > ?`, userID, kind, ms(now)).Scan(&n)
	return n, err
}

// EmailClaim is a verification link of an address the account has no row for:
// an address that waits to be added.
type EmailClaim struct {
	Email   string
	Created time.Time
}

// PendingEmailClaims lists a person's unused, unexpired verification links of
// addresses they have no row for, oldest first.
func PendingEmailClaims(ctx context.Context, q Q, userID string, now time.Time) ([]EmailClaim, error) {
	rows, err := q.Query(ctx, `SELECT t.email, t.created FROM email_tokens t WHERE t.user_id = ? AND t.kind = ? AND t.used = 0 AND t.expires > ?
		AND NOT EXISTS (SELECT 1 FROM user_emails e WHERE e.user_id = t.user_id AND e.email = t.email) ORDER BY t.created, t.email`, userID, TokenVerify, ms(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EmailClaim
	for rows.Next() {
		var c EmailClaim
		var created int64
		if err := rows.Scan(&c.Email, &created); err != nil {
			return nil, err
		}
		c.Created = fromMS(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// PendingPrimaryClaim is the address the person's pending primary claim waits
// on (TokenPrimaryClaim), "" when there is none.
func PendingPrimaryClaim(ctx context.Context, q Q, userID string, now time.Time) (string, error) {
	var email string
	err := q.QueryRow(ctx, `SELECT email FROM email_tokens WHERE user_id = ? AND kind = ? AND used = 0 AND expires > ? ORDER BY created DESC LIMIT 1`,
		userID, TokenPrimaryClaim, ms(now)).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return email, err
}

// DeleteOldEmailTokens is the background clean-up of tokens that expired before.
func DeleteOldEmailTokens(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM email_tokens WHERE expires < ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// AnyLayeredValue reports whether a record of the layer holds exactly this
// JSON value for the key (any layer id): used to ask whether any tenant has
// stored "true" for a setting.
func AnyLayeredValue(ctx context.Context, q Q, layer, key, value string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM layered_settings WHERE layer = ? AND key = ? AND value = ? LIMIT 1`, layer, key, value).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
