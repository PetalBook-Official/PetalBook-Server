package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// SCIM 2.0 provisioning (5.10; Core's docs/api.md, "Identity additions", "SCIM
// 2.0"): the tokens an organisation's identity provider client uses, what it
// knows of the people and groups it feeds, and the reads and writes of a
// membership it needs. What the routes may do lives in internal/api; the rules
// here are the ones that keep a token inside its own organisation: every
// statement is bound to one tenant, a person who administers the server is
// never listed or reached, and a membership is the only thing SCIM adds or
// ends (the account is never changed beyond its name, see SCIMUser).

// MaxSCIMTokens is how many tokens an organisation has at most.
const MaxSCIMTokens = 5

// ErrSCIMTokenLimit: the organisation has MaxSCIMTokens tokens already.
var ErrSCIMTokenLimit = errors.New("an organisation has at most five SCIM tokens")

// SCIMToken is one token of an organisation. The secret is never stored: Hash
// is its SHA-256 (hex), Prefix the first characters that tell tokens apart.
type SCIMToken struct {
	ID, TenantID, Name, Prefix, Hash, CreatedBy string
	Created, LastUsed                           time.Time
}

const scimTokenCols = `id, tenant_id, name, prefix, hash, created_by, created, last_used`

func scanSCIMToken(sc interface{ Scan(...any) error }) (*SCIMToken, error) {
	var t SCIMToken
	var created, used int64
	if err := sc.Scan(&t.ID, &t.TenantID, &t.Name, &t.Prefix, &t.Hash, &t.CreatedBy, &created, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.Created = fromMS(created)
	if used > 0 {
		t.LastUsed = fromMS(used)
	}
	return &t, nil
}

// InsertSCIMToken adds a token, refusing (ErrSCIMTokenLimit) the sixth of an
// organisation: counted in the transaction of the insert, under the tenant's
// lock, so two made at once cannot both be the fifth.
func InsertSCIMToken(ctx context.Context, q Q, t SCIMToken) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockTenantRow(ctx, q, t.TenantID); err != nil {
			return err
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM scim_tokens WHERE tenant_id = ?`, t.TenantID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxSCIMTokens {
			return ErrSCIMTokenLimit
		}
		_, err := q.Exec(ctx, `INSERT INTO scim_tokens(`+scimTokenCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
			t.ID, t.TenantID, t.Name, t.Prefix, t.Hash, t.CreatedBy, ms(t.Created))
		return err
	})
}

// GetSCIMTokenByHash finds a token by the hash of its secret (the unique
// index), ErrNotFound when there is none (never made, or revoked: a revoked
// token's row is deleted).
func GetSCIMTokenByHash(ctx context.Context, q Q, hash string) (*SCIMToken, error) {
	return scanSCIMToken(q.QueryRow(ctx, `SELECT `+scimTokenCols+` FROM scim_tokens WHERE hash = ?`, hash))
}

// ListSCIMTokens lists an organisation's tokens, oldest first.
func ListSCIMTokens(ctx context.Context, q Q, tenant string) ([]SCIMToken, error) {
	rows, err := q.Query(ctx, `SELECT `+scimTokenCols+` FROM scim_tokens WHERE tenant_id = ? ORDER BY created, id`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SCIMToken{}
	for rows.Next() {
		t, err := scanSCIMToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// RevokeSCIMToken deletes an organisation's token: false when it has none by
// that id (another organisation's token is not found either).
func RevokeSCIMToken(ctx context.Context, q Q, tenant, id string) (*SCIMToken, error) {
	t, err := scanSCIMToken(q.QueryRow(ctx, `SELECT `+scimTokenCols+` FROM scim_tokens WHERE tenant_id = ? AND id = ?`, tenant, id))
	if err != nil {
		return nil, err
	}
	res, err := q.Exec(ctx, `DELETE FROM scim_tokens WHERE tenant_id = ? AND id = ?`, tenant, id)
	if err := oneRow(res, err); err != nil {
		return nil, err
	}
	return t, nil
}

// TouchSCIMToken records a use of the token (callers write it at most once a
// minute).
func TouchSCIMToken(ctx context.Context, q Q, id string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE scim_tokens SET last_used = ? WHERE id = ? AND last_used < ?`, ms(at), id, ms(at))
	return err
}

// --- people -------------------------------------------------------------------------

// SCIMUser is a membership as the identity provider's client sees it: the
// person's place in the organisation, with the account's name and address and
// the handle (ExternalID) the client keeps. The account is shown, never
// changed, but for its name (SetSCIMName).
type SCIMUser struct {
	UserID, Username, Name, Email string
	Role, State                   string
	Joined, Updated               time.Time
	ExternalID                    string
	// UserName is the address the client named (""): what it is shown as.
	UserName string
	// NameSet is the display name SCIM last wrote to the account ("" when it
	// never did): the account's name follows SCIM only while it still is this.
	NameSet string
	// Suspended: SCIM suspended the membership (State is suspended), so SCIM
	// may lift it; a suspension an administrator made is not SCIM's to lift.
	Suspended bool
	// Lang is the account's language ("" when not known).
	Lang string
}

// Address is the userName a client sees: the one it named, else the account's
// first verified address (Email: SCIM never reaches a person with none).
func (u SCIMUser) Address() string {
	if u.UserName != "" {
		return u.UserName
	}
	return u.Email
}

// scimHeld is what makes an address one SCIM may match or show: the account
// holds it verified (EmailRow.Holds). An unverified row is only a claim that
// anyone may add for a free address, and an address only a tenant administrator
// marked verified does not hold against others either.
const scimHeld = `e.verified = 1 AND e.verified_by <> '` + VerifiedByTenantAdmin + `'`

const scimUserFrom = `FROM tenant_members m
	JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.site_admin = 0
		AND EXISTS (SELECT 1 FROM user_emails e WHERE e.user_id = u.id AND ` + scimHeld + `)
	LEFT JOIN scim_users su ON su.tenant_id = m.tenant_id AND su.user_id = m.user_id`

// The address a person is shown as when the client named none: their primary
// one if it is held, else the earliest they hold.
const scimUserCols = `m.user_id, u.username, u.name,
	COALESCE((SELECT e.email FROM user_emails e WHERE e.user_id = u.id AND ` + scimHeld + ` ORDER BY e.is_primary DESC, e.created, e.email LIMIT 1), ''),
	m.role, m.state, m.joined,
	COALESCE(su.external_id, ''), COALESCE(su.user_name, ''), COALESCE(su.name_set, ''), COALESCE(su.suspended, 0), COALESCE(su.updated, m.joined), u.lang`

func scanSCIMUser(sc interface{ Scan(...any) error }) (*SCIMUser, error) {
	var u SCIMUser
	var joined, updated, suspended int64
	if err := sc.Scan(&u.UserID, &u.Username, &u.Name, &u.Email, &u.Role, &u.State, &joined, &u.ExternalID, &u.UserName, &u.NameSet, &suspended, &updated, &u.Lang); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Joined, u.Updated, u.Suspended = fromMS(joined), fromMS(updated), suspended != 0
	return &u, nil
}

// GetSCIMUser reads one person of the tenant. ErrNotFound for anyone who is
// not in it, who was deleted, who holds no verified address, or who administers the
// server: a token never reaches them.
func GetSCIMUser(ctx context.Context, q Q, tenant, user string) (*SCIMUser, error) {
	return scanSCIMUser(q.QueryRow(ctx, `SELECT `+scimUserCols+` `+scimUserFrom+` WHERE m.tenant_id = ? AND m.user_id = ?`, tenant, user))
}

// SCIMUserFilter picks the people of a list: one of the keys at most.
type SCIMUserFilter struct {
	// EmailKey: the person who holds the address verified (EmailKey form), any of theirs.
	EmailKey string
	// ExternalID: the person the client keeps under this id.
	ExternalID string
	// ID: one person.
	ID string
}

// ListSCIMUsers pages the tenant's people by id: start is the 1-based index
// SCIM counts from, count at most. total is how many match.
func ListSCIMUsers(ctx context.Context, q Q, tenant string, f SCIMUserFilter, start, count int) (out []SCIMUser, total int, err error) {
	where, args := `m.tenant_id = ?`, []any{tenant}
	switch {
	case f.EmailKey != "":
		where += ` AND m.user_id IN (SELECT e.user_id FROM user_emails e WHERE e.email_key = ? AND ` + scimHeld + `)`
		args = append(args, f.EmailKey)
	case f.ExternalID != "":
		where += ` AND su.external_id = ?`
		args = append(args, f.ExternalID)
	case f.ID != "":
		where += ` AND m.user_id = ?`
		args = append(args, f.ID)
	}
	if err = q.QueryRow(ctx, `SELECT COUNT(*) `+scimUserFrom+` WHERE `+where, args...).Scan(&total); err != nil || count <= 0 {
		return nil, total, err
	}
	rows, err := q.Query(ctx, `SELECT `+scimUserCols+` `+scimUserFrom+` WHERE `+where+` ORDER BY m.user_id LIMIT ? OFFSET ?`,
		append(slices.Clone(args), count, max(start-1, 0))...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out = []SCIMUser{}
	for rows.Next() {
		u, err := scanSCIMUser(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *u)
	}
	return out, total, rows.Err()
}

// SCIMUserOfAddress finds the person of the tenant who holds the address
// verified (any of their addresses, by its key); ErrNotFound when there is none.
func SCIMUserOfAddress(ctx context.Context, q Q, tenant, key string) (*SCIMUser, error) {
	l, _, err := ListSCIMUsers(ctx, q, tenant, SCIMUserFilter{EmailKey: key}, 1, 1)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0], nil
}

// SCIMExternalTaken says whether another person of the tenant is kept under
// the externalId.
func SCIMExternalTaken(ctx context.Context, q Q, tenant, external, except string) (bool, error) {
	if external == "" {
		return false, nil
	}
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM scim_users WHERE tenant_id = ? AND external_id = ? AND user_id <> ?`, tenant, external, except).Scan(&n)
	return n > 0, err
}

// SaveSCIMUser writes what the client keeps of a person (its row is made when
// there is none). A unique violation on the externalId is the caller's 409.
func SaveSCIMUser(ctx context.Context, q Q, tenant, user, external, userName, nameSet string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO scim_users(tenant_id, user_id, external_id, user_name, name_set, created, updated) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, user_id) DO UPDATE SET external_id = excluded.external_id, user_name = excluded.user_name, name_set = excluded.name_set, updated = excluded.updated`,
		tenant, user, external, userName, nameSet, ms(now), ms(now))
	return err
}

