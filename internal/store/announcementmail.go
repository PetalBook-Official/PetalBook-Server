package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"petalbook.app/core/client/push"
	"petalbook.app/server/internal/clientinfo"
)

// The e-mail of an announcement (announcement_mail, announcement_failures):
// one small row that is rewritten per message, and a row only for a person whose
// mail did not go. The loop that sends is internal/announce's.

// The states of a sending, and why one waits.
const (
	MailSending = "sending"
	MailStopped = "stopped"
	MailDone    = "done"

	MailWaitsOff    = "mail_off"
	MailWaitsServer = "mail_server"
	// MailWaitsRefusing: message after message was refused or not answered.
	MailWaitsRefusing = "mail_refusing"

	FailureRefused = "refused"
	FailureBusy    = "busy"
	FailureUnknown = "unknown"
)

// MailContinueWithin is how long a stopped sending can be continued, and
// MailFailuresKept how long its failures are kept after it ended.
const (
	MailContinueWithin = 7 * 24 * time.Hour
	MailFailuresKept   = 30 * 24 * time.Hour
)

// AnnouncementMail is where the e-mail of one announcement stands.
type AnnouncementMail struct {
	ID, State, Reason string
	// Cursor is the last person dealt with, Inflight the one whose mail is being
	// handed over.
	Cursor, Inflight             string
	Total, Sent, Failed, Skipped int64
	Started, Updated, Ended      time.Time
}

const mailCols = `m.announcement_id, m.state, m.reason, m.cursor, m.inflight, m.total, m.sent, m.failed, m.skipped, m.started, m.updated, m.ended`

func scanMail(sc interface{ Scan(...any) error }) (AnnouncementMail, error) {
	var m AnnouncementMail
	var started, updated int64
	var ended sql.NullInt64
	err := sc.Scan(&m.ID, &m.State, &m.Reason, &m.Cursor, &m.Inflight, &m.Total, &m.Sent, &m.Failed, &m.Skipped, &started, &updated, &ended)
	if err != nil {
		return m, mapNoRows(err)
	}
	m.Started, m.Updated, m.Ended = fromMS(started), fromMS(updated), nullTime(ended)
	return m, nil
}

