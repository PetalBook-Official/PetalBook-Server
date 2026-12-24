package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// The site's announcements (Core's docs/api.md, "Announcements"; which of them
// apply to a person is internal/announce's). One row however many people see
// it: a row for a person is written only when they read or close one.

// The states of an announcement. Scheduled and template are of the schema and
// made by nothing yet.
const (
	AnnouncementDraft     = "draft"
	AnnouncementScheduled = "scheduled"
	AnnouncementLive      = "live"
	AnnouncementWithdrawn = "withdrawn"
	AnnouncementTemplate  = "template"
)

// The kinds: the levels, the lowest first.
const (
	AnnouncementGeneral = "general"
	AnnouncementWarning = "warning"
	AnnouncementUrgent  = "urgent"
)

// The colors: blue or white for a general one, amber for a warning, red for an
// urgent one.
const (
	AnnouncementBlue  = "blue"
	AnnouncementWhite = "white"
	AnnouncementAmber = "amber"
	AnnouncementRed   = "red"
)

// The audiences. The kind of audience is a column, never derived from the list
// of targets: one whose chosen organisations are all gone applies to nobody.
const (
	AudienceAll     = "all"
	AudienceTenants = "tenants"
	AudiencePeople  = "people"
)

// ErrAnnouncementChanged: the announcement is not the draft, at the revision,
// or in the state the change was made for.
var ErrAnnouncementChanged = errors.New("the announcement changed")

// AnnouncementText is the words of an announcement in one language.
type AnnouncementText struct {
	Title, Body string
}

// Announcement is one row with its texts and targets. A time that is not set
// is zero.
type Announcement struct {
	ID, Tenant, State, Kind, Color string
	Audience                       string
	Bar, Mail                      bool
	BarDays                        int
	// Lang is the default language.
	Lang                           string
	Starts, Ends                   time.Time
	Zone                           string
	Published, BarUntil, Withdrawn time.Time
	NoticeID                       string
	Rev                            int64
	MadeBy, SentBy                 string
	Created, Updated               time.Time
	Texts                          map[string]AnnouncementText
	Tenants, Users                 []string
}

const announcementCols = `id, tenant_id, state, kind, color, audience, bar, mail, bar_days, lang, starts, ends, zone, published, bar_until, withdrawn, notice_id, rev, made_by, sent_by, created, updated`

func scanAnnouncement(sc interface{ Scan(...any) error }) (Announcement, error) {
	var a Announcement
	var bar, mail, days, created, updated int64
	var starts, ends, published, barUntil, withdrawn sql.NullInt64
	err := sc.Scan(&a.ID, &a.Tenant, &a.State, &a.Kind, &a.Color, &a.Audience, &bar, &mail, &days, &a.Lang, &starts, &ends, &a.Zone,
		&published, &barUntil, &withdrawn, &a.NoticeID, &a.Rev, &a.MadeBy, &a.SentBy, &created, &updated)
	if err != nil {
		return a, mapNoRows(err)
	}
	a.Bar, a.Mail, a.BarDays = bar != 0, mail != 0, int(days)
	a.Starts, a.Ends, a.Published, a.BarUntil, a.Withdrawn = nullTime(starts), nullTime(ends), nullTime(published), nullTime(barUntil), nullTime(withdrawn)
	a.Created, a.Updated = fromMS(created), fromMS(updated)
	return a, nil
}