// MarkSCIMSuspended records that SCIM suspended the membership (its row is made
// when there is none): SCIM may lift this suspension. Any change of the
// membership to active clears it.
func MarkSCIMSuspended(ctx context.Context, q Q, tenant, user string, now time.Time) error {
	// Only while the membership is still suspended: one made active again since
	// (by an administrator, between SCIM's suspension and this) is left unmarked.
	_, err := q.Exec(ctx, `INSERT INTO scim_users(tenant_id, user_id, suspended, created, updated)
		SELECT ?, ?, 1, ?, ? WHERE EXISTS (SELECT 1 FROM tenant_members WHERE tenant_id = ? AND user_id = ? AND state = '`+MemberSuspended+`')
		ON CONFLICT (tenant_id, user_id) DO UPDATE SET suspended = 1`, tenant, user, ms(now), ms(now), tenant, user)
	return err
}

// SetSCIMName changes the account's display name, and only while it is still
// the one SCIM wrote (nameWas): a person who changed their name keeps theirs.
// It reports whether the account's name was changed.
func SetSCIMName(ctx context.Context, q Q, user, nameWas, name string) (bool, error) {
	if nameWas == "" || name == "" || name == nameWas {
		return false, nil
	}
	res, err := q.Exec(ctx, `UPDATE users SET name = ?, name_key = ? WHERE id = ? AND name = ?`, name, FoldName(name), user, nameWas)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	_, err = q.Exec(ctx, `UPDATE tenant_members SET name_key = ? WHERE user_id = ?`, FoldName(name), user)
	return true, err
}

