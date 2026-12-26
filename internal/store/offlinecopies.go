package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Offline copies: which device of whom keeps which space to read without a
// network, and what the end of a credential says of those copies (Core's
// docs/design/milestones/server-spaces-offline.md, 3.6, 3.7 and 5.3).

// What becomes of the copies made with a credential that ended. The strongest
// value wins: a later ending raises it and never lowers it.
const (
	CopiesKeep    = "keep"    // read-only until the account is connected again
	CopiesRelease = "release" // deleted when nothing in them is unsent
	CopiesRemove  = "remove"  // deleted with what is unsent
)

// Why a credential ended (api_tokens.end_reason, credential_ends.reason).
const (
	CredExpired        = "expired"
	CredRevoked        = "revoked"
	CredLeft           = "left_organization"
	CredMerged         = "organization_merged"
	CredSuspended      = "membership_suspended"
	CredTenantDeleted  = "organization_deleted"
	CredAccountDeleted = "account_deleted"
)

// LostMembership is the one value of OfflineCopy.Lost: the organization of the
// space ended the person's membership.
const LostMembership = "membership"

// How long the answers about copies are kept: that of an ended credential after
// its row is gone, longer when it asks for a removal, and a copy whose device was
// not heard of again.
const (
	endsKept     = 90 * 24 * time.Hour
	removalsKept = 400 * 24 * time.Hour
)

// ErrCopyRemoved: an administrator asked for the removal of this copy, and has
// not allowed it again.
var ErrCopyRemoved = errors.New("the removal of this copy was asked for")

// weaker is the condition that the value of column is weaker than copies.
func weaker(column, copies string) string {
	switch copies {
	case CopiesRemove:
		return column + ` <> 'remove'`
	case CopiesRelease:
		return column + ` NOT IN ('release', 'remove')`
	}
	return column + ` = ''`
}

// endTokens ends the tokens that cond selects, and is the only statement that
// does: it revokes those that are not, and says why and what becomes of the
// copies on every one of them, also on those that had ended, unless they say
// something stronger already.
func endTokens(ctx context.Context, q Q, now time.Time, reason, copies, cond string, args ...any) error {
	w := weaker("end_copies", copies)
	_, err := q.Exec(ctx, `UPDATE api_tokens SET revoked = CASE WHEN revoked = 0 THEN ? ELSE revoked END,
		end_reason = CASE WHEN `+w+` THEN ? ELSE end_reason END, end_copies = CASE WHEN `+w+` THEN ? ELSE end_copies END
		WHERE (`+cond+`) AND (revoked = 0 OR `+w+`)`, append([]any{ms(now), reason, copies}, args...)...)
	return err
}

// keepEnds writes down what the refusal of the tokens that cond selects says,
// before the caller deletes their rows in the same transaction.
func keepEnds(ctx context.Context, q Q, now time.Time, cond string, args ...any) error {
	_, err := q.Exec(ctx, `INSERT INTO credential_ends(hash, credential, user_id, tenant_id, reason, copies, ended, until)
		SELECT hash, id, user_id, tenant_id, CASE WHEN end_reason = '' THEN '`+CredExpired+`' ELSE end_reason END,
			CASE WHEN end_copies = '' THEN '`+CopiesKeep+`' ELSE end_copies END, CASE WHEN revoked > 0 THEN revoked ELSE expires END,
			CASE WHEN end_copies = '`+CopiesRemove+`' THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END
		FROM api_tokens WHERE (`+cond+`) ON CONFLICT (hash) DO NOTHING`,
		append([]any{ms(now.Add(removalsKept)), ms(now.Add(endsKept))}, args...)...)
	return err
}

// raiseEnds raises what is said of tokens whose rows are gone already.
func raiseEnds(ctx context.Context, q Q, now time.Time, reason, copies, cond string, args ...any) error {
	until := now.Add(endsKept)
	if copies == CopiesRemove {
		until = now.Add(removalsKept)
	}
	_, err := q.Exec(ctx, `UPDATE credential_ends SET reason = ?, copies = ?, until = CASE WHEN until < ? THEN ? ELSE until END
		WHERE (`+cond+`) AND `+weaker("copies", copies), append([]any{reason, copies, ms(until), ms(until)}, args...)...)
	return err
}

// CredentialEnd is a token whose row is gone.
type CredentialEnd struct {
	Credential, UserID, TenantID, Reason, Copies string
	Ended                                        time.Time
}

