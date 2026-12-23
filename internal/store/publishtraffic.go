package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// What public sites sent and how often they were opened, by day and space
// (schema.sql: publish_traffic).

const (
	// PublishTrafficDays is how many days are kept, today among them.
	PublishTrafficDays = 35
	// TrafficSeriesDays is how many days the administrators see day by day, and
	// the longest period.
	TrafficSeriesDays = 30
)

// Traffic is what one site did: the bytes of everything sent, the part of it
// that was pictures and other attachments, and how often a page was opened.
type Traffic struct{ Sent, Pictures, Downloads, Views int64 }

// Add adds o to t.
func (t *Traffic) Add(o Traffic) {
	t.Sent += o.Sent
	t.Pictures += o.Pictures
	t.Downloads += o.Downloads
	t.Views += o.Views
}

// AddPublishTraffic adds to a space's day (a UsageDay), making it when there is
// none: one statement, as AddUsageDaily.
func AddPublishTraffic(ctx context.Context, q Q, day, spaceID string, t Traffic) error {
	_, err := q.Exec(ctx, `INSERT INTO publish_traffic(day, space_id, sent, pictures, downloads, views) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (day, space_id) DO UPDATE SET sent = publish_traffic.sent + excluded.sent,
		pictures = publish_traffic.pictures + excluded.pictures, downloads = publish_traffic.downloads + excluded.downloads,
		views = publish_traffic.views + excluded.views`,
		day, spaceID, t.Sent, t.Pictures, t.Downloads, t.Views)
	return err
}

// PrunePublishTraffic deletes the days that are no longer kept at now.
func PrunePublishTraffic(ctx context.Context, q Q, now time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM publish_traffic WHERE day < ?`, UsageDay(now.UTC().AddDate(0, 0, 1-PublishTrafficDays)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// trafficDay is the UsageDay ago days before now.
func trafficDay(now time.Time, ago int) string { return UsageDay(now.UTC().AddDate(0, 0, -ago)) }

// The periods, by name: how many days each has, today among them.
var trafficPeriods = map[string]int{"today": 1, "days7": 7, "days30": TrafficSeriesDays}

// The names ListPublishTraffic accepts, the first of each the default ("" asks
// for it; State "" keeps every site).
var (
	TrafficPeriods = []string{"today", "days7", "days30"}
	TrafficSorts   = []string{"sent", "views", "pictures", "downloads", "name"}
	TrafficStates  = []string{"up", "down", "none"}
)

// The counters' key is (day, space_id). With the days named one by one, a
// query that also names its spaces looks up each pair; with a range of days it
// reads every row of those days. The pairs are quicker up to about this many
// spaces (SQLite, 30 days).
const trafficFewSpaces = 2000

// trafficDaysIn is the condition that day is one of the 30 that end at now,
// each named.
func trafficDaysIn(now time.Time) (string, []any) {
	args := make([]any, TrafficSeriesDays)
	for i := range args {
		args[i] = trafficDay(now, i)
	}
	return "day IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")", args
}

// trafficDays is the condition on day for the 30 days of the spaces of s that
// cond keeps: named one by one when there are few such spaces, which few
// reports, else a range.
func trafficDays(ctx context.Context, q Q, now time.Time, cond string, condArgs []any) (days string, args []any, few bool, err error) {
	var n int
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 AS one FROM spaces s WHERE `+cond+` LIMIT ?) f`,
		append(append([]any(nil), condArgs...), trafficFewSpaces+1)...).Scan(&n)
	if err != nil {
		return "", nil, false, err
	}
	if n > trafficFewSpaces {
		return "day >= ? AND day <= ?", []any{trafficDay(now, TrafficSeriesDays-1), trafficDay(now, 0)}, false, nil
	}
	days, args = trafficDaysIn(now)
	return days, args, true, nil
}

// TrafficSite is a site of the administrators' views of traffic.
type TrafficSite struct {
	SpaceID, Name, TenantID string
	// Icon is spaces.icon as kept.
	Icon string
	// Slug is "" when nothing is public under a name now; a site taken down
	// keeps the name it has.
	Slug string
	// DownBy is whose takedown it is (ReportToOrganisation or ReportToSite), "" when not down.
	DownBy string
}

const trafficSiteCols = `s.id AS space_id, s.name AS name, s.name_key AS name_key, s.tenant_id AS tenant_id, s.icon AS icon,
	` + trafficSlug + ` AS slug, COALESCE(d.layer, '') AS down_by`

