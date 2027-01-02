package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"petalbook.app/server/internal/clientinfo"
)

// Crash reports (Core's docs/design/apps.md §13). Equal crashes are one row.

const (
	// CrashReportKeep is how long after it was last seen a crash is kept.
	CrashReportKeep = 90 * 24 * time.Hour
	// CrashReportRows is how many different crashes are kept.
	CrashReportRows = 1000
	// CrashReportNotes is how many of the people's words one crash keeps, the newest.
	CrashReportNotes = 10
)

// crashLock is the first key of the advisory lock under which the crash reports are changed (PostgreSQL; SQLite has
// one writer): counting the rows, making room and adding one are one step.
const crashLock = 727274004

// CrashNote is what a person said they were doing.
type CrashNote struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

// CrashReport is one row: a crash, how often it was sent, the first and the newest report of it (JSON) and what the
// people who sent it said.
type CrashReport struct {
	ID, Signature, App, Kind, Message, Place string
	// The lowest and the highest version it was sent from, where versions compare; else the first and the latest.
	FirstVersion, Version string
	Report, FirstReport   string
	Notes                 []CrashNote
	Count                 int64
	First, Last           time.Time
	// When an administrator marked it solved, zero while it is open, and the highest version it had then.
	Solved        time.Time
	SolvedVersion string
	// Returned: it was sent again after it was solved.
	Returned bool
}