// GetCredentialEnd finds one by the SHA-256 of the secret (hex). ErrNotFound
// when there is none.
func GetCredentialEnd(ctx context.Context, q Q, hash string) (*CredentialEnd, error) {
	var e CredentialEnd
	var ended int64
	if err := q.QueryRow(ctx, `SELECT credential, user_id, tenant_id, reason, copies, ended FROM credential_ends WHERE hash = ?`, hash).
		Scan(&e.Credential, &e.UserID, &e.TenantID, &e.Reason, &e.Copies, &ended); err != nil {
		return nil, mapNoRows(err)
	}
	e.Ended = fromMS(ended)
	return &e, nil
}

// OfflineCopy is a row of offline_copies.
type OfflineCopy struct {
	UserID, SpaceID, Install   string
	TenantID                   string // the space's
	Personal                   bool
	Kind, Credential           string // what it was last registered with
	DeviceName                 string
	Created, Seen, LastFetch   time.Time
	Unsent                     int64
	UnsentAt                   time.Time
	RemovalAsked, RemovalEnded time.Time // zero: not asked for, not confirmed
	RemovalBy                  string
	Lost                       string // "" or LostMembership
}

const offlineCols = `user_id, space_id, install, tenant_id, personal, credential_kind, credential, device_name, created, seen, last_fetch, unsent, unsent_at, removal_asked, removal_done, removal_by, lost`

func scanOffline(rows *sql.Rows, more ...any) (OfflineCopy, error) {
	var c OfflineCopy
	var personal, created, seen, fetch, unsentAt, asked, done int64
	err := rows.Scan(append([]any{&c.UserID, &c.SpaceID, &c.Install, &c.TenantID, &personal, &c.Kind, &c.Credential, &c.DeviceName, &created, &seen, &fetch, &c.Unsent, &unsentAt, &asked, &done, &c.RemovalBy, &c.Lost}, more...)...)
	c.Personal, c.Created, c.Seen, c.LastFetch, c.UnsentAt = personal != 0, fromMS(created), fromMS(seen), msOrZero(fetch), msOrZero(unsentAt)
	c.RemovalAsked, c.RemovalEnded = msOrZero(asked), msOrZero(done)
	return c, err
}

func offlineRows(ctx context.Context, q Q, query string, args ...any) ([]OfflineCopy, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OfflineCopy
	for rows.Next() {
		c, err := scanOffline(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

func withStrings(args []any, ids []string) []any {
	for _, id := range ids {
		args = append(args, id)
	}
	return args
}

// OfflineCopiesIn lists the copies a person has, or had, of the spaces, on every
// device: one range of the primary key for each space.
func OfflineCopiesIn(ctx context.Context, q Q, user string, spaces []string) ([]OfflineCopy, error) {
	if len(spaces) == 0 {
		return nil, nil
	}
	return offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE user_id = ? AND space_id IN (`+placeholders(len(spaces))+`)`, withStrings([]any{user}, spaces)...)
}

// OfflineCopiesOf lists all copies of a person.
func OfflineCopiesOf(ctx context.Context, q Q, user string) ([]OfflineCopy, error) {
	return offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE user_id = ? ORDER BY space_id, install`, user)
}

// PutOfflineCopy says that a device keeps a copy: added when it did not before.
// Sent again with nothing new it writes nothing (but for Seen, once a day). A
// copy whose removal was asked for is refused (ErrCopyRemoved), in the same
// statement that writes, so that no removal slips in between.
func PutOfflineCopy(ctx context.Context, q Q, c OfflineCopy, now time.Time) (added bool, err error) {
	for range 2 { // again when the row came between the two statements
		var tenant, kind, cred, name, lost string
		var personal, seen, asked int64
		err = q.QueryRow(ctx, `SELECT tenant_id, personal, credential_kind, credential, device_name, seen, removal_asked, lost FROM offline_copies WHERE user_id = ? AND space_id = ? AND install = ?`,
			c.UserID, c.SpaceID, c.Install).Scan(&tenant, &personal, &kind, &cred, &name, &seen, &asked, &lost)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			res, err := q.Exec(ctx, `INSERT INTO offline_copies(user_id, space_id, install, tenant_id, personal, credential_kind, credential, device_name, created, seen)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (user_id, space_id, install) DO NOTHING`,
				c.UserID, c.SpaceID, c.Install, c.TenantID, b2i(c.Personal), c.Kind, c.Credential, c.DeviceName, ms(now), ms(now))
			if err != nil {
				return false, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				return true, nil
			}
			continue
		case err != nil:
			return false, err
		case asked != 0:
			return false, ErrCopyRemoved
		case tenant == c.TenantID && (personal != 0) == c.Personal && kind == c.Kind && cred == c.Credential && name == c.DeviceName && lost == "" && now.Sub(fromMS(seen)) < OfflineSeenEvery:
			return false, nil
		}
		res, err := q.Exec(ctx, `UPDATE offline_copies SET tenant_id = ?, personal = ?, credential_kind = ?, credential = ?, device_name = ?, seen = ?, lost = '', lost_at = 0
			WHERE user_id = ? AND space_id = ? AND install = ? AND removal_asked = 0`,
			c.TenantID, b2i(c.Personal), c.Kind, c.Credential, c.DeviceName, ms(now), c.UserID, c.SpaceID, c.Install)
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return false, nil
		}
	}
	return false, ErrCopyRemoved
}

