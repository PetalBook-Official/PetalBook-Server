package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/clientinfo"
)

// The site's announcements (Core's docs/api.md, "Announcements"; which of them
// apply to a person is internal/announce's). One row however many people see
// it: a row for a person is written only when they read or close one.

// The states of an announcement.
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
	// PublishAt is when a scheduled one is sent; a draft keeps it when it was
	// not sent then.
	PublishAt time.Time
	// Name is a template's, "" otherwise.
	Name             string
	NoticeID         string
	Rev              int64
	MadeBy, SentBy   string
	Created, Updated time.Time
	Texts            map[string]AnnouncementText
	Tenants, Users   []string
	// Conditions are JSON as it is kept (internal/announce reads it): "" is
	// not "none" but unreadable, which nobody meets.
	Conditions string
	// Reach is who met them when it was sent; nil before.
	Reach *AnnouncementReach
}

// AnnouncementReach is a number of people and of their devices.
type AnnouncementReach struct {
	People  int64 `json:"people"`
	Devices int64 `json:"devices"`
}

// showingWhere is true of an announcement "a" that is shown at a time: it is
// live, in the notification center, and its bar, where it has one, still runs.
// It takes the arguments showingArgs gives.
const showingWhere = `a.state = 'live' AND a.published > ? AND (a.bar = 0 OR a.bar_until > ?)`

func showingArgs(now time.Time) []any { return []any{ms(now.Add(-AnnouncementShown)), ms(now)} }

// ShowsUntil is when a live announcement stops being shown: with its bar where
// it has one, and in any case when it leaves the notification center. It is
// zero for one that is not live.
func (a Announcement) ShowsUntil() time.Time {
	if a.State != AnnouncementLive {
		return time.Time{}
	}
	end := a.Published.Add(AnnouncementShown)
	if a.Bar && a.BarUntil.Before(end) {
		return a.BarUntil
	}
	return end
}

const announcementCols = `id, tenant_id, state, kind, color, audience, bar, mail, bar_days, lang, starts, ends, zone, published, bar_until, withdrawn, notice_id, rev, made_by, sent_by, created, updated, conditions, reach_people, reach_devices, publish_at, name`

func scanAnnouncement(sc interface{ Scan(...any) error }) (Announcement, error) {
	var a Announcement
	var bar, mail, days, created, updated int64
	var starts, ends, published, barUntil, withdrawn, people, devices, publishAt sql.NullInt64
	err := sc.Scan(&a.ID, &a.Tenant, &a.State, &a.Kind, &a.Color, &a.Audience, &bar, &mail, &days, &a.Lang, &starts, &ends, &a.Zone,
		&published, &barUntil, &withdrawn, &a.NoticeID, &a.Rev, &a.MadeBy, &a.SentBy, &created, &updated, &a.Conditions, &people, &devices, &publishAt, &a.Name)

	if err != nil {
		return a, mapNoRows(err)
	}
	a.Bar, a.Mail, a.BarDays = bar != 0, mail != 0, int(days)
	a.Starts, a.Ends, a.Published, a.BarUntil, a.Withdrawn = nullTime(starts), nullTime(ends), nullTime(published), nullTime(barUntil), nullTime(withdrawn)
	a.Created, a.Updated, a.PublishAt = fromMS(created), fromMS(updated), nullTime(publishAt)
	if people.Valid {
		a.Reach = &AnnouncementReach{people.Int64, devices.Int64}
	}
	return a, nil
}