// StartSCIMLang records that SCIM made the account with this language (its row
// is there already): from now on SCIM may change the language while it is
// still this one.
func StartSCIMLang(ctx context.Context, q Q, tenant, user, lang string) error {
	_, err := q.Exec(ctx, `UPDATE scim_users SET lang_set = ? WHERE tenant_id = ? AND user_id = ?`, lang, tenant, user)
	return err
}

// SetSCIMLang changes the account's language, and only on an account SCIM made
// while the language is still the one SCIM last wrote: a person who chose their
// own keeps it. It reports whether the language was changed.
func SetSCIMLang(ctx context.Context, q Q, tenant, user, lang string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE users SET lang = ? WHERE id = ? AND lang = (SELECT lang_set FROM scim_users WHERE tenant_id = ? AND user_id = ?)`, lang, user, tenant, user)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	_, err = q.Exec(ctx, `UPDATE scim_users SET lang_set = ? WHERE tenant_id = ? AND user_id = ?`, lang, tenant, user)
	return true, err
}

// EndSCIMCredentials ends what a suspended person held in the organisation
// alone: the tokens and OAuth grants bound to it (revoked and deleted, as
// leaving does, returned for the caller to tell the caches that hold them)
// and the sessions and sign-ins of apps that are for it only (made by its single
// sign-on by the domain rule). Their account, their spaces and their other organisations are
// untouched.
func EndSCIMCredentials(ctx context.Context, q Q, tenant, user string, now time.Time) (Removed, error) {
	var out Removed
	err := atomically(ctx, q, func(q Q) error {
		out = Removed{}
		var err error
		if out.Tokens, err = strCol(ctx, q, `SELECT id FROM api_tokens WHERE user_id = ? AND tenant_id = ? AND revoked = 0`, user, tenant); err != nil {
			return err
		}
		if out.Grants, err = strCol(ctx, q, `SELECT id FROM oauth_grants WHERE user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
			return err
		}
		if err := endTokens(ctx, q, now, CredSuspended, CopiesKeep, `user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
			return err
		}
		if len(out.Grants) > 0 {
			if _, err := q.Exec(ctx, `DELETE FROM oauth_grants WHERE user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
				return err
			}
		}
		// The devices before the sessions, in which order they are locked everywhere.
		if out.Devices, err = endScopedDevices(ctx, q, user, tenant, now); err != nil {
			return err
		}
		rows, err := q.Query(ctx, `SELECT id, proofs FROM sessions WHERE user_id = ?`+forUpdate(q), user)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, proofs string
			if err := rows.Scan(&id, &proofs); err != nil {
				rows.Close()
				return err
			}
			if decodeProofs(proofs)[DefaultTenantID].Only == tenant {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if err := EndSession(ctx, q, id, user, EndElsewhere, now); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// --- groups -------------------------------------------------------------------------

// SCIMProvider is the provider of the group memberships SCIM brings (the
// `provider` of group_members).
const SCIMProvider = "scim"

// SCIMGroup is a synced group an identity provider's client feeds.
type SCIMGroup struct {
	Group
	ExternalID string
	// Made: SCIM made the group (it is deleted with its resource when nothing
	// else uses it); otherwise it adopted one that was there.
	Made    bool
	Updated time.Time
}

const scimGroupSelect = `SELECT ` + groupCols + `, sg.external_id, sg.made, sg.updated FROM scim_groups sg JOIN groups g ON g.id = sg.group_id`

func scanSCIMGroup(sc interface{ Scan(...any) error }) (*SCIMGroup, error) {
	var g SCIMGroup
	var cr, up, sgUp, made int64
	if err := sc.Scan(&g.ID, &g.Name, &g.Description, &g.Source, &cr, &up, &g.TenantID, &g.People, &g.Admins, &g.Spaces, &g.ExternalID, &made, &sgUp); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	g.Created, g.Group.Updated, g.Updated = fromMS(cr), fromMS(up), fromMS(sgUp)
	g.Made = made != 0
	return &g, nil
}

// GetSCIMGroup reads a group the tenant's client feeds; ErrNotFound for any
// other group (a local one, one a sign-in feeds, another organisation's).
func GetSCIMGroup(ctx context.Context, q Q, tenant, id string) (*SCIMGroup, error) {
	return scanSCIMGroup(q.QueryRow(ctx, scimGroupSelect+` WHERE g.id = ? AND g.tenant_id = ?`, id, tenant))
}

// SCIMGroupFilter picks the groups of a list: one of the keys at most.
type SCIMGroupFilter struct {
	// Name: the group of this name (folded as group names are).
	Name       string
	ExternalID string
}

// ListSCIMGroups pages the groups the tenant's client feeds by id.
func ListSCIMGroups(ctx context.Context, q Q, tenant string, f SCIMGroupFilter, start, count int) (out []SCIMGroup, total int, err error) {
	where, args := `g.tenant_id = ?`, []any{tenant}
	switch {
	case f.Name != "":
		where += ` AND g.name_key = ?`
		args = append(args, FoldName(f.Name))
	case f.ExternalID != "":
		where += ` AND sg.external_id = ?`
		args = append(args, f.ExternalID)
	}
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM scim_groups sg JOIN groups g ON g.id = sg.group_id WHERE `+where, args...).Scan(&total); err != nil || count <= 0 {
		return nil, total, err
	}
	rows, err := q.Query(ctx, scimGroupSelect+` WHERE `+where+` ORDER BY g.id LIMIT ? OFFSET ?`, append(slices.Clone(args), count, max(start-1, 0))...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out = []SCIMGroup{}
	for rows.Next() {
		g, err := scanSCIMGroup(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *g)
	}
	return out, total, rows.Err()
}

// SCIMGroupByName finds the group of the tenant with the name, fed by SCIM or
// not: (group, fedBySCIM). ErrNotFound when the tenant has none.
func SCIMGroupByName(ctx context.Context, q Q, tenant, name string) (*Group, bool, error) {
	g, err := scanGroup(q.QueryRow(ctx, `SELECT `+groupCols+` FROM groups g WHERE g.tenant_id = ? AND g.name_key = ?`, tenant, FoldName(name)))
	if err != nil {
		return nil, false, err
	}
	var n int
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM scim_groups WHERE group_id = ?`, g.ID).Scan(&n)
	return g, n > 0, err
}