// OfflineSeenEvery is how often it is written down that a device was heard of.
const OfflineSeenEvery = 24 * time.Hour

// DropOfflineCopy says that a device keeps a copy no more, and gives the row that
// went (nil when there was none). One whose removal was asked for stays, and is
// confirmed: the removal goes on holding.
func DropOfflineCopy(ctx context.Context, q Q, user, space, install string, now time.Time) (*OfflineCopy, error) {
	var out *OfflineCopy
	err := atomically(ctx, q, func(q Q) error {
		out = nil
		had, err := offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE user_id = ? AND space_id = ? AND install = ?`+forUpdate(q), user, space, install)
		if err != nil || len(had) == 0 {
			return err
		}
		c := had[0]
		if !c.RemovalAsked.IsZero() {
			if !c.RemovalEnded.IsZero() {
				return nil
			}
			out = &c
			_, err = q.Exec(ctx, `UPDATE offline_copies SET removal_done = ?, unsent = 0 WHERE user_id = ? AND space_id = ? AND install = ?`, ms(now), user, space, install)
			return err
		}
		out = &c
		_, err = q.Exec(ctx, `DELETE FROM offline_copies WHERE user_id = ? AND space_id = ? AND install = ?`, user, space, install)
		return err
	})
	return out, err
}

// dropSignedOutCopies is DropOfflineCopy for all the copies last registered with the
// sign-in of an app that signed itself out, and gives the rows as they were: one index
// range, and nothing is written when there is none.
func dropSignedOutCopies(ctx context.Context, q Q, device string, now time.Time) ([]OfflineCopy, error) {
	const cond = `credential_kind = 'app' AND credential = ? AND removal_done = 0`
	out, err := offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE `+cond+` ORDER BY space_id, install`+forUpdate(q), device)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM offline_copies WHERE `+cond+` AND removal_asked = 0`, device); err != nil {
		return nil, err
	}
	_, err = q.Exec(ctx, `UPDATE offline_copies SET removal_done = ?, unsent = 0 WHERE `+cond, ms(now), device)
	return out, err
}

// ConfirmOfflineRemovals writes down that the copies of the spaces (of all, when
// all is set) are gone from a device, and gives those it was asked to remove and
// had not confirmed. Any other is left as it is: a device confirms only what it was
// asked for.
func ConfirmOfflineRemovals(ctx context.Context, q Q, user, install string, spaces []string, all bool, now time.Time) ([]OfflineCopy, error) {
	if !all && len(spaces) == 0 {
		return nil, nil
	}
	cond, args := `user_id = ? AND install = ? AND removal_asked > 0 AND removal_done = 0`, []any{user, install}
	if !all {
		cond, args = cond+` AND space_id IN (`+placeholders(len(spaces))+`)`, withStrings(args, spaces)
	}
	var out []OfflineCopy
	err := atomically(ctx, q, func(q Q) (err error) {
		if out, err = offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE `+cond+` ORDER BY space_id`+forUpdate(q), args...); err != nil || len(out) == 0 {
			return err
		}
		_, err = q.Exec(ctx, `UPDATE offline_copies SET removal_done = ?, unsent = 0 WHERE `+cond, append([]any{ms(now)}, args...)...)
		return err
	})
	return out, err
}