func mailRows(ctx context.Context, q Q, query string, args ...any) ([]AnnouncementMail, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AnnouncementMail
	for rows.Next() {
		m, err := scanMail(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// StartAnnouncementMail makes the row of a sending of total mails.
func StartAnnouncementMail(ctx context.Context, q Q, id string, total int64, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO announcement_mail (announcement_id, state, total, started, updated) VALUES (?, ?, ?, ?, ?)`,
		id, MailSending, total, ms(now), ms(now))
	return err
}

// GetAnnouncementMail is the sending of one, or ErrNotFound.
func GetAnnouncementMail(ctx context.Context, q Q, id string) (AnnouncementMail, error) {
	return scanMail(q.QueryRow(ctx, `SELECT `+mailCols+` FROM announcement_mail m WHERE m.announcement_id = ?`, id))
}

// AnnouncementMails are the sendings of these announcements, by id.
func AnnouncementMails(ctx context.Context, q Q, ids ...string) (map[string]AnnouncementMail, error) {
	out := map[string]AnnouncementMail{}
	if len(ids) == 0 {
		return out, nil
	}
	in, args := idList(ids)
	rows, err := mailRows(ctx, q, `SELECT `+mailCols+` FROM announcement_mail m WHERE m.announcement_id IN `+in, args...)
	for _, m := range rows {
		out[m.ID] = m
	}
	return out, err
}

// SendingAnnouncementMails are the sendings under way, the urgent ones first,
// then the oldest.
func SendingAnnouncementMails(ctx context.Context, q Q) ([]AnnouncementMail, error) {
	return mailRows(ctx, q, `SELECT `+mailCols+` FROM announcement_mail m JOIN announcements a ON a.id = m.announcement_id
		WHERE m.state = ? ORDER BY CASE WHEN a.kind = ? THEN 0 ELSE 1 END, m.started, m.announcement_id`, MailSending, AnnouncementUrgent)
}

// InflightAnnouncementMails are the rows that name somebody being handed over.
func InflightAnnouncementMails(ctx context.Context, q Q) ([]AnnouncementMail, error) {
	return mailRows(ctx, q, `SELECT `+mailCols+` FROM announcement_mail m WHERE m.inflight <> ''`)
}

func oneMailRow(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SkipAnnouncementMail moves the cursor past people who get none, while the
// sending is still at prev.
func SkipAnnouncementMail(ctx context.Context, q Q, id, prev, cursor string, n int64, now time.Time) (bool, error) {
	return oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET cursor = ?, skipped = skipped + ?, updated = ?
		WHERE announcement_id = ? AND state = ? AND inflight = '' AND cursor = ?`, cursor, n, ms(now), id, MailSending, prev))
}

// ClaimAnnouncementMail writes down, before anything is handed over, that the
// mail of user is: the cursor moves to them past skipped others. It holds only
// while the sending is still sending at prev; a stop since makes it false.
func ClaimAnnouncementMail(ctx context.Context, q Q, id, prev, user string, skipped int64, now time.Time) (bool, error) {
	return oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET cursor = ?, inflight = ?, skipped = skipped + ?, updated = ?
		WHERE announcement_id = ? AND state = ? AND inflight = '' AND cursor = ?`, user, user, skipped, ms(now), id, MailSending, prev))
}

// ClaimAnnouncementRetry is ClaimAnnouncementMail for a failure that is taken
// up again: it is no longer due. Call it inside Tx.
func ClaimAnnouncementRetry(ctx context.Context, q Q, id, user string, now time.Time) (bool, error) {
	ok, err := oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET inflight = ?, updated = ? WHERE announcement_id = ? AND state = ? AND inflight = ''`,
		user, ms(now), id, MailSending))
	if !ok || err != nil {
		return false, err
	}
	_, err = q.Exec(ctx, `UPDATE announcement_failures SET again_at = NULL WHERE announcement_id = ? AND user_id = ?`, id, user)
	return err == nil, err
}

// ReleaseAnnouncementMail takes a claim back whose mail certainly did not go:
// the sending stands at cursor again. again, when set, is when a failure that
// was taken up is due.
// skipped are those the claim counted on the way to them: they are come to again.
func ReleaseAnnouncementMail(ctx context.Context, q Q, id, user, cursor string, skipped int64, again, now time.Time) error {
	ok, err := oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET inflight = '', cursor = ?, skipped = skipped - ?, updated = ? WHERE announcement_id = ? AND inflight = ?`,
		cursor, skipped, ms(now), id, user))
	if err != nil || !ok || again.IsZero() {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE announcement_failures SET again_at = ? WHERE announcement_id = ? AND user_id = ?`, ms(again), id, user)
	return err
}

// AnnouncementResult is how the mail of one person ended: Reason "" for one
// that went.
type AnnouncementResult struct {
	Reason, Detail string
	Tries          int64
	Again          time.Time
}