// InsertAnnouncement adds a draft with its texts and targets. Call it inside Tx.
func InsertAnnouncement(ctx context.Context, q Q, a Announcement) error {
	if _, err := q.Exec(ctx, `INSERT INTO announcements (`+announcementCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, '', ?, ?, '', ?, ?)`,
		a.ID, a.Tenant, a.State, a.Kind, a.Color, a.Audience, b2i(a.Bar), b2i(a.Mail), a.BarDays, a.Lang, nullMS(a.Starts), nullMS(a.Ends), a.Zone,
		a.Rev, a.MadeBy, ms(a.Created), ms(a.Updated)); err != nil {
		return err
	}
	return putAnnouncementParts(ctx, q, a)
}

func putAnnouncementParts(ctx context.Context, q Q, a Announcement) error {
	for lang, t := range a.Texts {
		if _, err := q.Exec(ctx, `INSERT INTO announcement_texts (announcement_id, lang, title, body) VALUES (?, ?, ?, ?)`, a.ID, lang, t.Title, t.Body); err != nil {
			return err
		}
	}
	for kind, ids := range map[string][]string{"tenant": a.Tenants, "user": a.Users} {
		for _, id := range ids {
			if _, err := q.Exec(ctx, `INSERT INTO announcement_targets (announcement_id, kind, target_id) VALUES (?, ?, ?)`, a.ID, kind, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// SaveAnnouncementDraft replaces what a draft says, when it is still the draft
// of revision a.Rev, and moves it to the next one: ErrAnnouncementChanged
// otherwise. Call it inside Tx.
func SaveAnnouncementDraft(ctx context.Context, q Q, a Announcement) error {
	res, err := q.Exec(ctx, `UPDATE announcements SET kind = ?, color = ?, audience = ?, bar = ?, mail = ?, bar_days = ?, lang = ?, starts = ?, ends = ?, zone = ?,
		rev = rev + 1, updated = ? WHERE id = ? AND state = ? AND rev = ?`,
		a.Kind, a.Color, a.Audience, b2i(a.Bar), b2i(a.Mail), a.BarDays, a.Lang, nullMS(a.Starts), nullMS(a.Ends), a.Zone, ms(a.Updated), a.ID, AnnouncementDraft, a.Rev)
	if err != nil {
		return err
	}
	if err := changedOne(res); err != nil {
		return err
	}
	for _, stmt := range []string{`DELETE FROM announcement_texts WHERE announcement_id = ?`, `DELETE FROM announcement_targets WHERE announcement_id = ?`} {
		if _, err := q.Exec(ctx, stmt, a.ID); err != nil {
			return err
		}
	}
	return putAnnouncementParts(ctx, q, a)
}

func changedOne(res sql.Result) error {
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrAnnouncementChanged
	}
	return err
}

// GetAnnouncement returns the site's announcement with its texts and targets,
// or ErrNotFound.
func GetAnnouncement(ctx context.Context, q Q, id string) (Announcement, error) {
	a, err := scanAnnouncement(q.QueryRow(ctx, `SELECT `+announcementCols+` FROM announcements WHERE id = ? AND tenant_id = ''`, id))
	if err != nil {
		return a, err
	}
	rows, err := q.Query(ctx, `SELECT lang, title, body FROM announcement_texts WHERE announcement_id = ?`, id)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	a.Texts = map[string]AnnouncementText{}
	for rows.Next() {
		var lang string
		var t AnnouncementText
		if err := rows.Scan(&lang, &t.Title, &t.Body); err != nil {
			return a, err
		}
		a.Texts[lang] = t
	}
	if err := rows.Err(); err != nil {
		return a, err
	}
	targets, err := q.Query(ctx, `SELECT kind, target_id FROM announcement_targets WHERE announcement_id = ? ORDER BY target_id`, id)
	if err != nil {
		return a, err
	}
	defer targets.Close()
	for targets.Next() {
		var kind, target string
		if err := targets.Scan(&kind, &target); err != nil {
			return a, err
		}
		if kind == "tenant" {
			a.Tenants = append(a.Tenants, target)
		} else {
			a.Users = append(a.Users, target)
		}
	}
	return a, targets.Err()
}

// AnnouncementFilter narrows the administration's list.
type AnnouncementFilter struct {
	State string // "" for every state but template
	Q     string // part of a title, in any language
	// Before is where the previous page ended: its last row's Updated (zero for the first page) and id.
	Before   time.Time
	BeforeID string
	Limit    int
}

// ListAnnouncements returns the site's announcements, the last changed first,
// one more than Limit at most. The texts hold the title of the default
// language only.
func ListAnnouncements(ctx context.Context, q Q, f AnnouncementFilter) ([]Announcement, error) {
	conds, args := []string{`a.tenant_id = ''`}, []any{}
	if f.State != "" {
		conds, args = append(conds, `a.state = ?`), append(args, f.State)
	} else {
		conds = append(conds, `a.state <> 'template'`)
	}
	if f.Q != "" {
		conds = append(conds, `EXISTS (SELECT 1 FROM announcement_texts t WHERE t.announcement_id = a.id AND lower(t.title) LIKE ? ESCAPE '\')`)
		args = append(args, "%"+likeEscape(strings.ToLower(f.Q))+"%")
	}
	if !f.Before.IsZero() {
		conds = append(conds, `(a.updated < ? OR (a.updated = ? AND a.id > ?))`)
		args = append(args, ms(f.Before), ms(f.Before), f.BeforeID)
	}
	cols := "a." + strings.ReplaceAll(announcementCols, ", ", ", a.")
	return announcementRows(ctx, q, `SELECT `+cols+` FROM announcements a WHERE `+strings.Join(conds, " AND ")+
		` ORDER BY a.updated DESC, a.id LIMIT ?`, append(args, f.Limit+1), false)
}