func lockCrashReports(ctx context.Context, q Q) error {
	if !isPostgres(q) {
		return nil
	}
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock(?, ?)`, crashLock, 0)
	return err
}

// precedes: a is known to be older than b.
func precedes(a, b string) bool {
	return clientinfo.IsVersion(a) && clientinfo.IsVersion(b) && clientinfo.CompareVersions(a, b) < 0
}

// AddCrashReport counts r's crash, keeping r.Report as its newest report and note, when not "", among the words of
// it. A solved crash is open again unless r.Version is known to be older than the one it was solved in. A crash not
// seen before gets a row, for which, with CrashReportRows rows kept, one makes room: a solved one, then the one sent
// least often, then the longest unseen. It runs in a transaction of its caller's.
func AddCrashReport(ctx context.Context, q Q, r CrashReport, note string, now time.Time) error {
	if err := lockCrashReports(ctx, q); err != nil {
		return err
	}
	var first, latest, notes, solvedVersion string
	var solved int64
	var returned int
	err := q.QueryRow(ctx, `SELECT first_version, version, notes, solved_at, solved_version, returned FROM crash_reports WHERE signature = ?`,
		r.Signature).Scan(&first, &latest, &notes, &solved, &solvedVersion, &returned)
	seen := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	words := []CrashNote{}
	if seen {
		if err := json.Unmarshal([]byte(notes), &words); err != nil {
			return err
		}
	}
	if note != "" {
		words = append(words, CrashNote{Text: note, At: now.UnixMilli()})
		words = words[max(0, len(words)-CrashReportNotes):]
	}
	kept, err := json.Marshal(words)
	if err != nil {
		return err
	}
	if seen {
		switch {
		case !clientinfo.IsVersion(r.Version) || !clientinfo.IsVersion(latest):
			latest = r.Version
		case precedes(latest, r.Version):
			latest = r.Version
		case precedes(r.Version, first):
			first = r.Version
		}
		if solved > 0 && !precedes(r.Version, solvedVersion) {
			solved, solvedVersion, returned = 0, "", 1
		}
		_, err := q.Exec(ctx, `UPDATE crash_reports SET times = times + 1, last_seen = ?, message = ?, place = ?, report = ?, notes = ?,
			first_version = ?, version = ?, solved_at = ?, solved_version = ?, returned = ? WHERE signature = ?`,
			now.UnixMilli(), r.Message, r.Place, r.Report, string(kept), first, latest, solved, solvedVersion, returned, r.Signature)
		return err
	}
	var rows int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM crash_reports`).Scan(&rows); err != nil {
		return err
	}
	if rows >= CrashReportRows {
		if _, err := q.Exec(ctx, `DELETE FROM crash_reports WHERE id IN (SELECT id FROM crash_reports
			ORDER BY CASE WHEN solved_at > 0 THEN 0 ELSE 1 END, times, last_seen, id LIMIT ?)`, rows-CrashReportRows+1); err != nil {
			return err
		}
	}
	_, err = q.Exec(ctx, `INSERT INTO crash_reports(id, signature, app, kind, message, place, first_version, version, report, first_report,
		notes, times, first_seen, last_seen) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		r.ID, r.Signature, r.App, r.Kind, r.Message, r.Place, r.Version, r.Version, r.Report, r.Report, string(kept), now.UnixMilli(), now.UnixMilli())
	return err
}

// The columns of a crash in a list: the reports are not read there.
const crashItemCols = `id, signature, app, kind, message, place, first_version, version, times, first_seen, last_seen, solved_at, solved_version, returned`

func scanCrashReport(row interface{ Scan(...any) error }, more ...any) (CrashReport, error) {
	var r CrashReport
	var first, last, solved int64
	var returned int
	err := row.Scan(append([]any{&r.ID, &r.Signature, &r.App, &r.Kind, &r.Message, &r.Place, &r.FirstVersion, &r.Version, &r.Count,
		&first, &last, &solved, &r.SolvedVersion, &returned}, more...)...)
	r.First, r.Last, r.Returned = time.UnixMilli(first).UTC(), time.UnixMilli(last).UTC(), returned != 0
	if solved > 0 {
		r.Solved = time.UnixMilli(solved).UTC()
	}
	return r, err
}

// CrashReportFilter is which crashes a list reads: the open or the solved ones, those whose message or place holds
// Query, and, when ID is not "", those behind the row of Seen (its last_seen) and ID.
type CrashReportFilter struct {
	Solved bool
	Query  string
	Seen   int64
	ID     string
	Limit  int
}

// ListCrashReports lists crashes, the last seen first. Report, FirstReport and Notes are not read.
func ListCrashReports(ctx context.Context, q Q, f CrashReportFilter) ([]CrashReport, error) {
	where, args := `solved_at = 0`, []any{}
	if f.Solved {
		where = `solved_at > 0`
	}
	if f.Query != "" {
		like := "%" + likeEscape(f.Query) + "%"
		where += ` AND (lower(message) LIKE lower(?) ESCAPE '\' OR lower(place) LIKE lower(?) ESCAPE '\')`
		args = append(args, like, like)
	}
	if f.ID != "" {
		where += ` AND (last_seen < ? OR (last_seen = ? AND id < ?))`
		args = append(args, f.Seen, f.Seen, f.ID)
	}
	rows, err := q.Query(ctx, `SELECT `+crashItemCols+` FROM crash_reports WHERE `+where+` ORDER BY last_seen DESC, id DESC LIMIT ?`, append(args, f.Limit)...)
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

// CountOpenCrashReports is how many crashes are not solved.
func CountOpenCrashReports(ctx context.Context, q Q) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM crash_reports WHERE solved_at = 0`).Scan(&n)
	return n, err
}

// GetCrashReport reads one crash with its reports and words; ErrNotFound when there is none of that id.
func GetCrashReport(ctx context.Context, q Q, id string) (CrashReport, error) {
	var report, first, notes string
	r, err := scanCrashReport(q.QueryRow(ctx, `SELECT `+crashItemCols+`, report, first_report, notes FROM crash_reports WHERE id = ?`, id),
		&report, &first, &notes)
	if errors.Is(err, sql.ErrNoRows) {
		return CrashReport{}, ErrNotFound
	}
	if err != nil {
		return CrashReport{}, err
	}
	r.Report, r.FirstReport = report, first
	return r, json.Unmarshal([]byte(notes), &r.Notes)
}

// SetCrashReportSolved marks a crash solved, or open again; changed says whether it was not so already. ErrNotFound
// when there is none of that id. It runs in a transaction of its caller's.
func SetCrashReportSolved(ctx context.Context, q Q, id string, solved bool, now time.Time) (changed bool, err error) {
	if err := lockCrashReports(ctx, q); err != nil {
		return false, err
	}
	var at int64
	if err := q.QueryRow(ctx, `SELECT solved_at FROM crash_reports WHERE id = ?`, id).Scan(&at); errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	} else if err != nil {
		return false, err
	}
	switch {
	case (at > 0) == solved:
		return false, nil
	case solved:
		_, err = q.Exec(ctx, `UPDATE crash_reports SET solved_at = ?, solved_version = version, returned = 0 WHERE id = ?`, now.UnixMilli(), id)
	default:
		_, err = q.Exec(ctx, `UPDATE crash_reports SET solved_at = 0, solved_version = '' WHERE id = ?`, id)
	}
	return err == nil, err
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