// InsertAnnouncement adds a draft with its texts and targets. Call it inside Tx.
func InsertAnnouncement(ctx context.Context, q Q, a Announcement) error {
	if _, err := q.Exec(ctx, `INSERT INTO announcements (`+announcementCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, '', ?, ?, '', ?, ?, ?, NULL, NULL, NULL, ?)`,
		a.ID, a.Tenant, a.State, a.Kind, a.Color, a.Audience, b2i(a.Bar), b2i(a.Mail), a.BarDays, a.Lang, nullMS(a.Starts), nullMS(a.Ends), a.Zone,
		a.Rev, a.MadeBy, ms(a.Created), ms(a.Updated), a.Conditions, a.Name); err != nil {
		return err
	}
	if a.State == AnnouncementTemplate {
		if _, err := q.Exec(ctx, `UPDATE announcements SET name_key = ? WHERE id = ?`, TemplateKey(a.Name), a.ID); err != nil {
			return err
		}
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
	res, err := q.Exec(ctx, `UPDATE announcements SET kind = ?, color = ?, audience = ?, bar = ?, mail = ?, bar_days = ?, lang = ?, starts = ?, ends = ?, zone = ?, conditions = ?,
		publish_at = NULL, rev = rev + 1, updated = ? WHERE id = ? AND state = ? AND rev = ?`,
		a.Kind, a.Color, a.Audience, b2i(a.Bar), b2i(a.Mail), a.BarDays, a.Lang, nullMS(a.Starts), nullMS(a.Ends), a.Zone, a.Conditions, ms(a.Updated), a.ID, AnnouncementDraft, a.Rev)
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

// The groups of the administration's list, in their order.
const (
	GroupShowing = "showing"
	GroupDraft   = "draft"
	GroupEnded   = "ended"
)

var announcementGroups = []string{GroupShowing, GroupDraft, GroupEnded}

// groupCol works out the place of the group of a row "a"; it takes showingArgs.
const groupCol = `CASE WHEN ` + showingWhere + ` THEN 0 WHEN a.state IN ('draft', 'scheduled') THEN 1 ELSE 2 END`

// AnnouncementPlace is where a row stands in the administration's list.
type AnnouncementPlace struct {
	Group int
	At    time.Time
	ID    string
}

// PlaceAt is where a stood in the list at now.
func (a Announcement) PlaceAt(now time.Time) AnnouncementPlace {
	switch {
	case a.State == AnnouncementLive && now.Before(a.ShowsUntil()):
		return AnnouncementPlace{0, a.Published, a.ID}
	case a.State == AnnouncementDraft || a.State == AnnouncementScheduled:
		return AnnouncementPlace{1, a.Updated, a.ID}
	}
	return AnnouncementPlace{2, a.Updated, a.ID}
}

// AnnouncementFilter narrows the administration's list.
type AnnouncementFilter struct {
	State string // a state or a group, "" for every one but the templates
	Q     string // part of a title, in any language
	// Now is the time the groups are worked out for: every page of one walk
	// through the list has the same.
	Now time.Time
	// After is the place of the last row of the previous page; nil for the first.
	After *AnnouncementPlace
	Limit int
}

func (f AnnouncementFilter) where() (string, []any) {
	cond, args := `a.tenant_id = ''`, []any(nil)
	if f.State != AnnouncementTemplate {
		cond += ` AND a.state <> 'template'`
	}
	if f.Q != "" {
		cond += ` AND EXISTS (SELECT 1 FROM announcement_texts t WHERE t.announcement_id = a.id AND lower(t.title) LIKE ? ESCAPE '\')`
		args = append(args, "%"+likeEscape(strings.ToLower(f.Q))+"%")
	}
	return cond, args
}

// ListAnnouncements returns the site's announcements: those shown at f.Now,
// the last sent first, then the drafts and then the ended ones, the last
// changed first; one more than Limit at most. The texts hold the title of the
// default language only.
func ListAnnouncements(ctx context.Context, q Q, f AnnouncementFilter) ([]Announcement, error) {
	where, more := f.where()
	args := append(showingArgs(f.Now), more...)
	conds := []string{"1 = 1"}
	if i := slices.Index(announcementGroups, f.State); i >= 0 {
		conds, args = append(conds, `a.grp = ?`), append(args, i)
	} else if f.State != "" {
		conds, args = append(conds, `a.state = ?`), append(args, f.State)
	}
	const placed = `CASE WHEN a.grp = 0 THEN a.published ELSE a.updated END`
	if p := f.After; p != nil {
		conds = append(conds, `(a.grp > ? OR a.grp = ? AND (`+placed+` < ? OR `+placed+` = ? AND a.id > ?))`)
		args = append(args, p.Group, p.Group, ms(p.At), ms(p.At), p.ID)
	}
	return announcementRows(ctx, q, `SELECT `+announcementCols+` FROM (SELECT a.*, `+groupCol+` AS grp FROM announcements a WHERE `+where+`) a
		WHERE `+strings.Join(conds, " AND ")+` ORDER BY a.grp, `+placed+` DESC, a.id LIMIT ?`, append(args, f.Limit+1), false)
}