// LiveAnnouncements are the live announcements sent since then, with their
// titles and targets and without their bodies, the newest first.
func LiveAnnouncements(ctx context.Context, q Q, since time.Time) ([]Announcement, error) {
	return announcementRows(ctx, q, `SELECT `+announcementCols+` FROM announcements WHERE state = 'live' AND published > ? ORDER BY published DESC, id`,
		[]any{ms(since)}, true)
}

// announcementRows runs a query of announcements and adds their titles (every
// language, or with all false the default one's) and, with all, their targets.
func announcementRows(ctx context.Context, q Q, query string, args []any, all bool) ([]Announcement, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Announcement
	at := map[string]int{}
	for rows.Next() {
		a, err := scanAnnouncement(rows)
		if err != nil {
			return nil, err
		}
		a.Texts = map[string]AnnouncementText{}
		at[a.ID], out = len(out), append(out, a)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	ids := make([]any, len(out))
	for i, a := range out {
		ids[i] = a.ID
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")"
	texts, err := q.Query(ctx, `SELECT announcement_id, lang, title FROM announcement_texts WHERE announcement_id IN `+in, ids...)
	if err != nil {
		return nil, err
	}
	defer texts.Close()
	for texts.Next() {
		var id, lang, title string
		if err := texts.Scan(&id, &lang, &title); err != nil {
			return nil, err
		}
		if a := &out[at[id]]; all || lang == a.Lang {
			a.Texts[lang] = AnnouncementText{Title: title}
		}
	}
	if err := texts.Err(); err != nil || !all {
		return out, err
	}
	targets, err := q.Query(ctx, `SELECT announcement_id, kind, target_id FROM announcement_targets WHERE announcement_id IN `+in, ids...)
	if err != nil {
		return nil, err
	}
	defer targets.Close()
	for targets.Next() {
		var id, kind, target string
		if err := targets.Scan(&id, &kind, &target); err != nil {
			return nil, err
		}
		a := &out[at[id]]
		if kind == "tenant" {
			a.Tenants = append(a.Tenants, target)
		} else {
			a.Users = append(a.Users, target)
		}
	}
	return out, targets.Err()
}

// DeleteAnnouncementDraft deletes a draft: ErrAnnouncementChanged for one that
// is not a draft.
func DeleteAnnouncementDraft(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM announcements WHERE id = ? AND state = ?`, id, AnnouncementDraft)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// CountLiveAnnouncements counts the live announcements sent since then.
func CountLiveAnnouncements(ctx context.Context, q Q, since time.Time) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM announcements WHERE state = 'live' AND published > ?`, ms(since)).Scan(&n)
	return n, err
}

// PublishAnnouncement makes the draft of revision a.Rev live, as a's
// Published, BarUntil, NoticeID and SentBy say.
func PublishAnnouncement(ctx context.Context, q Q, a Announcement) error {
	res, err := q.Exec(ctx, `UPDATE announcements SET state = ?, published = ?, bar_until = ?, notice_id = ?, sent_by = ?, updated = ?
		WHERE id = ? AND state = ? AND rev = ?`,
		AnnouncementLive, ms(a.Published), nullMS(a.BarUntil), a.NoticeID, a.SentBy, ms(a.Published), a.ID, AnnouncementDraft, a.Rev)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// SetAnnouncementBarUntil moves the end of the bar of a live announcement that
// has one.
func SetAnnouncementBarUntil(ctx context.Context, q Q, id string, until, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE announcements SET bar_until = ?, updated = ? WHERE id = ? AND state = ? AND bar = 1`, ms(until), ms(now), id, AnnouncementLive)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// WithdrawAnnouncement takes a live announcement back.
func WithdrawAnnouncement(ctx context.Context, q Q, id string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE announcements SET state = ?, withdrawn = ?, updated = ? WHERE id = ? AND state = ?`,
		AnnouncementWithdrawn, ms(now), ms(now), id, AnnouncementLive)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// AnnouncementMarks are what one person has read: by announcement id, whether
// they closed its bar too.
func AnnouncementMarks(ctx context.Context, q Q, userID string) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT announcement_id, closed_at FROM announcement_reads WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]bool
	for rows.Next() {
		var id string
		var closed sql.NullInt64
		if err := rows.Scan(&id, &closed); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[id] = closed.Valid
	}
	return out, rows.Err()
}

