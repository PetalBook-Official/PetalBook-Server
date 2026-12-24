package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"petalbook.app/core/client/userstate"
)

// User is an account. The built-in user of single-user mode has the id "local".
type User struct {
	ID       string
	Username string
	Name     string
	Email    string
	// Role is the person's role in their personal home, the default tenant
	// (userSelect): a member, or administrator for a site administrator, unless
	// a row says otherwise. Roles in organisations are the memberships' and are
	// never read from the account. It is never written with the account
	// (SetRole).
	Role     string // "admin", "member" or "viewer"
	Disabled bool
	Created  time.Time
	// RemoteExempt: the storage policy does not ask the spaces this user owns
	// for a remote (milestone 3.1).
	RemoteExempt bool
	// EmailVerified: the address came from a provider that vouched for it, or an
	// administrator set or confirmed it (see EmailVerifiedBy for whether it
	// counts for merging a sign-in).
	EmailVerified bool
	// PasskeyRequired: this person must sign in with a passkey (set for them
	// alone; a requirement of their role is in the security settings).
	PasskeyRequired bool
	// SiteAdmin makes an administrator one of the whole server. An account has
	// no tenant of its own: its personal home is the default tenant, and the
	// organisations it is in are its memberships.
	SiteAdmin bool
	// AvatarVersion is the count of changes of the person's picture: positive
	// when they have one (it is the ?v= of its address), see HasAvatar.
	AvatarVersion int64
	// Lang is the person's language: a tag of the language registry, or ""
	// when it is not known yet.
	Lang string
	// Quota is the person's own limits as stored (users.quota, "" for none; see
	// package quota).
	Quota string
}

// HasAvatar says whether the person has a picture of their own.
func (u User) HasAvatar() bool { return u.AvatarVersion > 0 }

// LocalUserID is the built-in user of single-user mode.
const LocalUserID = userstate.LocalUserID

// userInsertCols are the columns InsertUser writes.
const userInsertCols = `id, username, name, email, disabled, created, email_verified, passkey_required, site_admin, remote_exempt, lang`

// userRoleSQL is the role of the account of table t (its alias, or "users") in
// its personal home, the default tenant: the membership row there when it has
// one (a suspended one gives none), otherwise an administrator of the whole
// server is an administrator and anyone else a member. One probe of the
// membership's primary key.
func userRoleSQL(t string) string {
	return `COALESCE((SELECT CASE WHEN m.state = 'active' THEN m.role ELSE '' END FROM tenant_members m WHERE m.tenant_id = '` + DefaultTenantID + `' AND m.user_id = ` + t + `.id),
		CASE WHEN ` + t + `.site_admin = 1 THEN 'admin' ELSE 'member' END)`
}

// siteAdminSQL is the condition that the account of table t administers the
// whole server: the flag, on an administrator.
func siteAdminSQL(t string) string {
	return `(` + t + `.site_admin = 1 AND ` + userRoleSQL(t) + ` = 'admin')`
}

// userSelect is the columns scanUser reads of the table t (its alias, or "users").
func userSelect(t string) string {
	return t + `.id, ` + t + `.username, ` + t + `.name, ` + t + `.email, ` + userRoleSQL(t) + `, ` + t + `.disabled, ` + t + `.created, ` +
		t + `.email_verified, ` + t + `.passkey_required, ` + t + `.site_admin, ` + t + `.remote_exempt, ` + t + `.avatar_version, ` + t + `.lang, ` + t + `.quota`
}

func scanUser(sc interface{ Scan(...any) error }) (*User, error) {
	var u User
	var disabled, created, verified, required, siteAdmin, exempt int64
	if err := sc.Scan(&u.ID, &u.Username, &u.Name, &u.Email, &u.Role, &disabled, &created, &verified, &required, &siteAdmin, &exempt, &u.AvatarVersion, &u.Lang, &u.Quota); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.Disabled, u.Created, u.EmailVerified, u.PasskeyRequired = disabled != 0, fromMS(created), verified != 0, required != 0
	u.SiteAdmin, u.RemoteExempt = siteAdmin != 0, exempt != 0
	return &u, nil
}

// GetUser returns the user with this id, or ErrNotFound; a user of a tenant
// outside the scope is not found.
func GetUser(ctx context.Context, q Q, sc Scope, id string) (*User, error) {
	cond, args := sc.person("id")
	return scanUser(q.QueryRow(ctx, `SELECT `+userSelect("users")+` FROM users WHERE id = ? AND deleted_at IS NULL AND `+cond, append([]any{id}, args...)...))
}