// PendingOfflineRemovals are the spaces whose copy, last registered with the
// credential, is to be removed and is not yet. A credential that several devices
// use says so only of a space that all of them are to remove: a credential does not
// say which device is asking (PendingOfflineRemovalsOf is for one that says it).
func PendingOfflineRemovals(ctx context.Context, q Q, kind, credential string) ([]string, error) {
	return strCol(ctx, q, `SELECT space_id FROM offline_copies WHERE credential_kind = ? AND credential = ? `+allRemoved, kind, credential)
}

const allRemoved = `GROUP BY space_id
	HAVING MIN(CASE WHEN removal_asked > 0 THEN 1 ELSE 0 END) = 1 AND MIN(removal_done) = 0 ORDER BY space_id`

// PendingOfflineRemovalsOf are the spaces whose copy, of those a keeper has (CopyKeeper.Of),
// is to be removed and is not yet.
func PendingOfflineRemovalsOf(ctx context.Context, q Q, user string, k CopyKeeper) ([]string, error) {
	if k.Install == "" {
		return PendingOfflineRemovals(ctx, q, k.Kind, k.Credential)
	}
	return strCol(ctx, q, `SELECT space_id FROM offline_copies WHERE user_id = ? AND install = ? AND removal_asked > 0 AND removal_done = 0
		UNION SELECT space_id FROM offline_copies WHERE credential_kind = ? AND credential = ?
			AND space_id NOT IN (SELECT space_id FROM offline_copies WHERE user_id = ? AND install = ?) `+allRemoved,
		user, k.Install, k.Kind, k.Credential, user, k.Install)
}

// CopyKeeper is who asks about the copies of a person: the installation, when the
// request names it, and the credential.
type CopyKeeper struct{ Install, Kind, Credential string }

// Of are those of the person's copies of one space by which the keeper is judged: the one
// of its installation, whichever credential it had, and where it names none, or one that is
// not registered for the space, whatever was last registered with the credential. The id of
// an installation is taken as said, so an unknown one must not get round a removal.
func (k CopyKeeper) Of(rows []OfflineCopy) []OfflineCopy {
	var with []OfflineCopy
	for _, c := range rows {
		if k.Install != "" && c.Install == k.Install {
			return []OfflineCopy{c}
		}
		if c.Kind == k.Kind && c.Credential == k.Credential {
			with = append(with, c)
		}
	}
	return with
}

// Removed says whether the keeper's copy of one space, of which rows are the person's
// copies, is to be removed, confirmed or not. PendingOfflineRemovalsOf has the same rule.
func (k CopyKeeper) Removed(rows []OfflineCopy) bool {
	mine := k.Of(rows)
	for _, c := range mine {
		if c.RemovalAsked.IsZero() {
			return false
		}
	}
	return len(mine) > 0
}

// Has says whether a copy is surely the keeper's, for what is written of it: nothing is
// written of the copy of another installation than the one that is named.
func (k CopyKeeper) Has(c OfflineCopy) bool {
	if k.Install != "" {
		return c.Install == k.Install
	}
	return c.Kind == k.Kind && c.Credential == k.Credential
}

// OfflineCopyRemoved is CopyKeeper.Removed of a space.
func OfflineCopyRemoved(ctx context.Context, q Q, user, space string, k CopyKeeper) (bool, error) {
	rows, err := OfflineCopiesIn(ctx, q, user, []string{space})
	return k.Removed(rows), err
}

// OfflineReport is what a device says of one of its copies.
type OfflineReport struct {
	SpaceID, Install string
	Unsent           int64
	// Reached: the person has access to the space, so that it is not lost.
	Reached bool
}

// ReportOffline writes what devices reported of a person's copies.
func ReportOffline(ctx context.Context, q Q, user string, reports []OfflineReport, now time.Time) error {
	for _, r := range reports {
		if _, err := q.Exec(ctx, `UPDATE offline_copies SET unsent = ?, unsent_at = ?, seen = ?, lost = CASE WHEN ? = 1 THEN '' ELSE lost END WHERE user_id = ? AND space_id = ? AND install = ?`,
			r.Unsent, ms(now), ms(now), b2i(r.Reached), user, r.SpaceID, r.Install); err != nil {
			return err
		}
	}
	return nil
}