// SCIMFedGroups says which of the groups are fed by SCIM.
func SCIMFedGroups(ctx context.Context, q Q, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for i := 0; i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		got, err := strCol(ctx, q, `SELECT group_id FROM scim_groups WHERE group_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, id := range got {
			out[id] = true
		}
	}
	return out, nil
}

// LinkSCIMGroup makes a synced group one the client feeds.
func LinkSCIMGroup(ctx context.Context, q Q, group, external string, made bool, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO scim_groups(group_id, external_id, made, created, updated) VALUES (?, ?, ?, ?, ?)`,
		group, external, b2i(made), ms(now), ms(now))
	return err
}

// SetSCIMGroupExternal changes the externalId the client keeps for a group.
func SetSCIMGroupExternal(ctx context.Context, q Q, group, external string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE scim_groups SET external_id = ?, updated = ? WHERE group_id = ?`, external, ms(now), group)
	return oneRow(res, err)
}

// TouchSCIMGroup notes that the group's people or name changed.
func TouchSCIMGroup(ctx context.Context, q Q, group string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE scim_groups SET updated = ? WHERE group_id = ?`, ms(now), group)
	return err
}

// UnlinkSCIMGroup ends the feeding of a group: what SCIM brought goes, the
// group stays. It returns the people whose membership went.
func UnlinkSCIMGroup(ctx context.Context, q Q, group string) ([]string, error) {
	ids, err := strCol(ctx, q, `SELECT DISTINCT user_id FROM group_members WHERE group_id = ? AND provider = ?`, group, SCIMProvider)
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM group_members WHERE group_id = ? AND provider = ?`, group, SCIMProvider); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM scim_groups WHERE group_id = ?`, group); err != nil {
		return nil, err
	}
	return ids, nil
}