// GetUserAny is GetUser for a person who may be in the recycle bin or a
// tombstone: the recycle bin and the audit log are the only places that name one.
func GetUserAny(ctx context.Context, q Q, id string) (*User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userSelect("users")+` FROM users WHERE id = ?`, id))
}

// GetUserByUsername finds a user by the stored (lower case) username. A deleted
// person is not found (they cannot sign in, nor be added anywhere); their name
// stays taken, which the unique key on it decides.
func GetUserByUsername(ctx context.Context, q Q, username string) (*User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userSelect("users")+` FROM users WHERE username = ? AND deleted_at IS NULL`, username))
}

// HasUsers reports whether any account exists.
func HasUsers(ctx context.Context, q Q) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM users LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListUsers returns the users in the scope, oldest first.
func ListUsers(ctx context.Context, q Q, sc Scope) ([]User, error) {
	cond, args := sc.person("id")
	rows, err := q.Query(ctx, `SELECT `+userSelect("users")+` FROM users WHERE deleted_at IS NULL AND `+cond+` ORDER BY created, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// SearchUsers returns the users whose username or name contains query, ignoring
// case (both folded as FoldName folds, the name in users.name_key), oldest first; an empty query matches everyone. enabledOnly leaves out the
// disabled accounts before the limit counts. limit <= 0 means no limit.
func SearchUsers(ctx context.Context, q Q, d Dialect, sc Scope, query string, enabledOnly bool, limit int) ([]User, error) {
	conds := []string{`deleted_at IS NULL`}
	args := []any{}
	sCond, sArgs := sc.person("id")
	conds, args = append(conds, sCond), append(args, sArgs...)
	if query != "" {
		c, a := personMatches("", query)
		conds, args = append(conds, c), append(args, a...)
	}
	if enabledOnly {
		conds = append(conds, `disabled = 0`)
	}
	cond := ""
	if len(conds) > 0 {
		cond = ` WHERE ` + strings.Join(conds, ` AND `)
	}
	lim := ""
	if limit > 0 {
		lim = ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := q.Query(ctx, `SELECT `+userSelect("users")+` FROM users`+cond+` ORDER BY created, id`+lim, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// SetUserLang sets the person's language (a registry tag, or "").
func SetUserLang(ctx context.Context, q Q, id, lang string) error {
	res, err := q.Exec(ctx, `UPDATE users SET lang = ? WHERE id = ? AND deleted_at IS NULL`, lang, id)
	return oneRow(res, err)
}

// SetUserLangIfEmpty gives the person a language when they have none, and
// says whether it did.
func SetUserLangIfEmpty(ctx context.Context, q Q, id, lang string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE users SET lang = ? WHERE id = ? AND lang = '' AND deleted_at IS NULL`, lang, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetRemoteExempt sets whether the storage policy leaves this user's spaces out.
func SetRemoteExempt(ctx context.Context, q Q, id string, exempt bool) error {
	res, err := q.Exec(ctx, `UPDATE users SET remote_exempt = ? WHERE id = ?`, b2i(exempt), id)
	return oneRow(res, err)
}

// SetPasskeyRequired sets whether this person must use a passkey.
func SetPasskeyRequired(ctx context.Context, q Q, id string, required bool) error {
	res, err := q.Exec(ctx, `UPDATE users SET passkey_required = ? WHERE id = ?`, b2i(required), id)
	return oneRow(res, err)
}

// personMatches is the condition that the person (users row with the alias
// prefix, "" or "u.") has query in their username or name, ignoring case: the
// query is folded as FoldName folds and compared with the username (stored in
// lower case) and users.name_key (the folded name), so both databases find the
// same people and no function runs per row.
func personMatches(alias, query string) (string, []any) {
	pat := "%" + likeEscape(FoldName(query)) + "%"
	return `(` + alias + `username LIKE ? ESCAPE '\' OR ` + alias + `name_key LIKE ? ESCAPE '\')`, []any{pat, pat}
}

// CountEnabledPasswordAdmins counts the enabled site administrators who have a
// password.
func CountEnabledPasswordAdmins(ctx context.Context, q Q) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM users u JOIN passwords p ON p.user_id = u.id WHERE u.deleted_at IS NULL AND `+siteAdminSQL("u")+` AND u.disabled = 0`).Scan(&n)
	return
}

// SetRole changes a user's role in their personal home, the default tenant: the
// role of their membership there. A person has a row only for a role other than
// the one they have without one (HomeRoleIsImplicit), so the row is written or
// dropped as the role needs. A role in an organisation is the membership's
// (SetMembershipRole). (A site administrator is an administrator with the
// flag: the callers that demote one clear the flag too, see SetSiteAdmin.)
//
// A role set by a person is no longer one the identity provider gave
// (role_source), so a sign-in never takes it back.
func SetRole(ctx context.Context, q Q, id, role string) error {
	if !memberRoles[role] {
		return fmt.Errorf("%w: no role %q", ErrInvalidMembership, role)
	}
	return atomically(ctx, q, func(q Q) error {
		site, err := accountIsSite(ctx, q, id)
		if err != nil {
			return err
		}
		return setHomeRole(ctx, q, id, role, site)
	})
}

// accountIsSite is whether a live account administers the server, or
// ErrNotFound.
func accountIsSite(ctx context.Context, q Q, id string) (site bool, err error) {
	var s int64
	err = q.QueryRow(ctx, `SELECT site_admin FROM users WHERE id = ? AND deleted_at IS NULL`, id).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return s != 0, err
}

// setHomeRole writes the role of a person of the default tenant: no row when it
// is the one they have without (a member, or a site administrator as an
// administrator), the row otherwise.
func setHomeRole(ctx context.Context, q Q, id, role string, site bool) error {
	if HomeRoleIsImplicit(DefaultTenantID, role, site) {
		_, err := q.Exec(ctx, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, DefaultTenantID, id)
		return err
	}
	res, err := q.Exec(ctx, `UPDATE tenant_members SET role = ?, role_source = '', emergency = 0 WHERE tenant_id = ? AND user_id = ?`, role, DefaultTenantID, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = q.Exec(ctx, `INSERT INTO tenant_members(`+memberCols+`)
		SELECT ?, u.id, ?, '', ?, 'active', 0, ?, u.name_key FROM users u WHERE u.id = ? AND u.deleted_at IS NULL`, DefaultTenantID, role, ViaAdmin, ms(time.Now()), id)
	return err
}

// RoleSource says who gave a person's role in a tenant: "" for a person, or
// what IdPRoleSource makes for the tenant's own identity provider (the
// membership's role_source). ErrNotFound when they are not in it.
func RoleSource(ctx context.Context, q Q, tenant, id string) (string, error) {
	var src string
	err := q.QueryRow(ctx, `SELECT m.role_source FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL
		WHERE m.tenant_id = ? AND m.user_id = ?`, tenant, id).Scan(&src)
	if errors.Is(err, sql.ErrNoRows) {
		if tenant == DefaultTenantID {
			return "", nil // the personal home's implicit role is nobody's gift
		}
		return "", ErrNotFound
	}
	return src, err
}

// IdPRoleSource is the role_source of an administrator role the identity
// provider with this id gave to a person who held role before: only a sign-in
// through that provider takes it back, and gives them role again.
func IdPRoleSource(providerID, role string) string { return "idp:" + providerID + ":" + role }

// ParseIdPRoleSource reads a role_source made by IdPRoleSource: the provider
// and the role to give back; false for any other (a role a person gave).
func ParseIdPRoleSource(src string) (providerID, role string, ok bool) {
	rest, found := strings.CutPrefix(src, "idp:")
	if !found {
		return "", "", false
	}
	providerID, role, found = strings.Cut(rest, ":")
	return providerID, role, found && providerID != "" && role != ""
}

// UsersWithRoleSource lists the people whose membership's role_source starts
// with prefix (the ones a provider gave a role to: "idp:<provider id>:"), by
// id.
func UsersWithRoleSource(ctx context.Context, q Q, prefix string) ([]string, error) {
	return strCol(ctx, q, `SELECT DISTINCT m.user_id FROM tenant_members m JOIN users u ON u.id = m.user_id
		WHERE u.deleted_at IS NULL AND substr(m.role_source, 1, ?) = ? ORDER BY m.user_id`, len(prefix), prefix)
}

// SetRoleFromIdP changes an account's role as the identity provider's, and
// records who gave it (source: IdPRoleSource, or "" when the role is given
// back). It changes only a membership that is still as the caller read it
// (fromRole and fromSource), and never a site administrator's: a change made
// meanwhile by a person wins and the answer is ErrNotFound. Only the provider's
// own tenant is touched, and it has one only when it is not the default.
func SetRoleFromIdP(ctx context.Context, q Q, tenant, id, fromRole, fromSource, role, source string) error {
	if !memberRoles[role] {
		return fmt.Errorf("%w: no role %q", ErrInvalidMembership, role)
	}
	res, err := q.Exec(ctx, `UPDATE tenant_members SET role = ?, role_source = ?, emergency = CASE WHEN ? = 'admin' THEN emergency ELSE 0 END
		WHERE user_id = ? AND role = ? AND role_source = ? AND tenant_id = ? AND tenant_id <> ?
		AND EXISTS (SELECT 1 FROM users WHERE id = ? AND site_admin = 0 AND deleted_at IS NULL)`,
		role, source, role, id, fromRole, fromSource, tenant, DefaultTenantID, id)
	return oneRow(res, err)
}

// SetSiteAdmin makes an administrator a site administrator or not; one who is
// no administrator cannot be made one (ErrNotFound). A person of the default
// tenant is an administrator of it without a row as a site administrator, and
// with one when they are not (they keep the role, as before the flag).
func SetSiteAdmin(ctx context.Context, q Q, id string, on bool) error {
	return atomically(ctx, q, func(q Q) error {
		var role string
		var site int64
		err := q.QueryRow(ctx, `SELECT u.site_admin, `+userRoleSQL("u")+` FROM users u WHERE u.id = ?`, id).Scan(&site, &role)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if on && role != "admin" {
			return ErrNotFound
		}
		if _, err := q.Exec(ctx, `UPDATE users SET site_admin = ? WHERE id = ?`, b2i(on), id); err != nil {
			return err
		}
		if on == (site != 0) {
			return nil
		}
		if on { // an administrator of the default tenant is one without a row
			return setHomeRole(ctx, q, id, "admin", true)
		}
		return setHomeRole(ctx, q, id, role, false)
	})
}

// SetDisabled disables or enables a user. Enabling one ends a deletion of them
// that did not finish: its record (users.delete_pending) is dropped, so that a
// later deletion starts afresh.
func SetDisabled(ctx context.Context, q Q, id string, disabled bool) error {
	res, err := q.Exec(ctx, `UPDATE users SET disabled = ?, delete_pending = CASE WHEN ? = 1 THEN delete_pending ELSE '' END WHERE id = ?`, b2i(disabled), b2i(disabled), id)
	return oneRow(res, err)
}

// CountEnabledAdmins counts the site administrators who can sign in (enabled):
// the rule "keep one administrator" is about the server. A site administrator
// belongs to no organisation, so disabling one never takes one away.
func CountEnabledAdmins(ctx context.Context, q Q) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM users u WHERE u.deleted_at IS NULL AND `+siteAdminSQL("u")+` AND u.disabled = 0`).Scan(&n)
	return
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkFirstUser records, in the same transaction that creates the first
// account, that one exists. With strict the second caller fails with ErrExists
// even when two run at once: the primary key is the arbiter, not a count that
// both could read as zero.
func MarkFirstUser(ctx context.Context, q Q, strict bool, now time.Time) error {
	if strict {
		ok, err := HasUsers(ctx, q)
		if err != nil {
			return err
		}
		if ok {
			return ErrExists
		}
		if _, err := q.Exec(ctx, `INSERT INTO site_records(key, value, updated) VALUES ('first_user', ?, ?)`, now.UTC().Format(time.RFC3339), ms(now)); err != nil {
			if IsUnique(err) {
				return ErrExists
			}
			return err
		}
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO site_records(key, value, updated) VALUES ('first_user', ?, ?) ON CONFLICT (key) DO NOTHING`, now.UTC().Format(time.RFC3339), ms(now))
	return err
}

// --- passwords ---------------------------------------------------------------

// GetPasswordHash returns the encoded hash, or ErrNotFound when the user has no password.
func GetPasswordHash(ctx context.Context, q Q, userID string) (string, error) {
	var h string
	err := q.QueryRow(ctx, `SELECT hash FROM passwords WHERE user_id = ?`, userID).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return h, err
}

// PasswordInfo says when the password was set and when it last signed the
// person in (zero: never), or ErrNotFound when there is none.
func PasswordInfo(ctx context.Context, q Q, userID string) (set, lastUsed time.Time, err error) {
	var u, l int64
	err = q.QueryRow(ctx, `SELECT updated, last_used FROM passwords WHERE user_id = ?`, userID).Scan(&u, &l)
	if errors.Is(err, sql.ErrNoRows) {
		return set, lastUsed, ErrNotFound
	}
	if err != nil {
		return set, lastUsed, err
	}
	set = fromMS(u)
	if l != 0 {
		lastUsed = fromMS(l)
	}
	return set, lastUsed, nil
}

// TouchPassword records a sign-in with the password: one UPDATE per sign-in.
func TouchPassword(ctx context.Context, q Q, userID string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE passwords SET last_used = ? WHERE user_id = ?`, ms(at), userID)
	return err
}

// SetPasswordHash stores or replaces a user's password hash.
func SetPasswordHash(ctx context.Context, q Q, userID, hash string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO passwords(user_id, hash, updated, must_change) VALUES (?, ?, ?, 0)
		ON CONFLICT (user_id) DO UPDATE SET hash = excluded.hash, updated = excluded.updated, must_change = 0`, userID, hash, ms(now))
	return err
}

// SetTemporaryPassword stores a password an administrator chose: the person
// must replace it at the next sign-in (PasswordMustChange).
func SetTemporaryPassword(ctx context.Context, q Q, userID, hash string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO passwords(user_id, hash, updated, must_change) VALUES (?, ?, ?, 1)
		ON CONFLICT (user_id) DO UPDATE SET hash = excluded.hash, updated = excluded.updated, must_change = 1`, userID, hash, ms(now))
	return err
}