// RecordAnnouncementMail writes down how the mail of the one being handed over
// ended, and does nothing for anybody else. Whether the sending was stopped
// meanwhile does not matter: what happened is counted. Call it inside Tx.
func RecordAnnouncementMail(ctx context.Context, q Q, id, user string, r AnnouncementResult, now time.Time) error {
	ok, err := oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET inflight = '', updated = ? WHERE announcement_id = ? AND inflight = ?`, ms(now), id, user))
	if err != nil || !ok {
		return err
	}
	var had int64
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM announcement_failures WHERE announcement_id = ? AND user_id = ?`, id, user).Scan(&had); err != nil {
		return err
	}
	if r.Reason == "" {
		if _, err := q.Exec(ctx, `DELETE FROM announcement_failures WHERE announcement_id = ? AND user_id = ?`, id, user); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `UPDATE announcement_mail SET sent = sent + 1, failed = failed - ? WHERE announcement_id = ?`, had, id)
		return err
	}
	// A person deleted meanwhile has no failure to keep.
	if _, err := q.Exec(ctx, `INSERT INTO announcement_failures (announcement_id, user_id, reason, detail, tries, again_at, at)
		SELECT ?, id, ?, ?, ?, ?, ? FROM users WHERE id = ? AND deleted_at IS NULL
		ON CONFLICT (announcement_id, user_id) DO UPDATE SET reason = excluded.reason, detail = excluded.detail, tries = excluded.tries,
		again_at = excluded.again_at, at = excluded.at`, id, r.Reason, r.Detail, r.Tries, nullMS(r.Again), ms(now), user); err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE announcement_mail SET failed = failed + ? WHERE announcement_id = ?`, 1-had, id)
	return err
}

// ReviveAnnouncementFailure makes a failure of a sending under way due at again
// and takes back the try it used: it was the mail server's doing.
func ReviveAnnouncementFailure(ctx context.Context, q Q, id, user string, again time.Time) error {
	_, err := q.Exec(ctx, `UPDATE announcement_failures SET again_at = ?, tries = tries - 1 WHERE announcement_id = ? AND user_id = ? AND tries > 0
		AND EXISTS (SELECT 1 FROM announcement_mail m WHERE m.announcement_id = ? AND m.state = ?)`, ms(again), id, user, id, MailSending)
	return err
}

// SetAnnouncementMailReason says why a sending waits ("" for not).
func SetAnnouncementMailReason(ctx context.Context, q Q, id, reason string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE announcement_mail SET reason = ?, updated = ? WHERE announcement_id = ? AND reason <> ?`, reason, ms(now), id, reason)
	return err
}

// EndAnnouncementMail ends a sending that is under way with nothing left to do.
func EndAnnouncementMail(ctx context.Context, q Q, id string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE announcement_mail SET state = ?, reason = '', ended = ?, updated = ?
		WHERE announcement_id = ? AND state = ? AND inflight = ''`, MailDone, ms(now), ms(now), id, MailSending)
	return err
}

// StopAnnouncementMail stops a sending under way; false when none is.
func StopAnnouncementMail(ctx context.Context, q Q, id string, now time.Time) (bool, error) {
	return oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET state = ?, reason = '', ended = ?, updated = ? WHERE announcement_id = ? AND state = ?`,
		MailStopped, ms(now), ms(now), id, MailSending))
}

