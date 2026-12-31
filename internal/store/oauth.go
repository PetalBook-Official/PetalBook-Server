package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// --- the signing key ---------------------------------------------------------

const oauthSigningKeyID = "signing"

// GetOAuthSigningKey returns the sealed key of the authorization server; ok is
// false before the first start made one.
func GetOAuthSigningKey(ctx context.Context, q Q) (sealed string, ok bool, err error) {
	err = q.QueryRow(ctx, `SELECT sealed FROM oauth_keys WHERE id = ?`, oauthSigningKeyID).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return sealed, err == nil, err
}

// InsertOAuthSigningKey stores the sealed key unless one is there already, and
// reports whether this one was stored: of two servers starting together, one
// wins and the other reads its key.
func InsertOAuthSigningKey(ctx context.Context, q Q, sealed string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `INSERT INTO oauth_keys(id, sealed, created) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		oauthSigningKeyID, sealed, ms(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- clients -------------------------------------------------------------------

// OAuthClient is a client that registered itself.
type OAuthClient struct {
	ID           string
	Name         string
	RedirectURIs []string
	Fingerprint  string
	Created      time.Time
	LastUsed     time.Time // zero: no grant was ever made for it
}

// GetOAuthClient finds a registered client; ErrNotFound when there is none.
func GetOAuthClient(ctx context.Context, q Q, id string) (*OAuthClient, error) {
	return scanClient(q.QueryRow(ctx, `SELECT id, name, redirect_uris, fingerprint, created, last_used FROM oauth_clients WHERE id = ?`, id))
}

// FindOAuthClient finds the client registered with this fingerprint.
func FindOAuthClient(ctx context.Context, q Q, fingerprint string) (*OAuthClient, error) {
	return scanClient(q.QueryRow(ctx, `SELECT id, name, redirect_uris, fingerprint, created, last_used FROM oauth_clients WHERE fingerprint = ?`, fingerprint))
}

func scanClient(row interface{ Scan(...any) error }) (*OAuthClient, error) {
	var c OAuthClient
	var uris string
	var created, used int64
	if err := row.Scan(&c.ID, &c.Name, &uris, &c.Fingerprint, &created, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(uris), &c.RedirectURIs); err != nil {
		return nil, err
	}
	c.Created, c.LastUsed = fromMS(created), msOrZero(used)
	return &c, nil
}

// InsertOAuthClient stores a client; IsUnique tells a fingerprint that is there.
func InsertOAuthClient(ctx context.Context, q Q, c OAuthClient) error {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO oauth_clients(id, name, redirect_uris, fingerprint, created, last_used) VALUES (?, ?, ?, ?, ?, 0)`,
		c.ID, c.Name, string(uris), c.Fingerprint, ms(c.Created))
	return err
}

// CountOAuthClients is how many clients are registered.
func CountOAuthClients(ctx context.Context, q Q) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM oauth_clients`).Scan(&n)
	return
}

// DeleteOldestUnusedOAuthClient makes room: it drops the oldest client that no
// grant was ever made for, and reports whether there was one.
func DeleteOldestUnusedOAuthClient(ctx context.Context, q Q) (bool, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT c.id FROM oauth_clients c WHERE c.last_used = 0
		AND NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.id) ORDER BY c.created, c.id LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = q.Exec(ctx, `DELETE FROM oauth_clients WHERE id = ?`, id)
	return err == nil, err
}

// PruneOAuthClients drops the clients nobody uses: one never authorized and
// made before unusedBefore, one authorized but not since idleBefore, and in
// both cases without a grant now.
func PruneOAuthClients(ctx context.Context, q Q, unusedBefore, idleBefore time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM oauth_clients WHERE NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = oauth_clients.id)
		AND ((last_used = 0 AND created < ?) OR (last_used > 0 AND last_used < ?))`, ms(unusedBefore), ms(idleBefore))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TouchOAuthClient records that a grant was made for a client.