// trafficSlug is the public name a view gives: that of a site that is switched
// on in a space that serves (neither disabled nor archived), or of one taken
// down. A name that is only kept is not given.
const trafficSlug = `CASE WHEN d.space_id IS NOT NULL THEN COALESCE(p.slug, '')
		WHEN p.site = 1 AND s.disabled = 0 AND s.archived_at = 0 THEN p.slug ELSE '' END`

const trafficSiteJoins = ` LEFT JOIN space_publish p ON p.space_id = s.id LEFT JOIN publish_takedowns d ON d.space_id = s.id`

// GetTrafficSite is one space of the scope as the views of traffic name it, or
// ErrNotFound.
func GetTrafficSite(ctx context.Context, q Q, sc Scope, spaceID string) (TrafficSite, error) {
	cond, args := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	var v TrafficSite
	var nameKey string
	err := q.QueryRow(ctx, `SELECT `+trafficSiteCols+` FROM spaces s`+trafficSiteJoins+` WHERE s.id = ? AND `+cond,
		append([]any{spaceID}, args...)...).Scan(&v.SpaceID, &v.Name, &nameKey, &v.TenantID, &v.Icon, &v.Slug, &v.DownBy)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrNotFound
	}
	return v, err
}

// TrafficFilter picks a page of ListPublishTraffic. The values are those of
// TrafficPeriods, TrafficSorts and TrafficStates.
type TrafficFilter struct {
	Period, Sort, State string
	// Order is "asc" or "desc", "" for the default of the sort.
	Order string
	// Query keeps the sites whose space's name or public name (the Slug of the
	// row) contains it, ignoring case.
	Query string
	After string
	Limit int
}

// TrafficRow is one site of the list.
type TrafficRow struct {
	TrafficSite
	// Now is the period, Before the same number of days just before it (zero
	// for days30, where those are not all kept).
	Now, Before Traffic
}