// ResumeAnnouncementMail continues one stopped less than MailContinueWithin
// ago; false when there is none.
func ResumeAnnouncementMail(ctx context.Context, q Q, id string, now time.Time) (bool, error) {
	return oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET state = ?, reason = '', ended = NULL, updated = ? WHERE announcement_id = ? AND state = ? AND ended > ?`,
		MailSending, ms(now), id, MailStopped, ms(now.Add(-MailContinueWithin))))
}

// RetryAnnouncementMail takes the failures of a sending that is done up once
// more each; false when it is not done or has none. Call it inside Tx.
func RetryAnnouncementMail(ctx context.Context, q Q, id string, tries int64, now time.Time) (bool, error) {
	ok, err := oneMailRow(q.Exec(ctx, `UPDATE announcement_mail SET state = ?, reason = '', ended = NULL, updated = ? WHERE announcement_id = ? AND state = ? AND failed > 0`,
		MailSending, ms(now), id, MailDone))
	if !ok || err != nil {
		return false, err
	}
	res, err := q.Exec(ctx, `UPDATE announcement_failures SET again_at = ?, tries = ? WHERE announcement_id = ?`, ms(now), tries, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DueAnnouncementRetry is the failure to take up now; when none is due, next is
// when one is (zero: none waits).
func DueAnnouncementRetry(ctx context.Context, q Q, id string, now time.Time) (user string, tries int64, next time.Time, err error) {
	var again int64
	err = q.QueryRow(ctx, `SELECT user_id, tries, again_at FROM announcement_failures WHERE announcement_id = ? AND again_at IS NOT NULL
		ORDER BY again_at, user_id LIMIT 1`, id).Scan(&user, &tries, &again)
	if err = mapNoRows(err); errors.Is(err, ErrNotFound) {
		return "", 0, time.Time{}, nil
	} else if err != nil {
		return "", 0, time.Time{}, err
	}
	if at := fromMS(again); at.After(now) {
		return "", 0, at, nil
	}
	return user, tries, time.Time{}, nil
}

// DropAnnouncementRetry no longer takes a failure up.
func DropAnnouncementRetry(ctx context.Context, q Q, id, user string) error {
	_, err := q.Exec(ctx, `UPDATE announcement_failures SET again_at = NULL WHERE announcement_id = ? AND user_id = ?`, id, user)
	return err
}

// AnnouncementFailure is one person whose mail did not go.
type AnnouncementFailure struct {
	UserID, Name, Username, Email, Reason, Detail string
	At                                            time.Time
}

// AnnouncementFailures is a page of them, by the person's id: one more than
// limit at most.
func AnnouncementFailures(ctx context.Context, q Q, id, after string, limit int) ([]AnnouncementFailure, error) {
	rows, err := q.Query(ctx, `SELECT f.user_id, u.name, u.username, u.email, f.reason, f.detail, f.at FROM announcement_failures f
		JOIN users u ON u.id = f.user_id WHERE f.announcement_id = ? AND f.user_id > ? AND u.deleted_at IS NULL ORDER BY f.user_id LIMIT ?`, id, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AnnouncementFailure
	for rows.Next() {
		var f AnnouncementFailure
		var at int64
		if err := rows.Scan(&f.UserID, &f.Name, &f.Username, &f.Email, &f.Reason, &f.Detail, &at); err != nil {
			return nil, err
		}
		f.At = fromMS(at)
		out = append(out, f)
	}
	return out, rows.Err()
}

// --- whom a sending walks ------------------------------------------------------------

// AnnouncementRecipient is a person a sending comes to, with what decides
// whether they get it and what is written to them.
type AnnouncementRecipient struct {
	ID, Lang, Name string
	// Email is the primary address when it is verified, "" otherwise.
	Email              string
	Disabled, OrgAdmin bool
	// Deleting: they asked for the account to be deleted, and it waits.
	Deleting bool
	// News is what they chose of product news; nil follows the site.
	News *bool
	// Push: a phone or browser of theirs takes announcements as push notices.
	Push bool
	// Devices are what their sign-ins of late said (only when asked for).
	Devices []clientinfo.Client
}

// AudienceIDs are the next ids, at most limit, after after of whom a is sent
// to: the accounts made, or the memberships begun, by the time before. A
// disabled organization's members are not among them for it. It walks an index,
// so a step costs the same for the first person as for the last.
func AudienceIDs(ctx context.Context, q Q, a Announcement, before time.Time, after string, limit int) ([]string, error) {
	var out []string
	add := func(query string, args ...any) error {
		rows, err := q.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	}
	switch a.Audience {
	case AudienceAll:
		err := add(`SELECT id FROM users WHERE id > ? AND deleted_at IS NULL AND created <= ? ORDER BY id LIMIT ?`, after, ms(before), limit)
		return out, err
	case AudienceTenants:
		for _, t := range a.Tenants {
			if err := add(`SELECT m.user_id FROM tenant_members m JOIN users u ON u.id = m.user_id JOIN tenants t ON t.id = m.tenant_id
				WHERE m.tenant_id = ? AND m.user_id > ? AND t.disabled = 0 AND m.state = 'active' AND m.joined <= ? AND u.deleted_at IS NULL AND u.created <= ? ORDER BY m.user_id LIMIT ?`,
				t, after, ms(before), ms(before), limit); err != nil {
				return nil, err
			}
		}
	case AudiencePeople:
		for chunk := range slices.Chunk(a.Users, 500) {
			in, args := idList(chunk)
			if err := add(`SELECT id FROM users WHERE id IN `+in+` AND id > ? AND deleted_at IS NULL AND created <= ? ORDER BY id LIMIT ?`,
				append(args, after, ms(before), limit)...); err != nil {
				return nil, err
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), limit)], nil
}

// StillInAudience says whether the person is still among those a was sent to.
func StillInAudience(ctx context.Context, q Q, a Announcement, before time.Time, user string) (bool, error) {
	where, args := audienceWhere(a, before)
	var n int64
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM users u WHERE u.id = ? AND `+where, append([]any{user}, args...)...).Scan(&n)
	return n > 0, err
}