// CountAnnouncements is how many there are in each group with f's search,
// whatever its state and page.
func CountAnnouncements(ctx context.Context, q Q, f AnnouncementFilter) (map[string]int64, error) {
	f.State = ""
	where, more := f.where()
	rows, err := q.Query(ctx, `SELECT grp, COUNT(*) FROM (SELECT `+groupCol+` AS grp FROM announcements a WHERE `+where+`) g GROUP BY grp`,
		append(showingArgs(f.Now), more...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var grp int
		var n int64
		if err := rows.Scan(&grp, &n); err != nil {
			return nil, err
		}
		out[announcementGroups[grp]] = n
	}
	return out, rows.Err()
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
	names := make([]string, len(out))
	for i, a := range out {
		names[i] = a.ID
	}
	in, ids := idList(names)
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

// DeleteAnnouncementDraft deletes a draft or a template:
// ErrAnnouncementChanged for any other.
func DeleteAnnouncementDraft(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM announcements WHERE id = ? AND state IN (?, ?)`, id, AnnouncementDraft, AnnouncementTemplate)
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

// PublishAnnouncement makes the draft, or the scheduled one, of revision a.Rev live, as a's
// Published, BarUntil, NoticeID, SentBy and Reach say.
func PublishAnnouncement(ctx context.Context, q Q, a Announcement) error {
	var people, devices any
	if a.Reach != nil {
		people, devices = a.Reach.People, a.Reach.Devices
	}
	res, err := q.Exec(ctx, `UPDATE announcements SET state = ?, published = ?, bar_until = ?, notice_id = ?, sent_by = ?, updated = ?, reach_people = ?, reach_devices = ?,
		publish_at = NULL WHERE id = ? AND state = ? AND rev = ?`,
		AnnouncementLive, ms(a.Published), nullMS(a.BarUntil), a.NoticeID, a.SentBy, ms(a.Published), people, devices, a.ID, a.State, a.Rev)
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

// CountAnnouncementReads is how many people read each of these.
func CountAnnouncementReads(ctx context.Context, q Q, ids ...string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	in, args := idList(ids)
	rows, err := q.Query(ctx, `SELECT announcement_id, COUNT(*) FROM announcement_reads WHERE announcement_id IN `+in+` GROUP BY announcement_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

func idList(ids []string) (in string, args []any) {
	args = make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return "(" + strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ") + ")", args
}

// AudienceDays is how recently a device was used to be counted.
const AudienceDays = 30

// AudienceGroup is people an announcement cannot tell apart: the same language
// ("" for none known), the same standing and the same devices.
type AudienceGroup struct {
	Lang string
	// OrgAdmin: an active administrator of an organisation, the personal home not being one.
	OrgAdmin bool
	// Devices are what the clients of one of these people said last. The web's have no version.
	Devices []clientinfo.Client
	People  int64
	// Disabled are the disabled accounts, not among People; they are counted in the group without devices.
	Disabled int64
}

// AudienceGroups counts every account of the server that is not deleted, with
// the devices it used since: a device is a sign-in. It reads each account and
// each of these sign-ins once; what it returns grows with the kinds of people,
// not with their number.
func AudienceGroups(ctx context.Context, q Q, since time.Time) ([]AudienceGroup, error) {
	const orgAdmin = `CASE WHEN u.id IN (SELECT m.user_id FROM tenant_members m JOIN tenants o ON o.id = m.tenant_id WHERE m.role = 'admin' AND m.state = 'active' AND o.disabled = 0 AND m.tenant_id <> '` + DefaultTenantID + `') THEN 1 ELSE 0 END`
	groups := map[string]*AudienceGroup{}
	group := func(lang string, admin int, devices []string) *AudienceGroup {
		key := lang + "\n" + strconv.Itoa(admin) + "\n" + strings.Join(devices, "\n")
		g := groups[key]
		if g == nil {
			g = &AudienceGroup{Lang: lang, OrgAdmin: admin == 1}
			for _, d := range devices {
				p := strings.SplitN(d, "\t", 3)
				g.Devices = append(g.Devices, clientinfo.Client{Platform: p[0], OS: p[1], Version: p[2]})
			}
			groups[key] = g
		}
		return g
	}
	accounts, err := q.Query(ctx, `SELECT lang, org_admin, COUNT(*), SUM(disabled) FROM (SELECT u.lang AS lang, `+orgAdmin+` AS org_admin,
		CASE WHEN u.disabled <> 0 THEN 1 ELSE 0 END AS disabled FROM users u WHERE u.deleted_at IS NULL) p GROUP BY lang, org_admin`)
	if err != nil {
		return nil, err
	}
	defer accounts.Close()
	for accounts.Next() {
		var lang string
		var admin int
		var all, disabled int64
		if err := accounts.Scan(&lang, &admin, &all, &disabled); err != nil {
			return nil, err
		}
		g := group(lang, admin, nil)
		g.People, g.Disabled = all-disabled, disabled
	}
	if err := accounts.Err(); err != nil {
		return nil, err
	}

	rows, err := q.Query(ctx, `SELECT s.user_id, u.lang, `+orgAdmin+`, s.platform, s.os, s.app_version FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.last_used >= ? AND s.method NOT LIKE 'restricted:%' AND u.deleted_at IS NULL AND u.disabled = 0 ORDER BY s.user_id`, ms(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var user, lang string
	var admin int
	var devices []string
	// One person's sign-ins come together: with the last of them the person is
	// moved from those without a device.
	flush := func() {
		if len(devices) == 0 {
			return
		}
		slices.Sort(devices)
		group(lang, admin, devices).People++
		none := group(lang, admin, nil)
		none.People = max(none.People-1, 0) // an account made between the two reads
		devices = devices[:0]
	}
	for rows.Next() {
		var id, l string
		var a int
		var c clientinfo.Client
		if err := rows.Scan(&id, &l, &a, &c.Platform, &c.OS, &c.Version); err != nil {
			return nil, err
		}
		if id != user {
			flush()
			user, lang, admin = id, l, a
		}
		if !c.App() {
			c.OS, c.Version = "", ""
		}
		devices = append(devices, c.Platform+"\t"+c.OS+"\t"+c.Version)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flush()
	out := make([]AudienceGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	return out, nil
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
		{`DELETE FROM announcement_failures WHERE (announcement_id, user_id) IN (SELECT f.announcement_id, f.user_id FROM announcement_failures f
			JOIN announcement_mail m ON m.announcement_id = f.announcement_id WHERE m.ended < ? LIMIT ?)`, now.Add(-MailFailuresKept)},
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

// TemplateKey is what tells two template names apart.
func TemplateKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// CountAnnouncementTemplates counts the site's templates, and those of a name.
func CountAnnouncementTemplates(ctx context.Context, q Q, name string) (all, named int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN name_key = ? THEN 1 ELSE 0 END), 0) FROM announcements
		WHERE tenant_id = '' AND state = 'template'`, TemplateKey(name)).Scan(&all, &named)
	return all, named, err
}

// ScheduleAnnouncement sets the draft of revision a.Rev to be sent at
// a.PublishAt by a.SentBy.
func ScheduleAnnouncement(ctx context.Context, q Q, a Announcement, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE announcements SET state = ?, publish_at = ?, sent_by = ?, updated = ? WHERE id = ? AND state = ? AND rev = ?`,
		AnnouncementScheduled, ms(a.PublishAt), a.SentBy, ms(now), a.ID, AnnouncementDraft, a.Rev)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// UnscheduleAnnouncement makes a scheduled one a draft again, of the next
// revision. missed keeps the time it was to be sent at, which says so.
func UnscheduleAnnouncement(ctx context.Context, q Q, id string, missed bool, now time.Time) error {
	keep := 0
	if missed {
		keep = 1
	}
	res, err := q.Exec(ctx, `UPDATE announcements SET state = ?, publish_at = CASE WHEN ? = 1 THEN publish_at END, sent_by = '', rev = rev + 1, updated = ?
		WHERE id = ? AND state = ?`, AnnouncementDraft, keep, ms(now), id, AnnouncementScheduled)
	if err != nil {
		return err
	}
	return changedOne(res)
}

// ScheduledAnnouncements are the ids of those due at now, and when the next
// after them is (zero: none).
func ScheduledAnnouncements(ctx context.Context, q Q, now time.Time) (due []string, next time.Time, err error) {
	rows, err := q.Query(ctx, `SELECT id, publish_at FROM announcements WHERE state = 'scheduled' ORDER BY publish_at, id LIMIT 100`)
	if err != nil {
		return nil, next, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			return nil, next, err
		}
		if t := fromMS(at); t.After(now) {
			next = t
			break
		}
		due = append(due, id)
	}
	return due, next, rows.Err()
}
