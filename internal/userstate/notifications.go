package userstate

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// The notification centre (docs/design/decisions-2026-11-24.md, 3.10). One row is one thing that
// happened to one person; it says what (Kind), about what (Ref) and the facts
// (Payload, JSON). The sentence is the web app's, written in the person's
// language, so no prose is stored.

// The kinds of notification. A kind is reserved here before any code makes
// one, so the web app and the filters know its name; the server's registry
// (internal/store) says who writes each.
const (
	// NotifyProblems is the problems of a space the person can write in. It is
	// derived: no row, it is read from the index when the list is asked for.
	NotifyProblems = "problems"
	// NotifyInvite: the person was added to a space.
	NotifyInvite = "invite"
	// NotifyMention: someone mentioned the person. Reserved: there are no
	// mentions yet.
	NotifyMention = "mention"
	// NotifySync: the remote of a space the person owns stopped working, or
	// works again after it did not.
	NotifySync = "sync"
	// NotifyTodo: a reminder of the person's own (milestone 5.x). Reserved.
	NotifyTodo = "todo"
	// NotifySpaceTakenOver: an administrator took over a space the person
	// owned (payload {"space", "by", "reason"}; ref is the space).
	NotifySpaceTakenOver = "space_taken_over"
	// NotifySpaceTransferred: an administrator transferred a space the person
	// owned to someone else (payload as space_taken_over).
	NotifySpaceTransferred = "space_transferred"
	// NotifySpaceRefetched: the server's copy of a space that follows a remote
	// had lost its repository and was fetched again from the remote (payload
	// {"space", "ref", "files", "journalRecords"}; ref is the space). `ref` and
	// `files` say what was kept aside from what was left of the old copy, "" and 0
	// when nothing was. Sent to the space's active owners.
	NotifySpaceRefetched = "space_refetched"
	// NotifyAccountChanged: someone else changed how the person is known or
	// reached (payload {"fields": [name, username, email, emailVerified], "by"},
	// never the values).
	NotifyAccountChanged = "account_changed"
	// NotifyPasswordSet: an administrator gave the person a temporary password
	// (payload {"by"}).
	NotifyPasswordSet = "password_set"
	// NotifyEmailReleased: an address the person held unverified moved to the
	// account that proved it (payload {"email"}).
	NotifyEmailReleased = "email_released"
	// NotifyViewedAs: an administrator viewed the app as the person (payload
	// {"by", "reason", "until"}; ref is the view). Made by nothing while the
	// owner decides whether the person is told (api.notifyViewedPerson).
	NotifyViewedAs = "viewed_as"
	// NotifyLinkReauth: a linked account's tokens could not be renewed (the
	// grant was revoked or ended) and the person must authorise it again
	// (payload {"provider", "name", "login"}; ref is the provider). Written once
	// per link that stops working.
	NotifyLinkReauth = "link_reauth"
	// NotifyDomainLapsed: an email domain the person's organisation had
	// verified lapsed, its DNS record missing for seven days (payload
	// {"domain", "missingSince"}; ref is the domain's key). Sent to the
	// tenant's administrators.
	NotifyDomainLapsed = "domain_lapsed"
	// NotifyJoinRequested: someone asked to join the person's organisation by
	// the domain of their address (3.6 d5; payload {"username", "name",
	// "domain"}; ref is the request). Sent to the tenant's administrators.
	NotifyJoinRequested = "join_requested"
	// NotifyJoinApproved: the person's request to join an organisation was
	// approved, which made their account (payload {"tenant", "by"}).
	NotifyJoinApproved = "join_approved"
	// NotifyEmergencySignin: an emergency account of the person's organisation
	// was used to enter it while its single sign-on is required (payload
	// {"username", "name", "until"}; ref is the person who entered). Sent to
	// the organisation's other enabled administrators.
	NotifyEmergencySignin = "emergency_signin"
	// NotifyEmergencyUnready: the only ready emergency account of the person's
	// organisation, which requires single sign-on, can no longer be used (its
	// last passkey deleted, or the account disabled; payload {"username",
	// "name"}; ref is that person). Sent to the organisation's other enabled
	// administrators.
	NotifyEmergencyUnready = "emergency_unready"
	// NotifyEmergencyAction: someone in the person's organisation by emergency
	// access did what ends its one-hour limit in practice (payload {"username",
	// "name", "action": "sso_only_off" | "provider_disabled" |
	// "provider_deleted" | "sign_in_off"}; ref is that person). Sent to the organisation's other
	// enabled administrators.
	NotifyEmergencyAction = "emergency_action"
)

// NotifyKindNames is every kind, in the order the web app lists its filters
// (a test of internal/store holds the server's registry to it).
var NotifyKindNames = []string{
	NotifyProblems, NotifyInvite, NotifyMention, NotifySync, NotifyTodo, NotifySpaceTakenOver, NotifySpaceTransferred,
	NotifySpaceRefetched, NotifyAccountChanged, NotifyPasswordSet, NotifyEmailReleased, NotifyViewedAs, NotifyLinkReauth,
	NotifyDomainLapsed, NotifyJoinRequested, NotifyJoinApproved, NotifyEmergencySignin, NotifyEmergencyUnready, NotifyEmergencyAction,
}

// KnownNotifyKind says whether the registry has the kind.
func KnownNotifyKind(kind string) bool {
	for _, k := range NotifyKindNames {
		if k == kind {
			return true
		}
	}
	return false
}