// audienceWhere is what of the users a is sent to, as a condition on them (u).
func audienceWhere(a Announcement, before time.Time) (string, []any) {
	where, args := `u.deleted_at IS NULL AND u.created <= ?`, []any{ms(before)}
	switch a.Audience {
	case AudienceTenants:
		if len(a.Tenants) == 0 {
			return `1 = 0`, nil
		}
		in, ids := idList(a.Tenants)
		where += ` AND u.id IN (SELECT m.user_id FROM tenant_members m JOIN tenants t ON t.id = m.tenant_id
			WHERE m.tenant_id IN ` + in + ` AND t.disabled = 0 AND m.state = 'active' AND m.joined <= ?)`
		args = append(append(args, ids...), ms(before))
	case AudiencePeople:
		if len(a.Users) == 0 {
			return `1 = 0`, nil
		}
		in, ids := idList(a.Users)
		where += ` AND u.id IN ` + in
		args = append(args, ids...)
	}
	return where, args
}

// recipientRows reads the people of where (on u), one by one.
func recipientRows(ctx context.Context, q Q, where string, args []any, each func(AnnouncementRecipient)) error {
	rows, err := q.Query(ctx, `SELECT u.id, u.lang, u.name, COALESCE(e.email, ''), u.disabled, u.news_mail, u.push,
		CASE WHEN EXISTS (SELECT 1 FROM push_targets t WHERE t.user_id = u.id) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS (SELECT 1 FROM account_deletions d WHERE d.user_id = u.id) THEN 1 ELSE 0 END,
		CASE WHEN EXISTS (SELECT 1 FROM tenant_members m JOIN tenants o ON o.id = m.tenant_id
			WHERE m.user_id = u.id AND m.role = 'admin' AND m.state = 'active' AND m.tenant_id <> '`+DefaultTenantID+`' AND o.disabled = 0) THEN 1 ELSE 0 END
		FROM users u LEFT JOIN user_emails e ON e.user_id = u.id AND e.is_primary = 1 AND e.verified = 1
		WHERE `+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r AnnouncementRecipient
		var disabled, deleting, admin, choice, addressed int64
		var news sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Lang, &r.Name, &r.Email, &disabled, &news, &choice, &addressed, &deleting, &admin); err != nil {
			return err
		}
		r.Disabled, r.Deleting, r.OrgAdmin = disabled != 0, deleting != 0, admin != 0
		r.Push = addressed != 0 && PushChoice(choice).On(push.Announcements)
		if news.Valid {
			on := news.Int64 != 0
			r.News = &on
		}
		each(r)
	}
	return rows.Err()
}

