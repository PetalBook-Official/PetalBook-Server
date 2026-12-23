package store

// What a person's account data (docs/api.md, "Download my account data") reads: each
// query is of one person, by their own id, and names the columns it takes: never a
// secret (a token's hash or prefix, a password hash, a passkey's key, the sealed
// tokens of a linked account, a session's id).

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"petalbook.app/server/internal/auditlog"
	"petalbook.app/server/internal/clientinfo"
)

// ExportSubjectAccount is the subject of the export jobs that make a person's account data:
// they are in the lane and under the limits of the person's other exports, and the list
// of them says what each is of.
const ExportSubjectAccount = "account"

// AccountDataAuditDays is how far back the account data's sign-in records go.
const AccountDataAuditDays = 90

// AccountDataMaxNotifications and AccountDataMaxAudit cap what one account data holds.
const (
	AccountDataMaxNotifications = 5000
	AccountDataMaxAudit         = 20000
)

// AccountLinkRow is a sign-in provider linked to an account, as the account data shows it.
type AccountLinkRow struct {
	Provider, Slug, Kind, Class string
	Subject, Login              string
	SignIn                      bool
	Created, LastUsed           time.Time
}

// AccountLinks lists the person's linked accounts, without anything that is sealed.
func AccountLinks(ctx context.Context, q Q, userID string) ([]AccountLinkRow, error) {
	rows, err := q.Query(ctx, `SELECT p.name, p.slug, p.kind, p.class, l.subject, l.login, l.signin, l.created, l.last_used
		FROM linked_accounts l JOIN providers p ON p.id = l.provider_id WHERE l.user_id = ? ORDER BY l.created, l.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountLinkRow{}
	for rows.Next() {
		var l AccountLinkRow
		var signin, created, used int64
		if err := rows.Scan(&l.Provider, &l.Slug, &l.Kind, &l.Class, &l.Subject, &l.Login, &signin, &created, &used); err != nil {
			return nil, err
		}
		l.SignIn, l.Created, l.LastUsed = signin != 0, fromMS(created), msOrZero(used)
		out = append(out, l)
	}
	return out, rows.Err()
}

// AccountPasskeyRow is a passkey as the account data shows it: names and dates only.
type AccountPasskeyRow struct {
	Name              string
	Synced            bool
	Created, LastUsed time.Time
}

// AccountPasskeys lists the person's passkeys: never the credential or its key.
func AccountPasskeys(ctx context.Context, q Q, userID string) ([]AccountPasskeyRow, error) {
	rows, err := q.Query(ctx, `SELECT name, synced, created, last_used FROM passkeys WHERE user_id = ? ORDER BY created, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountPasskeyRow{}
	for rows.Next() {
		var p AccountPasskeyRow
		var synced, created, used int64
		if err := rows.Scan(&p.Name, &synced, &created, &used); err != nil {
			return nil, err
		}
		p.Synced, p.Created, p.LastUsed = synced != 0, fromMS(created), msOrZero(used)
		out = append(out, p)
	}
	return out, rows.Err()
}

// AccountTokenRow is an API token as the account data shows it: its name, what it may do
// and its dates, never its value, its prefix or its hash.
type AccountTokenRow struct {
	Name, Access, Tenant string
	Spaces               []string
	Created              time.Time
	Expires, LastUsed    time.Time
	Revoked              bool
}

// AccountTokens lists the person's API tokens.
func AccountTokens(ctx context.Context, q Q, userID string) ([]AccountTokenRow, error) {
	rows, err := q.Query(ctx, `SELECT id, name, access, tenant_id, created, expires, last_used, revoked FROM api_tokens WHERE user_id = ? ORDER BY created, id`, userID)
	if err != nil {
		return nil, err
	}
	var out []AccountTokenRow
	var ids []string
	for rows.Next() {
		var t AccountTokenRow
		var id string
		var created, expires, used, revoked int64
		if err := rows.Scan(&id, &t.Name, &t.Access, &t.Tenant, &created, &expires, &used, &revoked); err != nil {
			rows.Close()
			return nil, err
		}
		t.Created, t.Expires, t.LastUsed, t.Revoked = fromMS(created), msOrZero(expires), msOrZero(used), revoked != 0
		t.Spaces = []string{}
		out, ids = append(out, t), append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(out) == 0 {
		return []AccountTokenRow{}, nil
	}
	// The spaces a token is limited to: the person's own tokens are few, one read for all of them.
	sp, err := q.Query(ctx, `SELECT s.token_id, s.space_id FROM api_token_spaces s JOIN api_tokens t ON t.id = s.token_id WHERE t.user_id = ? ORDER BY s.token_id, s.space_id`, userID)
	if err != nil {
		return nil, err
	}
	defer sp.Close()
	at := map[string]int{}
	for i, id := range ids {
		at[id] = i
	}
	for sp.Next() {
		var tid, space string
		if err := sp.Scan(&tid, &space); err != nil {
			return nil, err
		}
		if i, ok := at[tid]; ok {
			out[i].Spaces = append(out[i].Spaces, space)
		}
	}
	return out, sp.Err()
}

// AccountSessionRow is a session of the person as the account data shows it: no id.
type AccountSessionRow struct {
	Method, UserAgent, Client string
	Created, LastUsed         time.Time
	// Info is what the client said it is.
	Info clientinfo.Client
}

// AccountSessions lists the person's sessions that are open now: not held, and not idle since
// idleBefore or made before createdBefore (a session past its lifetimes that the sweep has not
// deleted yet is not open; a zero time sets no such limit).
func AccountSessions(ctx context.Context, q Q, userID string, idleBefore, createdBefore time.Time) ([]AccountSessionRow, error) {
	rows, err := q.Query(ctx, `SELECT method, user_agent, client, created, last_used, platform, os, browser, app_version, web_build FROM sessions
		WHERE user_id = ? AND held = 0 AND last_used >= ? AND created >= ? ORDER BY last_used DESC, id`, userID, msOrZeroOf(idleBefore), msOrZeroOf(createdBefore))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountSessionRow{}
	for rows.Next() {
		var s AccountSessionRow
		var created, used int64
		if err := rows.Scan(&s.Method, &s.UserAgent, &s.Client, &created, &used, &s.Info.Platform, &s.Info.OS, &s.Info.Browser, &s.Info.Version, &s.Info.Build); err != nil {
			return nil, err
		}
		s.Created, s.LastUsed = fromMS(created), fromMS(used)
		out = append(out, s)
	}
	return out, rows.Err()
}

// AccountNotificationRow is one notification of the person.
type AccountNotificationRow struct {
	ID, Tenant, Kind, Ref, Payload string
	Created                        time.Time
	ReadAt                         time.Time
}

// AccountNotifications lists the person's notifications, newest first, at most limit.
func AccountNotifications(ctx context.Context, q Q, userID string, limit int) ([]AccountNotificationRow, error) {
	rows, err := q.Query(ctx, `SELECT id, tenant_id, kind, ref, payload, created, read_at FROM notifications WHERE user_id = ? ORDER BY id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AccountNotificationRow{}
	for rows.Next() {
		var n AccountNotificationRow
		var created int64
		var read sql.NullInt64
		if err := rows.Scan(&n.ID, &n.Tenant, &n.Kind, &n.Ref, &n.Payload, &created, &read); err != nil {
			return nil, err
		}
		n.Created = fromMS(created)
		if read.Valid {
			n.ReadAt = fromMS(read.Int64)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// AccountAuditRows are the person's own rows of the audit log since a time: the sign-in
// and security rows in which they are the actor or the person it is about, newest first, at
// most limit. Nobody else's row is read: both reads are by the person's id, on the indexes
// of the user and the actor, bounded by the id of the time.
func AccountAuditRows(ctx context.Context, q Q, userID string, since time.Time, limit int) ([]AuditRow, error) {
	cats := []string{string(auditlog.Security), string(auditlog.Signins)}
	var all []AuditRow
	for _, col := range []string{"user_id", "actor"} {
		rows, err := q.Query(ctx, `SELECT id, at, kind, actor, user_id, username, ip, detail, tenant_id, category, capacity, sensitive FROM audit_log
			WHERE `+col+` = ? AND id >= ? AND category IN (?, ?) ORDER BY id DESC LIMIT ?`, userID, AuditIDBefore(since), cats[0], cats[1], limit)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r AuditRow
			var at, sensitive int64
			if err := rows.Scan(&r.ID, &at, &r.Kind, &r.Actor, &r.UserID, &r.Username, &r.IP, &r.Detail, &r.TenantID, &r.Category, &r.Capacity, &sensitive); err != nil {
				rows.Close()
				return nil, err
			}
			r.Sensitive, r.At = sensitive > 0, fromMS(at)
			all = append(all, r)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ID > all[j].ID })
	out := all[:0]
	for i, r := range all {
		if i > 0 && r.ID == all[i-1].ID {
			continue
		}
		out = append(out, r)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// AccountExportKept is the person's account data that is queued, running, or ready and not
// past its days (nil when there is none).
func AccountExportKept(ctx context.Context, q Q, userID string, now time.Time) (*Job, error) {
	j, err := scanJob(q.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs WHERE made_by = ? AND kind = 'export' AND subject = ?
		AND (state IN ('queued', 'running') OR (state = 'done' AND (expires = 0 OR expires >= ?))) ORDER BY created DESC, id DESC LIMIT 1`, userID, ExportSubjectAccount, ms(now)))
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

// AccountExportMadeAt is when the person's newest account data that was made (reached ready) since a
// time was, from their audit log (zero when there is none). The row is written when the export
// is ready and stays when the file is deleted, so deleting it is no way round the one in 24 hours;
// a failed or cancelled one writes none. It is read by its own kind and its own mark, with no window
// of recent rows to push it out of.
func AccountExportMadeAt(ctx context.Context, q Q, userID string, since time.Time) (time.Time, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT at FROM audit_log WHERE actor = ? AND kind = 'export_ready' AND id >= ? AND detail LIKE ? ESCAPE '\' ORDER BY id DESC LIMIT 1`,
		userID, AuditIDBefore(since), `%"kind":"account"%`).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromMS(at), nil
}

// AccountExportDoneAt is when the person's latest export of account data that is done ended, if that was
// not before since (zero when none): the job's own record, which is there from the moment it ends, before
// the log row that says it was made is written.
func AccountExportDoneAt(ctx context.Context, q Q, userID string, since time.Time) (time.Time, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT updated FROM jobs WHERE made_by = ? AND kind = 'export' AND subject = ? AND state = 'done' AND updated >= ? ORDER BY updated DESC LIMIT 1`,
		userID, ExportSubjectAccount, ms(since)).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromMS(at), nil
}

// AccountExportsOf lists every export of account data the person has, whatever its state.
func AccountExportsOf(ctx context.Context, q Q, userID string) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE made_by = ? AND kind = 'export' AND subject = ?`, userID, ExportSubjectAccount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
