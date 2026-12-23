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

// TrafficSite is a site of the administrators' views of traffic.
type TrafficSite struct {
	SpaceID, Name, TenantID string
	// Icon is spaces.icon as kept.
	Icon string
	// Slug is "" when the space has no public name now.
	Slug string
	// DownBy is whose takedown it is (ReportToOrganisation or ReportToSite), "" when not down.
	DownBy string
}

const trafficSiteCols = `s.id AS space_id, s.name AS name, s.name_key AS name_key, s.tenant_id AS tenant_id, s.icon AS icon,
	COALESCE(p.slug, '') AS slug, COALESCE(d.layer, '') AS down_by`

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
	// Query keeps the sites whose space's name or public name contains it,
	// ignoring case.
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
// something or were opened in the 30 days that end at now, how many sites the
// filter keeps, and the cursor of the next page ("" at the end). A space in the
// recycle bin or deleted for good has no row in spaces and is left out; its
// counters stay, so a restored one is listed with them again.
//
// Sites with equal sort values are ordered by the bytes sent in the 30 days,
// most first, then by id. The cursor holds those three, so the walk goes on
// while the numbers change: a site that moved may be missed or repeated.
func ListPublishTraffic(ctx context.Context, q Q, sc Scope, now time.Time, f TrafficFilter) (out []TrafficRow, count int64, next string, err error) {
	days, ok := trafficPeriods[f.Period]
	if !ok {
		return nil, 0, "", ErrBadFilter
	}
	cols := map[string]string{"sent": "n_sent", "views": "n_views", "pictures": "n_pictures", "downloads": "n_downloads", "name": "name_key"}
	key, ok := cols[f.Sort]
	if !ok {
		return nil, 0, "", ErrBadFilter
	}
	order := f.Order
	if order == "" {
		order = "desc"
		if f.Sort == "name" {
			order = "asc"
		}
	}
	if order != "asc" && order != "desc" {
		return nil, 0, "", ErrBadFilter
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
	args = append(args, trafficDay(now, TrafficSeriesDays-1), today)

	where, sargs := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	args = append(args, sargs...)
	if f.Query != "" {
		pat := "%" + likeEscape(FoldName(f.Query)) + "%"
		where += ` AND (s.name_key LIKE ? ESCAPE '\' OR p.slug LIKE ? ESCAPE '\')`
		args = append(args, pat, pat)
	}
	switch f.State {
	case "":
	case "up":
		where += ` AND d.space_id IS NULL AND COALESCE(p.slug, '') <> ''`
	case "down":
		where += ` AND d.space_id IS NOT NULL`
	case "none":
		where += ` AND d.space_id IS NULL AND COALESCE(p.slug, '') = ''`
	default:
		return nil, 0, "", ErrBadFilter
	}
	from30 := ` FROM (SELECT ` + trafficSiteCols + `, t.n_sent, t.n_pictures, t.n_downloads, t.n_views,
			t.b_sent, t.b_pictures, t.b_downloads, t.b_views, t.sent30
		FROM (SELECT space_id, ` + strings.Join(sums, ", ") + `, CAST(SUM(sent) AS BIGINT) AS sent30
			FROM publish_traffic WHERE day >= ? AND day <= ? GROUP BY space_id HAVING SUM(sent) > 0 OR SUM(views) > 0) t
		JOIN spaces s ON s.id = t.space_id` + trafficSiteJoins + `
		WHERE ` + where + `) x`

	// The kind of list, period, sort and order a cursor is for.
	tag := "traffic." + f.Period + "." + f.Sort + "." + order
	pageArgs := append([]any(nil), args...)
	after := ""
	if f.After != "" {
		val, sent30, id, ok := parseTrafficCursor(tag, f.After)
		if !ok {
			return nil, 0, "", ErrBadCursor
		}
		var v any = val
		if f.Sort != "name" {
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				return nil, 0, "", ErrBadCursor
			}
			v = n
		}
		cmp := ">"
		if order == "desc" {
			cmp = "<"
		}
		after = ` WHERE (` + key + ` ` + cmp + ` ? OR (` + key + ` = ? AND (sent30 < ? OR (sent30 = ? AND space_id > ?))))`
		pageArgs = append(pageArgs, v, v, sent30, sent30, id)
	}

	if err := q.QueryRow(ctx, `SELECT COUNT(*)`+from30, args...).Scan(&count); err != nil {
		return nil, 0, "", err
	}
	// One more than asked for says whether there is another page.
	rows, err := q.Query(ctx, `SELECT space_id, name, name_key, tenant_id, icon, slug, down_by,
			n_sent, n_pictures, n_downloads, n_views, b_sent, b_pictures, b_downloads, b_views, sent30`+from30+after+`
		ORDER BY `+key+` `+strings.ToUpper(order)+`, sent30 DESC, space_id ASC LIMIT ?`, append(pageArgs, f.Limit+1)...)
	if err != nil {
		return nil, 0, "", err
	}
	defer rows.Close()
	var cursors []string
	for rows.Next() {
		var v TrafficRow
		var nameKey string
		var sent30 int64
		if err := rows.Scan(&v.SpaceID, &v.Name, &nameKey, &v.TenantID, &v.Icon, &v.Slug, &v.DownBy,
			&v.Now.Sent, &v.Now.Pictures, &v.Now.Downloads, &v.Now.Views,
			&v.Before.Sent, &v.Before.Pictures, &v.Before.Downloads, &v.Before.Views, &sent30); err != nil {
			return nil, 0, "", err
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
		return nil, 0, "", err
	}
	if len(out) > f.Limit {
		out, next = out[:f.Limit], cursors[f.Limit-1]
	}
	return out, count, next, nil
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
		cond += ` AND t.space_id = ?`
		args = append(args, spaceID)
	}
	rows, err := q.Query(ctx, `SELECT t.day, CAST(SUM(t.sent) AS BIGINT), CAST(SUM(t.pictures) AS BIGINT),
			CAST(SUM(t.downloads) AS BIGINT), CAST(SUM(t.views) AS BIGINT)
		FROM publish_traffic t JOIN spaces s ON s.id = t.space_id
		WHERE t.day >= ? AND t.day <= ? AND `+cond+` GROUP BY t.day`,
		append([]any{trafficDay(now, TrafficSeriesDays-1), trafficDay(now, 0)}, args...)...)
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

// CountPublishTrafficSites is how many sites of the scope sent something or
// were opened in the period that ends at now.
func CountPublishTrafficSites(ctx context.Context, q Q, sc Scope, now time.Time, period string) (n int64, err error) {
	cond, args := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	err = q.QueryRow(ctx, `SELECT COUNT(DISTINCT t.space_id) FROM publish_traffic t JOIN spaces s ON s.id = t.space_id
		WHERE t.day >= ? AND t.day <= ? AND (t.sent > 0 OR t.views > 0) AND `+cond,
		append([]any{trafficDay(now, trafficPeriods[period]-1), trafficDay(now, 0)}, args...)...).Scan(&n)
	return n, err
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
	args := []any{trafficDay(now, TrafficSeriesDays-1), trafficDay(now, 0)}
	for _, id := range ids {
		out[id] = make([]int64, TrafficSeriesDays)
		args = append(args, id)
	}
	rows, err := q.Query(ctx, `SELECT space_id, day, sent FROM publish_traffic WHERE day >= ? AND day <= ? AND space_id IN (`+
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