// recipientDevices are what the sign-ins used since then of the people of where
// (on u) said, by person.
func recipientDevices(ctx context.Context, q Q, where string, args []any, since time.Time) (map[string][]clientinfo.Client, error) {
	rows, err := q.Query(ctx, `SELECT s.user_id, s.platform, s.os, s.app_version FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.last_used >= ? AND s.method NOT LIKE 'restricted:%' AND `+where, append([]any{ms(since)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]clientinfo.Client{}
	for rows.Next() {
		var id string
		var c clientinfo.Client
		if err := rows.Scan(&id, &c.Platform, &c.OS, &c.Version); err != nil {
			return nil, err
		}
		if !c.App() {
			c.OS, c.Version = "", ""
		}
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// EachInAudience gives every person a is sent to, with their devices used since
// then, in no order and in two reads whatever their number: for counting them.
func EachInAudience(ctx context.Context, q Q, a Announcement, before, since time.Time, each func(AnnouncementRecipient)) error {
	where, args := audienceWhere(a, before)
	devices, err := recipientDevices(ctx, q, where, args, since)
	if err != nil {
		return err
	}
	return recipientRows(ctx, q, where, args, func(r AnnouncementRecipient) {
		r.Devices = devices[r.ID]
		each(r)
	})
}

// AnnouncementRecipients are those of ids that are still accounts, by id. With
// since set, their devices used since then are read too.
func AnnouncementRecipients(ctx context.Context, q Q, ids []string, since time.Time) ([]AnnouncementRecipient, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	in, args := idList(ids)
	where := `u.id IN ` + in + ` AND u.deleted_at IS NULL`
	var devices map[string][]clientinfo.Client
	if !since.IsZero() {
		var err error
		if devices, err = recipientDevices(ctx, q, where, args, since); err != nil {
			return nil, err
		}
	}
	var out []AnnouncementRecipient
	err := recipientRows(ctx, q, where+` ORDER BY u.id`, args, func(r AnnouncementRecipient) {
		r.Devices = devices[r.ID]
		out = append(out, r)
	})
	return out, err
}

// SetNewsMail records what a person chose of product news.
func SetNewsMail(ctx context.Context, q Q, userID string, on bool, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE users SET news_mail = ?, news_mail_at = ? WHERE id = ? AND (news_mail IS NULL OR news_mail <> ?)`, b2i(on), ms(now), userID, b2i(on))
	return err
}

// GetNewsMail is what a person chose, nil for nothing.
func GetNewsMail(ctx context.Context, q Q, userID string) (*bool, error) {
	var v sql.NullInt64
	if err := q.QueryRow(ctx, `SELECT news_mail FROM users WHERE id = ?`, userID).Scan(&v); err != nil {
		return nil, mapNoRows(err)
	}
	if !v.Valid {
		return nil, nil
	}
	on := v.Int64 != 0
	return &on, nil
}

// HoldAnnouncements is for a restored site, whose backup is behind what was
// really sent: no sending goes on, by itself or by "continue", since it would
// reach people again, and nothing scheduled is sent by itself.
func HoldAnnouncements(ctx context.Context, q Q, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE announcement_mail SET state = ?, reason = '', ended = 0, updated = ? WHERE state <> ?`, MailStopped, ms(now), MailDone); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE announcements SET state = 'draft', sent_by = '', rev = rev + 1 WHERE state = 'scheduled'`)
	return err
}

// AnnouncementTarget is a chosen organisation or person as the console names it.
type AnnouncementTarget struct {
	ID, Name, Email string
	// Username is said of a person without an address alone.
	Username string
}

// AnnouncementTargets names the chosen organisations and people that are still
// there, in the order of their ids; the personal home and deleted accounts are
// not among them.
func AnnouncementTargets(ctx context.Context, q Q, tenants, users []string) (orgs, people []AnnouncementTarget, err error) {
	read := func(query string, ids []string) (out []AnnouncementTarget, err error) {
		if len(ids) == 0 {
			return nil, nil
		}
		in, args := idList(ids)
		rows, err := q.Query(ctx, query+in+` ORDER BY 1`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var t AnnouncementTarget
			if err := rows.Scan(&t.ID, &t.Name, &t.Email, &t.Username); err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()
	}
	if orgs, err = read(`SELECT id, name, '', '' FROM tenants WHERE id <> '`+DefaultTenantID+`' AND id IN `, tenants); err != nil {
		return nil, nil, err
	}
	people, err = read(`SELECT id, CASE WHEN name = '' THEN username ELSE name END, email,
		CASE WHEN email = '' THEN username ELSE '' END FROM users WHERE deleted_at IS NULL AND id IN `, users)
	return orgs, people, err
}