// ListPublishTraffic returns a page of the sites of the scope that sent
// something or were opened in the 30 days that end at now; how many sites the
// filter keeps; how many sites of the scope, filtered or not, sent something or
// were opened in the period; and the cursor of the next page ("" at the end).
// All are of one statement, so the counters are summed once. A space in the
// recycle bin or deleted for good has no row in spaces and is left out; its
// counters stay, so a restored one is listed with them again.
//
// Sites with equal sort values are ordered by the bytes sent in the 30 days,
// most first, then by id. The cursor holds those three, so the walk goes on
// while the numbers change: a site that moved may be missed or repeated.
func ListPublishTraffic(ctx context.Context, q Q, sc Scope, now time.Time, f TrafficFilter) (out []TrafficRow, count, active int64, next string, err error) {
	fail := func(err error) ([]TrafficRow, int64, int64, string, error) { return nil, 0, 0, "", err }
	days, ok := trafficPeriods[f.Period]
	if !ok {
		return fail(ErrBadFilter)
	}
	cols := map[string]string{"sent": "n_sent", "views": "n_views", "pictures": "n_pictures", "downloads": "n_downloads", "name": "name_key"}
	key, ok := cols[f.Sort]
	if !ok {
		return fail(ErrBadFilter)
	}
	order := f.Order
	if order == "" {
		order = "desc"
		if f.Sort == "name" {
			order = "asc"
		}
	}
	if order != "asc" && order != "desc" {
		return fail(ErrBadFilter)
	}

	// What q and state keep, in terms of the columns of x below.
	keep, keepArgs := "1 = 1", []any(nil)
	if f.Query != "" {
		pat := "%" + likeEscape(FoldName(f.Query)) + "%"
		keep = `(name_key LIKE ? ESCAPE '\' OR slug LIKE ? ESCAPE '\')`
		keepArgs = []any{pat, pat}
	}
	switch f.State {
	case "":
	case "up":
		keep += ` AND down_by = '' AND slug <> ''`
	case "down":
		keep += ` AND down_by <> ''`
	case "none":
		keep += ` AND down_by = '' AND slug = ''`
	default:
		return fail(ErrBadFilter)
	}

	// The kind of list, period, sort and order a cursor is for.
	tag := "traffic." + f.Period + "." + f.Sort + "." + order
	after, afterArgs := "", []any(nil)
	if f.After != "" {
		val, sent30, id, ok := parseTrafficCursor(tag, f.After)
		if !ok {
			return fail(ErrBadCursor)
		}
		var v any = val
		if f.Sort != "name" {
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return fail(ErrBadCursor)
			}
			v = n
		}
		cmp := ">"
		if order == "desc" {
			cmp = "<"
		}
		after = ` AND (` + key + ` ` + cmp + ` ? OR (` + key + ` = ? AND (sent30 < ? OR (sent30 = ? AND space_id > ?))))`
		afterArgs = []any{v, v, sent30, sent30, id}
	}

	// The days of the period and of the one before it; a range that is empty for
	// days30, which has none before it.
	today := trafficDay(now, 0)
	from := trafficDay(now, days-1)
	beforeFrom, beforeTo := "", ""
	if days < TrafficSeriesDays {
		beforeFrom, beforeTo = trafficDay(now, 2*days-1), trafficDay(now, days)
	}
	var args []any
	var sums []string
	for _, p := range []struct{ prefix, from, to string }{{"n_", from, today}, {"b_", beforeFrom, beforeTo}} {
		for _, c := range []string{"sent", "pictures", "downloads", "views"} {
			sums = append(sums, `CAST(SUM(CASE WHEN day >= ? AND day <= ? THEN `+c+` ELSE 0 END) AS BIGINT) AS `+p.prefix+c)
			args = append(args, p.from, p.to)
		}
	}

	// A scope of few spaces is applied before the days are summed, so that the
	// rows of others are not read. With many, naming them costs more than it
	// saves, and the join below leaves out the others.
	cond, condArgs := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	among, amongArgs := "day >= ? AND day <= ?", []any{trafficDay(now, TrafficSeriesDays-1), today}
	if !sc.All() {
		days, daysArgs, few, err := trafficDays(ctx, q, now, cond, condArgs)
		if err != nil {
			return fail(err)
		}
		if few {
			among = days + ` AND space_id IN (SELECT s.id FROM spaces s WHERE ` + cond + `)`
			amongArgs = append(daysArgs, condArgs...)
		}
	}
	args = append(args, amongArgs...)
	args = append(args, condArgs...)
	args = append(args, keepArgs...) // the count
	args = append(args, keepArgs...) // the page
	args = append(args, afterArgs...)
	// One more than asked for says whether there is another page.
	args = append(args, f.Limit+1)

	// x, the sites with their sums, is made once; c counts it and page is cut
	// from it. c is one row whatever the page holds, so an empty page still has
	// the counts: its one row has no space id.
	names := []string{"space_id", "name", "name_key", "tenant_id", "icon", "slug", "down_by",
		"n_sent", "n_pictures", "n_downloads", "n_views", "b_sent", "b_pictures", "b_downloads", "b_views", "sent30"}
	var sel strings.Builder
	for i, c := range names {
		zero := `''`
		if i >= 7 { // the numbers
			zero = `0`
		}
		sel.WriteString(`, COALESCE(page.` + c + `, ` + zero + `)`)
	}
	dir := strings.ToUpper(order)
	rows, err := q.Query(ctx, `WITH x AS MATERIALIZED (
			SELECT `+trafficSiteCols+`, t.n_sent, t.n_pictures, t.n_downloads, t.n_views,
				t.b_sent, t.b_pictures, t.b_downloads, t.b_views, t.sent30
			FROM (SELECT space_id, `+strings.Join(sums, ", ")+`, CAST(SUM(sent) AS BIGINT) AS sent30
				FROM publish_traffic WHERE `+among+` GROUP BY space_id HAVING SUM(sent) > 0 OR SUM(views) > 0) t
			JOIN spaces s ON s.id = t.space_id`+trafficSiteJoins+`
			WHERE `+cond+`)
		SELECT c.kept, c.active`+sel.String()+`
		FROM (SELECT CAST(COALESCE(SUM(CASE WHEN `+keep+` THEN 1 ELSE 0 END), 0) AS BIGINT) AS kept,
				CAST(COALESCE(SUM(CASE WHEN n_sent > 0 OR n_views > 0 THEN 1 ELSE 0 END), 0) AS BIGINT) AS active FROM x) c
		LEFT JOIN (SELECT * FROM x WHERE `+keep+after+`
			ORDER BY `+key+` `+dir+`, sent30 DESC, space_id ASC LIMIT ?) page ON 1 = 1
		ORDER BY page.`+key+` `+dir+`, page.sent30 DESC, page.space_id ASC`, args...)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	var cursors []string
	for rows.Next() {
		var v TrafficRow
		var nameKey string
		var sent30 int64
		if err := rows.Scan(&count, &active, &v.SpaceID, &v.Name, &nameKey, &v.TenantID, &v.Icon, &v.Slug, &v.DownBy,
			&v.Now.Sent, &v.Now.Pictures, &v.Now.Downloads, &v.Now.Views,
			&v.Before.Sent, &v.Before.Pictures, &v.Before.Downloads, &v.Before.Views, &sent30); err != nil {
			return fail(err)
		}
		if v.SpaceID == "" {
			continue // the row of an empty page
		}
		val := nameKey
		if f.Sort != "name" {
			n := map[string]int64{"sent": v.Now.Sent, "views": v.Now.Views, "pictures": v.Now.Pictures, "downloads": v.Now.Downloads}[f.Sort]
			val = strconv.FormatInt(n, 10)
		}
		cursors = append(cursors, tag+":"+val+":"+strconv.FormatInt(sent30, 10)+":"+v.SpaceID)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if len(out) > f.Limit {
		out, next = out[:f.Limit], cursors[f.Limit-1]
	}
	return out, count, active, next, nil
}