func TouchOAuthClient(ctx context.Context, q Q, id string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE oauth_clients SET last_used = ? WHERE id = ?`, ms(at), id)
	return err
}

// --- grants --------------------------------------------------------------------

// OAuthGrant is one approval of one client by one person. RefreshHash is the
// SHA-256 of the one refresh token that works now, and RefreshGen the number of
// refreshes that made it: every earlier generation is a replaced token.
type OAuthGrant struct {
	ID     string
	UserID string
	// TenantID is the tenant the grant is bound to (3.7): the one it acts in.
	TenantID string
	// Proof is how the session that gave the consent had proved itself to the
	// tenant (as APIToken.Proof); a refresh keeps it.
	Proof       Proof
	ClientID    string
	ClientName  string
	Access      string // "read" or "write"
	Resource    string
	Created     time.Time
	LastUsed    time.Time
	RefreshHash string
	RefreshGen  int64
	Spaces      []TokenSpace
	// App is which app the grant is of: a host, "@local", or "" when not known.
	App string
	// PendingUntil is when the authorization code of an approval not redeemed
	// yet expires; zero for a grant in use.
	PendingUntil time.Time
}

// OAuthGrantRow is a grant with its owner, as the listings give it.
type OAuthGrantRow struct {
	OAuthGrant
	Username  string
	OwnerName string
}

// InsertOAuthGrant stores a grant, its spaces and the use of its client, in the
// caller's transaction.
func InsertOAuthGrant(ctx context.Context, q Q, g OAuthGrant) error {
	if g.TenantID == "" {
		return errors.New("store: a grant is bound to a tenant")
	}
	if _, err := q.Exec(ctx, `INSERT INTO oauth_grants(id, user_id, tenant_id, proof_method, proof_provider, proof_at, client_id, client_name, access, resource, created, last_used, refresh_hash, refresh_gen, app, pending_until)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, g.ID, g.UserID, g.TenantID, g.Proof.Method, g.Proof.ProviderID, g.Proof.At, g.ClientID, g.ClientName, g.Access, g.Resource, ms(g.Created), ms(g.LastUsed), g.RefreshHash, g.RefreshGen, g.App, pendingMS(g.PendingUntil)); err != nil {
		return err
	}
	for _, s := range g.Spaces {
		if _, err := q.Exec(ctx, `INSERT INTO oauth_grant_spaces(grant_id, space_id) VALUES (?, ?)`, g.ID, s.ID); err != nil {
			return err
		}
	}
	return nil
}

func pendingMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// RedeemOAuthGrant makes the approval stored under id a grant in use, with the
// hash of its first refresh token, and reports whether it did: not when it was
// ended meanwhile, or its code has expired.
func RedeemOAuthGrant(ctx context.Context, q Q, id, refreshHash string, at time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE oauth_grants SET pending_until = 0, refresh_hash = ?, last_used = ? WHERE id = ? AND pending_until > ?`, refreshHash, ms(at), id, ms(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeletePendingOAuthGrants removes the approvals whose codes expired unredeemed.
func DeletePendingOAuthGrants(ctx context.Context, q Q, now time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM oauth_grants WHERE pending_until > 0 AND pending_until <= ?`, ms(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetOAuthGrant finds a grant in use with the ids of its spaces, in one query on the
// primary key; ErrNotFound when there is none.
func GetOAuthGrant(ctx context.Context, q Q, id string) (*OAuthGrant, error) {
	rows, err := q.Query(ctx, `SELECT g.id, g.user_id, g.tenant_id, g.proof_method, g.proof_provider, g.proof_at, g.client_id, g.client_name, g.access, g.resource, g.created, g.last_used, g.refresh_hash, g.refresh_gen, g.app, gs.space_id
		FROM oauth_grants g LEFT JOIN oauth_grant_spaces gs ON gs.grant_id = g.id WHERE g.id = ? AND g.pending_until = 0`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var g *OAuthGrant
	for rows.Next() {
		var cur OAuthGrant
		var created, used int64
		var space sql.NullString
		if err := rows.Scan(&cur.ID, &cur.UserID, &cur.TenantID, &cur.Proof.Method, &cur.Proof.ProviderID, &cur.Proof.At, &cur.ClientID, &cur.ClientName, &cur.Access, &cur.Resource, &created, &used, &cur.RefreshHash, &cur.RefreshGen, &cur.App, &space); err != nil {
			return nil, err
		}
		if g == nil {
			cur.Created, cur.LastUsed = fromMS(created), fromMS(used)
			g = &cur
		}
		if space.Valid {
			g.Spaces = append(g.Spaces, TokenSpace{ID: space.String})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if g == nil {
		return nil, ErrNotFound
	}
	return g, nil
}

// GrantFilter selects grants for ListOAuthGrants, as TokenFilter does tokens.
type GrantFilter struct {
	UserID string
	ID     string
	// IncludePending takes in the approvals nothing has redeemed yet, which
	// only an ending does.
	IncludePending bool
	AfterCreated   time.Time
	AfterID        string
	Limit          int
	// Tenant keeps the grants bound to one tenant.
	Tenant string
	// App keeps one app's ("" is the app that is not known); nil keeps every app.
	App *string
	// UsedSince leaves out the grants not used since then; CreatedUntil those made after it.
	UsedSince, CreatedUntil time.Time
	// Space keeps the grants that name a space and act in its tenant; SpaceTenant is that
	// tenant, asked for with Reaching.
	Space, SpaceTenant string
	// Reaching keeps those of Space whose owner still reaches it (SpaceOpen: the
	// space is open to its organisation).
	Reaching, SpaceOpen bool
	// Person keeps the grants of the people whose name or user name has this
	// text, or, with Addresses, whose address has it.
	Person    string
	Addresses bool
}

// where is the filter as a condition on the columns of oauth_grants, without the cursor.
func (f GrantFilter) where() (string, []any) {
	where := []string{"1 = 1"}
	var args []any
	add := func(cond string, a ...any) {
		where, args = append(where, cond), append(args, a...)
	}
	if !f.IncludePending {
		add("pending_until = 0")
	}
	if f.UserID != "" {
		add("user_id = ?", f.UserID)
	}
	if f.ID != "" {
		add("id = ?", f.ID)
	}
	if f.Tenant != "" {
		add("tenant_id = ?", f.Tenant)
	}
	if f.App != nil {
		add("app = ?", *f.App)
	}
	if !f.UsedSince.IsZero() {
		add("last_used >= ?", ms(f.UsedSince))
	}
	if !f.CreatedUntil.IsZero() {
		add("created <= ?", ms(f.CreatedUntil))
	}
	switch {
	case f.Space == "":
	case f.Reaching:
		cond, a := spaceGrantsCond(f.Space, f.SpaceTenant, f.SpaceOpen)
		add(cond, a...)
	default:
		add("id IN (SELECT gs.grant_id FROM oauth_grant_spaces gs JOIN spaces sp ON sp.id = gs.space_id WHERE gs.space_id = ? AND sp.tenant_id = oauth_grants.tenant_id)", f.Space)
	}
	if f.Person != "" {
		cond, a := personMatches("", f.Person)
		if f.Addresses {
			cond = "(" + cond + ` OR email_key LIKE ? ESCAPE '\')`
			a = append(a, "%"+likeEscape(strings.ToLower(f.Person))+"%")
		}
		add("user_id IN (SELECT id FROM users WHERE "+cond+")", a...)
	}
	return strings.Join(where, " AND "), args
}

// ListOAuthGrants returns grants newest first with their owners and the spaces
// they name, in one query. A space's Name is its name while the grant's owner
// is a member of it, "" otherwise.
func ListOAuthGrants(ctx context.Context, q Q, sc Scope, f GrantFilter) ([]OAuthGrantRow, error) {
	cond, args := f.where()
	sCond, sArgs := sc.ofUser("user_id")
	cond, args = sCond+" AND "+cond, append(sArgs, args...)
	if !f.AfterCreated.IsZero() {
		cond += " AND (created < ? OR (created = ? AND id < ?))"
		args = append(args, ms(f.AfterCreated), ms(f.AfterCreated), f.AfterID)
	}
	inner := `SELECT id, user_id, tenant_id, proof_method, proof_provider, proof_at, client_id, client_name, access, created, last_used, app, pending_until FROM oauth_grants`
	inner += ` WHERE ` + cond
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	inner += ` ORDER BY created DESC, id DESC LIMIT ` + strconv.Itoa(limit)
	rows, err := q.Query(ctx, `SELECT g.id, g.user_id, g.tenant_id, g.proof_method, g.proof_provider, g.proof_at, u.username, u.name, g.client_id, g.client_name, g.access, g.created, g.last_used, g.app, g.pending_until,
		gs.space_id, CASE WHEN m.user_id IS NULL THEN '' ELSE COALESCE(sp.name, '') END
		FROM (`+inner+`) g JOIN users u ON u.id = g.user_id
		LEFT JOIN oauth_grant_spaces gs ON gs.grant_id = g.id
		LEFT JOIN spaces sp ON sp.id = gs.space_id
		LEFT JOIN space_members m ON m.space_id = gs.space_id AND m.user_id = g.user_id
		ORDER BY g.created DESC, g.id DESC, gs.space_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OAuthGrantRow
	for rows.Next() {
		var cur OAuthGrantRow
		var created, used, pending int64
		var space, spaceName sql.NullString
		if err := rows.Scan(&cur.ID, &cur.UserID, &cur.TenantID, &cur.Proof.Method, &cur.Proof.ProviderID, &cur.Proof.At, &cur.Username, &cur.OwnerName, &cur.ClientID, &cur.ClientName, &cur.Access, &created, &used, &cur.App, &pending, &space, &spaceName); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != cur.ID {
			cur.Created, cur.LastUsed = fromMS(created), fromMS(used)
			if pending > 0 {
				cur.PendingUntil = fromMS(pending)
			}
			out = append(out, cur)
		}
		if space.Valid {
			last := &out[len(out)-1]
			last.Spaces = append(last.Spaces, TokenSpace{ID: space.String, Name: spaceName.String})
		}
	}
	return out, rows.Err()
}

// DeleteOAuthGrant ends a grant and reports whether it existed.
func DeleteOAuthGrant(ctx context.Context, q Q, id string) (bool, error) {
	res, err := q.Exec(ctx, `DELETE FROM oauth_grants WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RotateOAuthRefresh replaces the live refresh token of a grant, of generation
// gen and hash oldHash, by the next generation's, and reports whether it did. It
// is one conditional update: of two requests with the same token (in any
// process, at any isolation level) exactly one wins, since the second sees the
// row the first committed. at is when the token was replaced (last_used).
func RotateOAuthRefresh(ctx context.Context, q Q, id string, gen int64, oldHash, newHash string, at time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE oauth_grants SET refresh_hash = ?, refresh_gen = refresh_gen + 1, last_used = ?
		WHERE id = ? AND refresh_gen = ? AND refresh_hash = ?`, newHash, ms(at), id, gen, oldHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteIdleOAuthGrants ends the grants not used since cutoff.
func DeleteIdleOAuthGrants(ctx context.Context, q Q, cutoff time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM oauth_grants WHERE last_used < ?`, ms(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