// SCIMGroupMember is a person SCIM put in a group.
type SCIMGroupMember struct{ UserID, Name string }

// SCIMGroupMembers lists the people SCIM put in the group, by id, at most limit.
func SCIMGroupMembers(ctx context.Context, q Q, group string, limit int) ([]SCIMGroupMember, error) {
	rows, err := q.Query(ctx, `SELECT u.id, u.name FROM group_members gm JOIN users u ON u.id = gm.user_id AND u.deleted_at IS NULL
		WHERE gm.group_id = ? AND gm.provider = ? ORDER BY u.id LIMIT ?`, group, SCIMProvider, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SCIMGroupMember{}
	for rows.Next() {
		var m SCIMGroupMember
		if err := rows.Scan(&m.UserID, &m.Name); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SCIMMembersOf says which of the people are in the tenant, in any state, have an address, and
// are not administrators of the server: the only ones SCIM puts in a group.
func SCIMMembersOf(ctx context.Context, q Q, tenant string, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for i := 0; i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := []any{tenant}
		for _, id := range chunk {
			args = append(args, id)
		}
		got, err := strCol(ctx, q, `SELECT m.user_id FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.site_admin = 0
			WHERE m.tenant_id = ? AND m.user_id IN (`+ph+`)
			AND EXISTS (SELECT 1 FROM user_emails e WHERE e.user_id = u.id AND `+scimHeld+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, id := range got {
			out[id] = true
		}
	}
	return out, nil
}

// SCIMSetGroupMembers adds and removes the people SCIM puts in a group, in the
// transaction the caller holds (the group and the people are locked by it).
// Only the memberships SCIM brought are touched: a person in the group by
// another way keeps that. A person in a group that owns a space is never a
// viewer (ErrViewerOwner, as adding by hand).
func SCIMSetGroupMembers(ctx context.Context, q Q, group string, add, remove []string, now time.Time) error {
	for _, id := range remove {
		if _, err := q.Exec(ctx, `DELETE FROM group_members WHERE group_id = ? AND user_id = ? AND provider = ?`, group, id, SCIMProvider); err != nil {
			return err
		}
	}
	if len(add) == 0 {
		return nil
	}
	var owns int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_groups WHERE group_id = ? AND role = 'owner'`, group).Scan(&owns); err != nil {
		return err
	}
	if owns > 0 {
		args := []any{group}
		for _, id := range add {
			args = append(args, id)
		}
		var viewers int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN groups g ON g.tenant_id = m.tenant_id WHERE g.id = ? AND m.role = 'viewer'
			AND m.user_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(add)), ",")+`)`, args...).Scan(&viewers); err != nil {
			return err
		}
		if viewers > 0 {
			return ErrViewerOwner
		}
	}
	for _, id := range add {
		// The person must have a membership of the group's tenant (in any state:
		// a suspended person keeps their places, and is back in them when
		// reinstated); the statement joins on it, so another tenant's person is
		// never put in.
		if _, err := q.Exec(ctx, `INSERT INTO group_members(group_id, user_id, provider, value, created)
			SELECT g.id, u.id, ?, '', ? FROM groups g JOIN tenant_members tm ON tm.tenant_id = g.tenant_id JOIN users u ON u.id = tm.user_id
			WHERE g.id = ? AND u.id = ? AND u.deleted_at IS NULL AND u.site_admin = 0 AND u.email <> '' ON CONFLICT DO NOTHING`, SCIMProvider, ms(now), group, id); err != nil {
			return err
		}
	}
	return nil
}

// SCIMGroupIsFed says whether the client feeds the group.
func SCIMGroupIsFed(ctx context.Context, q Q, group string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM scim_groups WHERE group_id = ?`, group).Scan(&n)
	return n > 0, err
}