// parseTrafficCursor reads "tag:value:sent30:id"; the value, a name, may have
// colons of its own.
func parseTrafficCursor(tag, cursor string) (val string, sent30 int64, id string, ok bool) {
	rest, ok := strings.CutPrefix(cursor, tag+":")
	if !ok {
		return "", 0, "", false
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 || i == len(rest)-1 {
		return "", 0, "", false
	}
	rest, id = rest[:i], rest[i+1:]
	if i = strings.LastIndex(rest, ":"); i < 0 {
		return "", 0, "", false
	}
	sent30, err := strconv.ParseInt(rest[i+1:], 10, 64)
	return rest[:i], sent30, id, err == nil
}

// PublishTrafficSeries is the sum of the sites of the scope for each of the 30
// days that end at now, the oldest first; with a space id, of that site only.
func PublishTrafficSeries(ctx context.Context, q Q, sc Scope, now time.Time, spaceID string) ([]Traffic, error) {
	out := make([]Traffic, TrafficSeriesDays)
	at := map[string]int{}
	for i := range out {
		at[trafficDay(now, TrafficSeriesDays-1-i)] = i
	}
	cond, args := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	if spaceID != "" {
		cond += ` AND s.id = ?`
		args = append(args, spaceID)
	}
	daysCond, daysArgs, _, err := trafficDays(ctx, q, now, cond, args)
	if err != nil {
		return nil, err
	}
	// The spaces are listed once; a join would look up the space of every row.
	rows, err := q.Query(ctx, `SELECT day, CAST(SUM(sent) AS BIGINT), CAST(SUM(pictures) AS BIGINT),
			CAST(SUM(downloads) AS BIGINT), CAST(SUM(views) AS BIGINT)
		FROM publish_traffic WHERE `+daysCond+` AND space_id IN (SELECT s.id FROM spaces s WHERE `+cond+`) GROUP BY day`,
		append(daysArgs, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var v Traffic
		if err := rows.Scan(&day, &v.Sent, &v.Pictures, &v.Downloads, &v.Views); err != nil {
			return nil, err
		}
		if i, ok := at[day]; ok {
			out[i] = v
		}
	}
	return out, rows.Err()
}

// TrafficPeriod sums the days of a series (PublishTrafficSeries) that make the
// period, and those of the same length just before it; before is nil when the
// series does not have them all.
func TrafficPeriod(series []Traffic, period string) (now Traffic, before *Traffic) {
	days, n := trafficPeriods[period], len(series)
	for _, v := range series[n-days:] {
		now.Add(v)
	}
	if 2*days <= n {
		before = &Traffic{}
		for _, v := range series[n-2*days : n-days] {
			before.Add(v)
		}
	}
	return now, before
}

// PublishTrafficDaysSent is the bytes sent by each of the sites in each of the
// 30 days that end at now, the oldest first: one query, however many sites.
func PublishTrafficDaysSent(ctx context.Context, q Q, now time.Time, ids []string) (map[string][]int64, error) {
	out := map[string][]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	at := map[string]int{}
	for i := range TrafficSeriesDays {
		at[trafficDay(now, TrafficSeriesDays-1-i)] = i
	}
	daysCond, args := trafficDaysIn(now) // at most a page of spaces
	for _, id := range ids {
		out[id] = make([]int64, TrafficSeriesDays)
		args = append(args, id)
	}
	rows, err := q.Query(ctx, `SELECT space_id, day, sent FROM publish_traffic WHERE `+daysCond+` AND space_id IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, day string
		var sent int64
		if err := rows.Scan(&id, &day, &sent); err != nil {
			return nil, err
		}
		if i, ok := at[day]; ok {
			out[id][i] = sent
		}
	}
	return out, rows.Err()
}
