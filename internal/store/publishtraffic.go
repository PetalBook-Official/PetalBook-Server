package store

import (
	"context"
	"time"
)

// What public sites sent, by day and space (schema.sql: publish_traffic).

// PublishTrafficDays is how many days are kept, today among them.
const PublishTrafficDays = 35

// Traffic is the bytes of one site: everything sent, and the part of it that
// was pictures and other attachments.
type Traffic struct{ Sent, Pictures, Downloads int64 }

// AddPublishTraffic adds to a space's day (a UsageDay), making it when there is
// none: one statement, as AddUsageDaily.
func AddPublishTraffic(ctx context.Context, q Q, day, spaceID string, t Traffic) error {
	_, err := q.Exec(ctx, `INSERT INTO publish_traffic(day, space_id, sent, pictures, downloads) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (day, space_id) DO UPDATE SET sent = publish_traffic.sent + excluded.sent,
		pictures = publish_traffic.pictures + excluded.pictures, downloads = publish_traffic.downloads + excluded.downloads`,
		day, spaceID, t.Sent, t.Pictures, t.Downloads)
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

// SiteTraffic is one site of the administrators' list.
type SiteTraffic struct {
	SpaceID, Name, TenantID string
	// Slug is "" when the space has no public name now.
	Slug string
	// DownBy is whose takedown it is (ReportToOrganisation or ReportToSite), "" when not down.
	DownBy        string
	Today, Days30 Traffic
}

// ListPublishTraffic returns up to limit sites of the scope that sent something
// in the 30 days that end at now, most first: by today's bytes, or by30 by
// those of the 30 days, ties by the other and then by id. A space in the
// recycle bin or deleted for good has no row in spaces and is left out; its
// counters stay, so a restored one is listed with them again.
func ListPublishTraffic(ctx context.Context, q Q, sc Scope, now time.Time, by30 bool, limit int) ([]SiteTraffic, error) {
	today, from := UsageDay(now), UsageDay(now.UTC().AddDate(0, 0, -29))
	order := `t.sent1 DESC, t.sent30 DESC`
	if by30 {
		order = `t.sent30 DESC, t.sent1 DESC`
	}
	cond, condArgs := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	args := []any{today, today, today, from, today}
	args = append(append(args, condArgs...), limit)
	rows, err := q.Query(ctx, `SELECT t.space_id, s.name, s.tenant_id, COALESCE(p.slug, ''),
			COALESCE(d.layer, ''), t.sent1, t.pictures1, t.downloads1, t.sent30, t.pictures30, t.downloads30
		FROM (SELECT space_id,
				CAST(SUM(CASE WHEN day = ? THEN sent ELSE 0 END) AS BIGINT) AS sent1,
				CAST(SUM(CASE WHEN day = ? THEN pictures ELSE 0 END) AS BIGINT) AS pictures1,
				CAST(SUM(CASE WHEN day = ? THEN downloads ELSE 0 END) AS BIGINT) AS downloads1,
				CAST(SUM(sent) AS BIGINT) AS sent30, CAST(SUM(pictures) AS BIGINT) AS pictures30, CAST(SUM(downloads) AS BIGINT) AS downloads30
			FROM publish_traffic WHERE day >= ? AND day <= ? GROUP BY space_id) t
		JOIN spaces s ON s.id = t.space_id
		LEFT JOIN space_publish p ON p.space_id = s.id
		LEFT JOIN publish_takedowns d ON d.space_id = t.space_id
		WHERE `+cond+`
		ORDER BY `+order+`, t.space_id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SiteTraffic
	for rows.Next() {
		var v SiteTraffic
		if err := rows.Scan(&v.SpaceID, &v.Name, &v.TenantID, &v.Slug, &v.DownBy,
			&v.Today.Sent, &v.Today.Pictures, &v.Today.Downloads, &v.Days30.Sent, &v.Days30.Pictures, &v.Days30.Downloads); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