// MarkAnnouncementRead records that a person read an announcement and, with
// close, closed its bar. What was recorded first is kept.
func MarkAnnouncementRead(ctx context.Context, q Q, userID, id string, close bool, now time.Time) error {
	var closed any
	if close {
		closed = ms(now)
	}
	_, err := q.Exec(ctx, `INSERT INTO announcement_reads (user_id, announcement_id, read_at, closed_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_id, announcement_id) DO UPDATE SET closed_at = COALESCE(announcement_reads.closed_at, excluded.closed_at)`,
		userID, id, ms(now), closed)
	return err
}

// CountAnnouncementReads is how many people read one.
func CountAnnouncementReads(ctx context.Context, q Q, id string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM announcement_reads WHERE announcement_id = ?`, id).Scan(&n)
	return n, err
}

// AccountsOfLanguage is the accounts of the server that are not deleted and
// have one language ("" for none known).
type AccountsOfLanguage struct {
	Lang             string
	People, Disabled int64
}

// AccountLanguages counts every account that is not deleted by language: who an
// announcement to everyone reaches.
func AccountLanguages(ctx context.Context, q Q) ([]AccountsOfLanguage, error) {
	rows, err := q.Query(ctx, `SELECT lang, COUNT(*), SUM(CASE WHEN disabled <> 0 THEN 1 ELSE 0 END) FROM users WHERE deleted_at IS NULL GROUP BY lang ORDER BY lang`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountsOfLanguage
	for rows.Next() {
		var l AccountsOfLanguage
		if err := rows.Scan(&l.Lang, &l.People, &l.Disabled); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// How long announcements are kept after they were sent: the marks of reading
// as long as they are in the notification center, the announcement a year.
const (
	AnnouncementShown = NotifyKeep
	AnnouncementKeep  = 365 * 24 * time.Hour
)

// TrimAnnouncements is the daily clean-up, in batches: the marks of those that
// left the center, then the announcements past their year (their texts,
// targets and mail state go with them).
func TrimAnnouncements(ctx context.Context, q Q, now time.Time) (int64, error) {
	var total int64
	for _, step := range []struct {
		query string
		bound time.Time
	}{
		{`DELETE FROM announcement_reads WHERE (user_id, announcement_id) IN (SELECT r.user_id, r.announcement_id FROM announcement_reads r
			JOIN announcements a ON a.id = r.announcement_id WHERE a.published < ? LIMIT ?)`, now.Add(-AnnouncementShown)},
		{`DELETE FROM announcements WHERE id IN (SELECT id FROM announcements WHERE published < ? LIMIT ?)`, now.Add(-AnnouncementKeep)},
	} {
		for {
			res, err := q.Exec(ctx, step.query, ms(step.bound), AuditTrimBatch)
			if err != nil {
				return total, err
			}
			n, _ := res.RowsAffected()
			total += n
			if n < AuditTrimBatch || ctx.Err() != nil {
				break
			}
		}
	}
	return total, ctx.Err()
}