// OfflineFetched notes that a keeper took in what changed in a space, on the copies that
// are its own (CopyKeeper.Has).
func OfflineFetched(ctx context.Context, q Q, user, space string, k CopyKeeper, now time.Time) error {
	cond, args := `install = ?`, []any{k.Install}
	if k.Install == "" {
		cond, args = `credential_kind = ? AND credential = ?`, []any{k.Kind, k.Credential}
	}
	_, err := q.Exec(ctx, `UPDATE offline_copies SET last_fetch = ? WHERE user_id = ? AND space_id = ? AND last_fetch < ? AND `+cond,
		append([]any{ms(now), user, space, ms(now)}, args...)...)
	return err
}

// CountOfflineCopies counts a person's copies on all devices.
func CountOfflineCopies(ctx context.Context, q Q, user string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM offline_copies WHERE user_id = ?`, user).Scan(&n)
	return n, err
}

// CopySize is what a copy of a space takes: its text and its attachments, and the
// rest of what the server keeps of it.
type CopySize struct{ Text, Attachments, History int64 }

// CopySizes are the measured sizes of the spaces, by id; one that was never measured
// is not in it.
func CopySizes(ctx context.Context, q Q, ids []string) (map[string]CopySize, error) {
	out := map[string]CopySize{}
	for len(ids) > 0 {
		n := min(len(ids), sizesChunk)
		rows, err := q.Query(ctx, `SELECT s.id, s.usage_bytes, s.usage_assets, s.asset_size, COALESCE(s.size_bytes, 0) FROM spaces s JOIN space_measure m ON m.space_id = s.id AND m.measured_at IS NOT NULL
			WHERE s.id IN (`+placeholders(n)+`)`, withStrings(nil, ids[:n])...)
		if err != nil {
			return nil, err
		}
		ids = ids[n:]
		for rows.Next() {
			var id string
			var usage, assets, size, disk int64
			if err := rows.Scan(&id, &usage, &assets, &size, &disk); err != nil {
				rows.Close()
				return nil, err
			}
			z := CopySize{Text: max(0, usage-assets), Attachments: max(assets, size)}
			z.History = max(0, disk-z.Text-z.Attachments)
			out[id] = z
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// OfflineFilter selects copies for ListOfflineCopies.
type OfflineFilter struct {
	Tenant, User, Space string
	// After is where the page before ended: its last person, space and install.
	AfterUser, AfterSpace, AfterInstall string
	Limit                               int
}

// OfflineCopyRow is a copy with the names a list shows; SpaceName is "" when the
// space is gone.
type OfflineCopyRow struct {
	OfflineCopy
	Username, PersonName, SpaceName string
}

// ListOfflineCopies lists the copies of an organization's own spaces, never of a
// personal one.
func ListOfflineCopies(ctx context.Context, q Q, f OfflineFilter) ([]OfflineCopyRow, error) {
	cond, args := `c.tenant_id = ? AND c.personal = 0`, []any{f.Tenant}
	if f.User != "" {
		cond, args = cond+` AND c.user_id = ?`, append(args, f.User)
	}
	if f.Space != "" {
		cond, args = cond+` AND c.space_id = ?`, append(args, f.Space)
	}
	if f.AfterUser != "" {
		cond += ` AND (c.user_id > ? OR c.user_id = ? AND (c.space_id > ? OR c.space_id = ? AND c.install > ?))`
		args = append(args, f.AfterUser, f.AfterUser, f.AfterSpace, f.AfterSpace, f.AfterInstall)
	}
	rows, err := q.Query(ctx, `SELECT c.`+strings.ReplaceAll(offlineCols, ", ", ", c.")+`, COALESCE(u.username, ''), COALESCE(u.name, ''), COALESCE(s.name, '')
		FROM offline_copies c LEFT JOIN users u ON u.id = c.user_id LEFT JOIN spaces s ON s.id = c.space_id
		WHERE `+cond+` ORDER BY c.user_id, c.space_id, c.install LIMIT ?`, append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OfflineCopyRow
	for rows.Next() {
		var r OfflineCopyRow
		if r.OfflineCopy, err = scanOffline(rows, &r.Username, &r.PersonName, &r.SpaceName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AskOfflineRemoval asks for the removal of a device's copies of an organization's
// spaces, or allows them again, and gives the copies it changed. Personal spaces and
// those of other organizations are left out as ones that are not there.
func AskOfflineRemoval(ctx context.Context, q Q, tenant, user, install string, spaces []string, allow bool, by string, now time.Time) ([]OfflineCopy, error) {
	if len(spaces) == 0 {
		return nil, nil
	}
	is := `removal_asked = 0`
	if allow {
		is = `removal_asked > 0`
	}
	cond := `user_id = ? AND install = ? AND tenant_id = ? AND personal = 0 AND ` + is + ` AND space_id IN (` + placeholders(len(spaces)) + `)`
	args := withStrings([]any{user, install, tenant}, spaces)
	var out []OfflineCopy
	err := atomically(ctx, q, func(q Q) (err error) {
		if out, err = offlineRows(ctx, q, `SELECT `+offlineCols+` FROM offline_copies WHERE `+cond+` ORDER BY space_id`+forUpdate(q), args...); err != nil || len(out) == 0 {
			return err
		}
		if allow {
			// A copy that was confirmed gone is none any more; the device registers it when it makes it again.
			if _, err = q.Exec(ctx, `DELETE FROM offline_copies WHERE `+cond+` AND removal_done > 0`, args...); err != nil {
				return err
			}
			_, err = q.Exec(ctx, `UPDATE offline_copies SET removal_asked = 0, removal_by = '' WHERE `+cond, args...)
			return err
		}
		_, err = q.Exec(ctx, `UPDATE offline_copies SET removal_asked = ?, removal_by = ? WHERE `+cond, append([]any{ms(now), by}, args...)...)
		return err
	})
	return out, err
}

// setLost marks a person's copies of an organization's spaces as lost with the
// membership, and foundAgain takes that back.
func setLost(ctx context.Context, q Q, tenant, user string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE offline_copies SET lost = '`+LostMembership+`', lost_at = ? WHERE tenant_id = ? AND user_id = ? AND personal = 0`, ms(now), tenant, user)
	return err
}