// RehashPassword replaces the hash of the same password by one with newer
// parameters; it changes nothing else, so a temporary password stays one.
func RehashPassword(ctx context.Context, q Q, userID, hash string) error {
	_, err := q.Exec(ctx, `UPDATE passwords SET hash = ? WHERE user_id = ?`, hash, userID)
	return err
}

// PasswordMustChange says whether the person's password is a temporary one.
func PasswordMustChange(ctx context.Context, q Q, userID string) (bool, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT must_change FROM passwords WHERE user_id = ?`, userID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return n != 0, err
}

// ChangeUsername is a person changing their own username, at most once in
// every: the first change of the one the server made is not counted. The time
// is checked in the statement that writes it, so two changes at once are one.
// The same change sent twice is counted once. next is zero when the username is
// the one asked for, else when it may be changed. The unique key on
// usernames refuses one that is taken (IsUnique).
func ChangeUsername(ctx context.Context, q Q, userID, username string, every time.Duration, now time.Time) (next time.Time, err error) {
	res, err := q.Exec(ctx, `UPDATE users SET username = ?, username_changed = CASE WHEN username_changed IS NULL THEN 0 ELSE CAST(? AS BIGINT) END
		WHERE id = ? AND deleted_at IS NULL AND username <> ? AND (username_changed IS NULL OR username_changed <= ?)`, username, ms(now), userID, username, ms(now.Add(-every)))
	if err != nil {
		return time.Time{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return time.Time{}, err
	}
	var has string
	var at sql.NullInt64
	err = q.QueryRow(ctx, `SELECT username, username_changed FROM users WHERE id = ? AND deleted_at IS NULL`, userID).Scan(&has, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNotFound
	} else if err != nil {
		return time.Time{}, err
	}
	if has == username {
		return time.Time{}, nil
	}
	return fromMS(at.Int64).Add(every), nil
}

// HoldUsername starts a person's time between two changes at now, as if they
// had just changed it (their profile was cleared).
func HoldUsername(ctx context.Context, q Q, userID string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE users SET username_changed = ? WHERE id = ? AND deleted_at IS NULL`, ms(now), userID)
	return oneRow(res, err)
}

// SetUsername renames an account as its administrator, at any time: the
// person's own time between two changes stays as it was. The unique key on
// usernames refuses one that is taken (IsUnique).
func SetUsername(ctx context.Context, q Q, userID, username string) error {
	res, err := q.Exec(ctx, `UPDATE users SET username = ? WHERE id = ? AND deleted_at IS NULL`, username, userID)
	return oneRow(res, err)
}
