package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Crash reports (Core's docs/design/apps.md §13). Equal crashes are one row.

const (
	// CrashReportKeep is how long after it was last seen a crash is kept.
	CrashReportKeep = 90 * 24 * time.Hour
	// CrashReportRows is how many different crashes are kept.
	CrashReportRows = 1000
)

// ErrCrashReportsFull: as many crashes are kept as may be, and every one of them was sent more than once.
var ErrCrashReportsFull = errors.New("store: no room for another crash report")

// CrashReport is one row: a crash, how often it was sent and the newest report of it (JSON).
type CrashReport struct {
	ID, Signature, App, Version, Kind, Message, Report string
	Count                                              int64
	First, Last                                        time.Time
}

// AddCrashReport counts r's crash, keeping r as its newest report; a crash not seen before gets a row, for which,
// with CrashReportRows rows kept, the longest unseen of those sent once makes room. It runs in a transaction.
func AddCrashReport(ctx context.Context, q Q, r CrashReport, now time.Time) error {
	add := func() (bool, error) {
		res, err := q.Exec(ctx, `UPDATE crash_reports SET times = times + 1, last_seen = ?, message = ?, report = ? WHERE signature = ?`,
			now.UnixMilli(), r.Message, r.Report, r.Signature)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n > 0, err
	}
	if done, err := add(); done || err != nil {
		return err
	}
	var rows int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM crash_reports`).Scan(&rows); err != nil {
		return err
	}
	if rows >= CrashReportRows {
		res, err := q.Exec(ctx, `DELETE FROM crash_reports WHERE id = (SELECT id FROM crash_reports WHERE times = 1 ORDER BY last_seen, id LIMIT 1)`)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrCrashReportsFull
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO crash_reports(id, signature, app, version, kind, message, report, times, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
		ON CONFLICT (signature) DO UPDATE SET times = crash_reports.times + 1, last_seen = excluded.last_seen, message = excluded.message, report = excluded.report`,
		r.ID, r.Signature, r.App, r.Version, r.Kind, r.Message, r.Report, now.UnixMilli(), now.UnixMilli())
	return err
}

const crashReportCols = `id, signature, app, version, kind, message, report, times, first_seen, last_seen`

// CrashReportListSQL is the list of crashes, the last seen first; after: those behind a row (its last_seen twice
// and its id).
func CrashReportListSQL(after bool) string {
	where := ""
	if after {
		where = ` WHERE last_seen < ? OR (last_seen = ? AND id < ?)`
	}
	return `SELECT ` + crashReportCols + ` FROM crash_reports` + where + ` ORDER BY last_seen DESC, id DESC LIMIT ?`
}

func scanCrashReport(row interface{ Scan(...any) error }) (CrashReport, error) {
	var r CrashReport
	var first, last int64
	err := row.Scan(&r.ID, &r.Signature, &r.App, &r.Version, &r.Kind, &r.Message, &r.Report, &r.Count, &first, &last)
	r.First, r.Last = time.UnixMilli(first).UTC(), time.UnixMilli(last).UTC()
	return r, err
}

// ListCrashReports lists at most limit crashes, the last seen first, behind (seen, id) when id is not "".
func ListCrashReports(ctx context.Context, q Q, seen int64, id string, limit int) ([]CrashReport, error) {
	args := []any{limit}
	if id != "" {
		args = []any{seen, seen, id, limit}
	}
	rows, err := q.Query(ctx, CrashReportListSQL(id != ""), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CrashReport
	for rows.Next() {
		r, err := scanCrashReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetCrashReport reads one crash; ErrNotFound when there is none of that id.
func GetCrashReport(ctx context.Context, q Q, id string) (CrashReport, error) {
	r, err := scanCrashReport(q.QueryRow(ctx, `SELECT `+crashReportCols+` FROM crash_reports WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return CrashReport{}, ErrNotFound
	}
	return r, err
}

// DeleteCrashReport deletes one crash; ErrNotFound when there is none of that id.
func DeleteCrashReport(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM crash_reports WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PruneCrashReports deletes the crashes last seen before `before`.
func PruneCrashReports(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM crash_reports WHERE last_seen < ?`, before.UnixMilli())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