func foundAgain(ctx context.Context, q Q, tenant, user string) error {
	_, err := q.Exec(ctx, `UPDATE offline_copies SET lost = '', lost_at = 0 WHERE tenant_id = ? AND user_id = ? AND lost <> ''`, tenant, user)
	return err
}

// offlineMoved takes the copies of a space to its new organization.
func offlineMoved(ctx context.Context, q Q, space, tenant string) error {
	_, err := q.Exec(ctx, `UPDATE offline_copies SET tenant_id = ? WHERE space_id = ?`, tenant, space)
	return err
}

// purgeOffline is what a purge of a person does here: every copy is to be removed,
// their credentials say so, also those whose rows are gone, and nothing names the
// person or their devices.
func purgeOffline(ctx context.Context, q Q, user string, now time.Time) error {
	if err := endTokens(ctx, q, now, CredAccountDeleted, CopiesRemove, `user_id = ?`, user); err != nil {
		return err
	}
	if err := keepEnds(ctx, q, now, `user_id = ?`, user); err != nil {
		return err
	}
	if err := raiseEnds(ctx, q, now, CredAccountDeleted, CopiesRemove, `user_id = ?`, user); err != nil {
		return err
	}
	if err := purgeAppDevices(ctx, q, user, now); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE offline_copies SET device_name = '', removal_asked = CASE WHEN removal_asked = 0 THEN ? ELSE removal_asked END WHERE user_id = ?`, ms(now), user)
	return err
}

// SweepOffline deletes what is not needed any more: copies whose device was not
// heard of for 400 days, but a removal only when the account or the space is gone
// for good, and what was kept of credentials whose time is over.
func SweepOffline(ctx context.Context, q Q, now time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM offline_copies WHERE seen < ? AND (removal_asked = 0 OR removal_asked < ? AND (
			NOT EXISTS (SELECT 1 FROM users u WHERE u.id = offline_copies.user_id AND u.username <> 'deleted-' || u.id)
			OR NOT EXISTS (SELECT 1 FROM spaces s WHERE s.id = offline_copies.space_id)))`,
		ms(now.Add(-removalsKept)), ms(now.Add(-removalsKept))); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM credential_ends WHERE until < ?
		AND NOT EXISTS (SELECT 1 FROM offline_copies c WHERE c.credential_kind = 'token' AND c.credential = credential_ends.credential AND c.removal_asked > 0 AND c.removal_done = 0)
		AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = credential_ends.user_id AND u.deleted_at IS NOT NULL AND u.recycle_item <> '')`, ms(now))
	return err
}