// DefaultTenantID is the id of the personal home every person is in: the
// tenant of the rows that are the person's own, wherever they are.
const DefaultTenantID = "0000000000"

// Notification is one row.
type Notification struct {
	ID      string
	UserID  string
	Tenant  string
	Kind    string
	Ref     string
	Payload string // JSON object
	Created time.Time
	Read    bool
}

// NotifyFilter narrows a list.
type NotifyFilter struct {
	Kind       string // "" for every kind
	UnreadOnly bool
	Before     string // the id the previous page ended at ("" for the first page)
	Limit      int
}

// ListNotifications returns a person's rows, newest first, one more than Limit
// at most (the caller cuts it and reads the cursor off the last row it keeps).
// It is one range scan of notifications_user. tenantID is the caller's: a row
// of another tenant is never in the answer, whatever the user id; the rows of
// the person's account (the personal home's) are always theirs to read.
func ListNotifications(ctx context.Context, q Q, userID, tenantID string, f NotifyFilter) ([]Notification, error) {
	conds := []string{`user_id = ?`, `(tenant_id = ? OR tenant_id = '` + DefaultTenantID + `')`}
	args := []any{userID, tenantID}
	if f.Kind != "" {
		conds = append(conds, `kind = ?`)
		args = append(args, f.Kind)
	}
	if f.UnreadOnly {
		conds = append(conds, `read_at IS NULL`)
	}
	if f.Before != "" {
		conds = append(conds, `id < ?`)
		args = append(args, f.Before)
	}
	if f.Limit <= 0 || f.Limit > 100 {
		f.Limit = 30
	}
	args = append(args, f.Limit+1)
	rows, err := q.Query(ctx, `SELECT id, user_id, tenant_id, kind, ref, payload, created, read_at FROM notifications WHERE `+
		strings.Join(conds, ` AND `)+` ORDER BY id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		var created int64
		var read sql.NullInt64
		if err := rows.Scan(&n.ID, &n.UserID, &n.Tenant, &n.Kind, &n.Ref, &n.Payload, &created, &read); err != nil {
			return nil, err
		}
		n.Created, n.Read = fromMS(created), read.Valid
		out = append(out, n)
	}
	return out, rows.Err()
}

// UnreadCapped counts a person's unread rows, up to limit (the badge says
// "99+", so counting further is wasted work). It reads the partial index
// notifications_unread.
func UnreadCapped(ctx context.Context, q Q, userID, tenantID string, limit int) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM notifications WHERE user_id = ? AND (tenant_id = ? OR tenant_id = '`+DefaultTenantID+`') AND read_at IS NULL LIMIT ?) AS u`,
		userID, tenantID, limit).Scan(&n)
	return n, err
}

// MarkNotificationsRead marks the person's own rows with these ids as read and
// returns how many were unread before. Ids that are not theirs, or are read
// already, change nothing.
func MarkNotificationsRead(ctx context.Context, q Q, userID, tenantID string, ids []string, now time.Time) (int64, error) {
	var total int64
	for len(ids) > 0 {
		n := min(len(ids), 100)
		batch := ids[:n]
		ids = ids[n:]
		marks := strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
		args := []any{ms(now), userID, tenantID}
		for _, id := range batch {
			args = append(args, id)
		}
		res, err := q.Exec(ctx, `UPDATE notifications SET read_at = ? WHERE user_id = ? AND (tenant_id = ? OR tenant_id = '`+DefaultTenantID+`') AND read_at IS NULL AND id IN (`+marks+`)`, args...)
		if err != nil {
			return total, err
		}
		c, _ := res.RowsAffected()
		total += c
	}
	return total, nil
}

// MarkAllNotificationsRead marks every unread row of the person (of one kind
// when kind is not "") as read.
func MarkAllNotificationsRead(ctx context.Context, q Q, userID, tenantID, kind string, now time.Time) (int64, error) {
	stmt := `UPDATE notifications SET read_at = ? WHERE user_id = ? AND (tenant_id = ? OR tenant_id = '` + DefaultTenantID + `') AND read_at IS NULL`
	args := []any{ms(now), userID, tenantID}
	if kind != "" {
		stmt += ` AND kind = ?`
		args = append(args, kind)
	}
	res, err := q.Exec(ctx, stmt, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListSeen returns the person's cursors of derived notifications.
func ListSeen(ctx context.Context, q Q, userID string) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT key, sig FROM notification_seen WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, s string
		if err := rows.Scan(&k, &s); err != nil {
			return nil, err
		}
		out[k] = s
	}
	return out, rows.Err()
}

// SetSeen records that the person has read the derived notification key as it
// said sig. A later change of what it says makes it unread again.
func SetSeen(ctx context.Context, q Q, userID, key, sig string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO notification_seen(user_id, key, sig, seen) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, key) DO UPDATE SET sig = excluded.sig, seen = excluded.seen`, userID, key, sig, ms(now))
	return err
}

// ForgetSeen drops the cursors of derived notifications whose key is not in keep
// (a space that no longer has problems or that the person left).
func ForgetSeen(ctx context.Context, q Q, userID string, keep []string) error {
	stmt := `DELETE FROM notification_seen WHERE user_id = ?`
	args := []any{userID}
	if len(keep) > 0 {
		stmt += ` AND key NOT IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(keep)), ", ") + `)`
		for _, k := range keep {
			args = append(args, k)
		}
	}
	_, err := q.Exec(ctx, stmt, args...)
	return err
}
