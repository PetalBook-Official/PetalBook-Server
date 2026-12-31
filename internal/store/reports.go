package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"petalbook.app/server/internal/authz"
)

// Reports (Core's docs/api.md, "Reports and content rules"): one row for a target and its handlers, an entry for each
// person who reported it, and up to three copies of what they saw.

// The handlers, states, kinds and copy formats of reports.
const (
	ReportToOrganisation = "organisation"
	ReportToSite         = "site"
	ReportOpen           = "open"
	ReportClosed         = "closed"

	ReportPublicPage = "public_page"
	ReportPublisher  = "publisher"
	ReportPage       = "page"
	ReportSpace      = "space"
	ReportPerson     = "person"

	ReportChildSafety = "child_safety"
	ReportOther       = "other"

	ReportHTML     = "html"
	ReportMarkdown = "markdown"
	ReportFacts    = "facts"
)

// ReportKey is the target_key of a target: its kind and ids. A page and the public page it is served as are two
// targets, since they differ in who may read them, in the copy and in what can be done.
func ReportKey(kind string, ids ...string) string {
	return kind + "|" + strings.Join(ids, "|")
}

// ReportCategories are the categories, in the order of the contract.
var ReportCategories = []string{"spam", "harassment", "hate", "sexual", ReportChildSafety, "violence", "privacy", "copyright", ReportOther}

// The limits of reports.
const (
	// ReportsPerDay is how often a person sends in 24 hours, replacements included.
	ReportsPerDay = 20
	// ReportEntryTexts is how many entries of a report keep their text, and how many the detail answers.
	ReportEntryTexts = 50
	// ReportCopies is how many versions a report keeps: the first stays, past it the newest replaces the one before.
	ReportCopies = 3
	// ReportOverdueCap is the most the number of overdue reports counts to.
	ReportOverdueCap = 100
	// ReportReaders is how many administrators are told of a report.
	ReportReaders = 50
)

var (
	// ErrReportClosed: the report was closed already.
	ErrReportClosed = errors.New("store: report already closed")
	// ErrReportDecision: there is no decision to withdraw (open, closed without action, or overturned already).
	ErrReportDecision = errors.New("store: no decision to withdraw")
	// ErrReportNeedsCopy: a new report would open and the sending brought no copy (the open one that kept this
	// version was closed meanwhile): read the target again.
	ErrReportNeedsCopy = errors.New("store: a new report needs its copy")
)

// ReportLimitError: the person sent ReportsPerDay in the last day; Retry is when the oldest of them leaves it.
type ReportLimitError struct{ Retry time.Time }

func (e *ReportLimitError) Error() string { return "store: too many reports today" }

// Report is one row. Times are milliseconds, 0 for none.
type Report struct {
	ID, To, Tenant, Kind         string
	SpaceID, PageID, Person      string
	TargetKey                    string
	Title, URL, SpaceName, OrgID string
	Category                     string
	Entries                      int64
	LastAt, DueAt                int64
	State                        string
	Actions                      string // comma separated
	Note, ClosedBy               string
	ClosedAt, Overturned         int64
	OverturnedNote               string
	Held                         bool
	Expires, Created             int64
}

// ActionList is Actions as a list, empty (never nil) for none.
func (r Report) ActionList() []string {
	if r.Actions == "" {
		return []string{}
	}
	return strings.Split(r.Actions, ",")
}

// ReportEntry is what one person said, or the words the word filter found (Filter: nobody, and a word a line).
type ReportEntry struct {
	ID, UserID, Category, Text string
	Filter                     bool
	Created                    int64
}

// ReportFile is a file a copy names; File is its name under DATA/reports, "" when it was not kept.
type ReportFile struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Bytes int64  `json:"bytes"`
	File  string `json:"file"`
}

// ReportCopy is one version of what was reported.
type ReportCopy struct {
	N                         int64
	Rev, Editor, Format, Body string
	Files                     []ReportFile
	Created                   int64
}

const reportCols = `id, to_kind, tenant_id, kind, space_id, page_id, person, target_key, title, url, space_name, org_id, category, entries, last_at, due_at,
	state, actions, note, closed_by, closed_at, overturned, overturned_note, held, expires, created`

func scanReport(s interface{ Scan(...any) error }) (*Report, error) {
	var r Report
	var held int64
	if err := s.Scan(&r.ID, &r.To, &r.Tenant, &r.Kind, &r.SpaceID, &r.PageID, &r.Person, &r.TargetKey, &r.Title, &r.URL, &r.SpaceName, &r.OrgID, &r.Category,
		&r.Entries, &r.LastAt, &r.DueAt, &r.State, &r.Actions, &r.Note, &r.ClosedBy, &r.ClosedAt, &r.Overturned, &r.OverturnedNote, &held, &r.Expires, &r.Created); err != nil {
		return nil, err
	}
	r.Held = held != 0
	return &r, nil
}

func queryReports(ctx context.Context, q Q, query string, args ...any) ([]Report, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// ReportByID is a row by its id alone; the caller says who may see it.
func ReportByID(ctx context.Context, q Q, id string) (*Report, error) {
	r, err := scanReport(q.QueryRow(ctx, `SELECT `+reportCols+` FROM reports WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// ReportDayCountSQL reads a person's entries sent to in the last day (report_entries_user).
const ReportDayCountSQL = `SELECT COALESCE(SUM(sends), 0), COALESCE(MIN(last_at), 0) FROM report_entries WHERE user_id = ? AND user_id <> '' AND last_at > ?`

// CheckReportLimit is a *ReportLimitError when the person sent ReportsPerDay in the 24 hours before now.
func CheckReportLimit(ctx context.Context, q Q, user string, now time.Time) error {
	var n, oldest int64
	if err := q.QueryRow(ctx, ReportDayCountSQL, user, ms(now.Add(-24*time.Hour))).Scan(&n, &oldest); err != nil {
		return err
	}
	if n >= ReportsPerDay {
		return &ReportLimitError{Retry: fromMS(oldest).Add(24 * time.Hour)}
	}
	return nil
}

// ReportHasCopy says whether the open report of the target keeps this version already.
func ReportHasCopy(ctx context.Context, q Q, to, tenant, targetKey, rev string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM reports r JOIN report_copies c ON c.report_id = r.id WHERE r.to_kind = ? AND r.tenant_id = ? AND r.target_key = ? AND r.state = 'open' AND c.rev = ? LIMIT 1`,
		to, tenant, targetKey, rev).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ReportSend is one sending: the target as a new report would hold it, what the person says and the copy. A Copy with
// no Format is none (the open report keeps this version already).
type ReportSend struct {
	Report        Report
	User, Text    string
	Category      string
	Copy          ReportCopy
	RespondWithin time.Duration
	Now           time.Time
	// Known makes this a sending by the word filter, which has no User and no daily limit: it is given the texts of the
	// filter's entries about the target that are settled or in hand (FilterEntries), and with true nothing is written.
	Known func(texts []string) bool
}

// ReportSent is what a sending did.
type ReportSent struct {
	ReportID, EntryID string
	// Opened: the report is new. Escalated: an open one became child_safety.
	Opened, Escalated bool
	// Reviewed: counted on a report closed without action, or known to the filter's own reports; nothing was opened.
	Reviewed bool
	// CopyKept: the copy given was stored. Dropped: files of copies that went.
	CopyKept bool
	Dropped  []string
}

// SendReport checks the person's day, joins the open report of the target or opens one, writes the person's entry and
// the copy, all in one transaction.
func SendReport(ctx context.Context, q Q, s ReportSend) (ReportSent, error) {
	var out ReportSent
	err := atomically(ctx, q, func(q Q) error {
		out = ReportSent{}
		if s.Known == nil {
			// The count and the write are one step for the person (PostgreSQL; SQLite has one writer).
			if err := lockRow(ctx, q, "users", s.User); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err := CheckReportLimit(ctx, q, s.User, s.Now); err != nil {
				return err
			}
		}
		n := s.Report
		now := ms(s.Now)
		var id string
		held := false
		for attempt := 0; id == ""; attempt++ {
			cur, err := openReport(ctx, q, n.To, n.Tenant, n.TargetKey)
			if err != nil {
				return err
			}
			if s.Known != nil {
				texts, err := FilterEntries(ctx, q, n.To, n.Tenant, n.TargetKey)
				if err != nil {
					return err
				}
				if out.Reviewed = s.Known(texts); out.Reviewed {
					return nil
				}
			}
			if cur != nil {
				id, held = cur.ID, cur.Held
				if s.Category == ReportChildSafety && cur.Category != ReportChildSafety {
					if _, err := q.Exec(ctx, `UPDATE reports SET category = ?, due_at = created WHERE id = ?`, ReportChildSafety, id); err != nil {
						return err
					}
					out.Escalated = true
				}
				break
			}
			if s.Known == nil {
				done, err := countReviewed(ctx, q, s)
				if err != nil || done != "" {
					out.ReportID, out.Reviewed = done, done != ""
					return err
				}
			}
			if s.Copy.Format == "" {
				return ErrReportNeedsCopy
			}
			if attempt > 3 {
				return errors.New("store: the report of this target keeps changing")
			}
			fresh := NewNotificationID(s.Now)
			due := s.Now.Add(s.RespondWithin)
			if s.Category == ReportChildSafety {
				due = s.Now
			}
			// Another sending of the same target that got there first is joined in the next turn.
			res, err := q.Exec(ctx, `INSERT INTO reports(id, to_kind, tenant_id, kind, space_id, page_id, person, target_key, title, url, space_name, org_id, category, entries, last_at, due_at, created)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?) ON CONFLICT (to_kind, tenant_id, target_key) WHERE state = 'open' DO NOTHING`,
				fresh, n.To, n.Tenant, n.Kind, n.SpaceID, n.PageID, n.Person, n.TargetKey, n.Title, n.URL, n.SpaceName, n.OrgID, s.Category, now, ms(due), now)
			if err != nil {
				return err
			}
			if c, _ := res.RowsAffected(); c == 1 {
				id, out.Opened = fresh, true
			}
		}
		out.ReportID = id
		added, entry, err := putReportEntry(ctx, q, id, s)
		if err != nil {
			return err
		}
		out.EntryID = entry
		if _, err := q.Exec(ctx, `UPDATE reports SET entries = entries + ?, last_at = ? WHERE id = ?`, b2i(added), now, id); err != nil {
			return err
		}
		if s.Copy.Format != "" {
			if out.CopyKept, out.Dropped, err = putReportCopy(ctx, q, id, s.Copy, now, held, held); err != nil {
				return err
			}
		}
		if n.SpaceID == "" {
			return nil
		}
		_, err = q.Exec(ctx, `INSERT INTO report_owners(report_id, user_id) SELECT ?, o.user_id FROM (`+spaceOwnersSQL+`) o WHERE 1 = 1 ON CONFLICT DO NOTHING`,
			id, n.SpaceID, n.SpaceID)
		return err
	})
	return out, err
}

// spaceOwnersSQL are the ids of a space's owners, by membership and through groups; the space is given twice.
const spaceOwnersSQL = `SELECT user_id FROM space_members WHERE space_id = ? AND role = 'owner'
	UNION SELECT gm.user_id FROM space_groups g JOIN group_members gm ON gm.group_id = g.group_id WHERE g.space_id = ? AND g.role = 'owner'`

// keepReportOwners records a space's owners with every report about it, before they stop being its owners: they
// never come to see a report by deleting or moving the space.
func keepReportOwners(ctx context.Context, q Q, space string) error {
	_, err := q.Exec(ctx, `INSERT INTO report_owners(report_id, user_id) SELECT r.id, o.user_id FROM reports r CROSS JOIN (`+spaceOwnersSQL+`) o
		WHERE r.space_id = ? AND r.space_id <> '' ON CONFLICT DO NOTHING`, space, space, space)
	return err
}

// openReport is the open report of a target, its row held until the transaction ends so that closing and joining are
// one after the other; nil for none.
func openReport(ctx context.Context, q Q, to, tenant, targetKey string) (*Report, error) {
	query := `SELECT ` + reportCols + ` FROM reports WHERE to_kind = ? AND tenant_id = ? AND target_key = ? AND state = 'open'`
	if isPostgres(q) {
		query += ` FOR UPDATE`
	}
	r, err := scanReport(q.QueryRow(ctx, query, to, tenant, targetKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// countReviewed counts the sending on a report closed without action that the person reported in the same category at
// the same version, and returns its id; "" for none.
func countReviewed(ctx context.Context, q Q, s ReportSend) (string, error) {
	n := s.Report
	var id, entry string
	err := q.QueryRow(ctx, `SELECT r.id, e.id FROM reports r JOIN report_entries e ON e.report_id = r.id AND e.user_id = ?
		WHERE r.target_key = ? AND r.to_kind = ? AND r.tenant_id = ? AND r.state = 'closed' AND r.actions = '' AND e.category = ?
		AND EXISTS (SELECT 1 FROM report_copies c WHERE c.report_id = r.id AND c.rev = ?)
		ORDER BY r.id DESC LIMIT 1`, s.User, n.TargetKey, n.To, n.Tenant, s.Category, s.Copy.Rev).Scan(&id, &entry)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err := bumpEntry(ctx, q, entry, s.Now); err != nil {
		return "", err
	}
	_, err = q.Exec(ctx, `UPDATE reports SET entries = entries + 1, last_at = ? WHERE id = ?`, ms(s.Now), id)
	return id, err
}

// FilterEntries are the texts of the word filter's entries about a target, the newest 50, in the reports of one handler
// (as Report's To and Tenant) that are open or were closed without action. What was before a report they closed with an
// action does not count any more. What an organisation settled says nothing for the site, nor the other way round.
func FilterEntries(ctx context.Context, q Q, to, tenant, targetKey string) ([]string, error) {
	return strCol(ctx, q, `SELECT e.body FROM reports r JOIN report_entries e ON e.report_id = r.id AND e.filter = 1 WHERE r.target_key = ? AND r.to_kind = ? AND r.tenant_id = ? AND (r.state = 'open' OR r.actions = '')
		AND r.id > (SELECT COALESCE(MAX(a.id), '') FROM reports a WHERE a.target_key = ? AND a.to_kind = ? AND a.tenant_id = ? AND a.state = 'closed' AND a.actions <> '')
		ORDER BY r.id DESC, e.id DESC LIMIT 50`, targetKey, to, tenant, targetKey, to, tenant)
}

// bumpEntry counts one more sending of an entry: those of more than a day ago no longer count.
func bumpEntry(ctx context.Context, q Q, entry string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE report_entries SET sends = CASE WHEN last_at > ? THEN sends + 1 ELSE 1 END, last_at = ? WHERE id = ?`,
		ms(now.Add(-24*time.Hour)), ms(now), entry)
	return err
}

func putReportEntry(ctx context.Context, q Q, report string, s ReportSend) (added bool, id string, err error) {
	err = q.QueryRow(ctx, `SELECT id FROM report_entries WHERE report_id = ? AND user_id = ? AND user_id <> ''`, report, s.User).Scan(&id)
	had := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", err
	}
	if !had {
		id = NewNotificationID(s.Now)
	}
	// Whether this is one of the first ReportEntryTexts, which keep their text.
	var before int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM report_entries WHERE report_id = ? AND id < ? LIMIT `+strconv.Itoa(ReportEntryTexts)+`) x`, report, id).Scan(&before); err != nil {
		return false, "", err
	}
	text := s.Text
	if before >= ReportEntryTexts && s.Known == nil { // the filter's words say later what was reported already
		text = ""
	}
	if had {
		if err := bumpEntry(ctx, q, id, s.Now); err != nil {
			return false, "", err
		}
		_, err = q.Exec(ctx, `UPDATE report_entries SET category = ?, body = ? WHERE id = ?`, s.Category, text, id)
		return false, id, err
	}
	_, err = q.Exec(ctx, `INSERT INTO report_entries(id, report_id, user_id, category, body, filter, last_at, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, report, s.User, s.Category, text, b2i(s.Known != nil), ms(s.Now), ms(s.Now))
	return true, id, err
}

// putReportCopy keeps a version the report does not have yet. Past ReportCopies it replaces the newest; a held report
// loses none (held), and then the version is added past them, or with full it is not kept.
func putReportCopy(ctx context.Context, q Q, report string, c ReportCopy, now int64, held, full bool) (kept bool, dropped []string, err error) {
	have, err := ReportCopiesOf(ctx, q, report)
	if err != nil {
		return false, nil, err
	}
	n := int64(1)
	for _, h := range have {
		if h.Rev == c.Rev {
			return false, nil, nil
		}
		n = h.N + 1
	}
	if len(have) >= ReportCopies && full {
		return false, nil, nil
	}
	if len(have) >= ReportCopies && !held {
		last := have[len(have)-1]
		if _, err := q.Exec(ctx, `DELETE FROM report_copies WHERE report_id = ? AND n = ?`, report, last.N); err != nil {
			return false, nil, err
		}
		dropped = copyFiles(last.Files)
	}
	return true, dropped, insertReportCopy(ctx, q, report, n, c, now)
}

func insertReportCopy(ctx context.Context, q Q, report string, n int64, c ReportCopy, created int64) error {
	files := c.Files
	if files == nil {
		files = []ReportFile{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO report_copies(report_id, n, rev, editor, format, body, files, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		report, n, c.Rev, c.Editor, c.Format, c.Body, string(raw), created)
	return err
}

// CopyFileNames are the files under DATA/reports that the files column of a copy names.
func CopyFileNames(raw string) []string {
	var files []ReportFile
	if json.Unmarshal([]byte(raw), &files) != nil {
		return nil
	}
	return copyFiles(files)
}

func copyFiles(files []ReportFile) []string {
	var out []string
	for _, f := range files {
		if f.File != "" {
			out = append(out, f.File)
		}
	}
	return out
}

// ReportCopiesOf are a report's copies, the oldest first.
func ReportCopiesOf(ctx context.Context, q Q, report string) ([]ReportCopy, error) {
	rows, err := q.Query(ctx, `SELECT n, rev, editor, format, body, files, created FROM report_copies WHERE report_id = ? ORDER BY n`, report)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReportCopy
	for rows.Next() {
		var c ReportCopy
		var files string
		if err := rows.Scan(&c.N, &c.Rev, &c.Editor, &c.Format, &c.Body, &files, &c.Created); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(files), &c.Files); err != nil {
			return nil, fmt.Errorf("the files of a report's copy: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ReportEntriesOf are a report's first entries, the oldest first.
func ReportEntriesOf(ctx context.Context, q Q, report string, limit int) ([]ReportEntry, error) {
	rows, err := q.Query(ctx, `SELECT id, user_id, category, body, filter, created FROM report_entries WHERE report_id = ? ORDER BY id LIMIT ?`, report, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReportEntry
	for rows.Next() {
		var e ReportEntry
		var filter int64
		if err := rows.Scan(&e.ID, &e.UserID, &e.Category, &e.Text, &filter, &e.Created); err != nil {
			return nil, err
		}
		e.Filter = filter != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// ReportReporters are the people who have an entry in a report: each one's id and their entry's.
func ReportReporters(ctx context.Context, q Q, report string) ([][2]string, error) {
	rows, err := q.Query(ctx, `SELECT user_id, id FROM report_entries WHERE report_id = ? AND user_id <> '' ORDER BY id`, report)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var u, id string
		if err := rows.Scan(&u, &id); err != nil {
			return nil, err
		}
		out = append(out, [2]string{u, id})
	}
	return out, rows.Err()
}

// ReportViewer is who reads reports, and among whose: the handlers (To, Tenant) and the person, who never sees a
// report about themselves or about a space they own or owned when it was reported or deleted (by membership or
// through a group), unless Sole says they are the only administrator there is.
type ReportViewer struct {
	To, Tenant, User string
	Sole             bool
}

// cond is the condition on reports (the table or its alias r).
func (v ReportViewer) cond() (string, []any) {
	c := `r.to_kind = ? AND r.tenant_id = ?`
	args := []any{v.To, v.Tenant}
	if !v.Sole {
		c += ` AND r.person <> ? AND NOT EXISTS (SELECT 1 FROM space_members m WHERE m.space_id = r.space_id AND m.user_id = ? AND m.role = 'owner')
			AND NOT EXISTS (SELECT 1 FROM space_groups g JOIN group_members gm ON gm.group_id = g.group_id WHERE g.space_id = r.space_id AND g.role = 'owner' AND gm.user_id = ?)
			AND NOT EXISTS (SELECT 1 FROM report_owners o WHERE o.report_id = r.id AND o.user_id = ?)`
		args = append(args, v.User, v.User, v.User, v.User)
	}
	return c, args
}

const reportColsR = `r.id, r.to_kind, r.tenant_id, r.kind, r.space_id, r.page_id, r.person, r.target_key, r.title, r.url, r.space_name, r.org_id, r.category, r.entries, r.last_at, r.due_at,
	r.state, r.actions, r.note, r.closed_by, r.closed_at, r.overturned, r.overturned_note, r.held, r.expires, r.created`

// GetReport is a report the viewer may see; ErrNotFound for any other.
func GetReport(ctx context.Context, q Q, v ReportViewer, id string) (*Report, error) {
	c, args := v.cond()
	r, err := scanReport(q.QueryRow(ctx, `SELECT `+reportColsR+` FROM reports r WHERE r.id = ? AND `+c, append([]any{id}, args...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// ReportFilter is what a list asks for. Open reports are read the earliest due first, closed ones the latest; After
// (with AfterID) is where the page before ended.
type ReportFilter struct {
	Viewer        ReportViewer
	State         string
	Space, Person string
	After         bool
	AfterDue      int64
	AfterID       string
	Limit         int
}

// ListReportsSQL is the list's statement for a filter, and its arguments: one range of reports_list, or of
// reports_space or reports_person with a filter.
func ListReportsSQL(f ReportFilter) (string, []any) {
	c, args := f.Viewer.cond()
	query := `SELECT ` + reportColsR + ` FROM reports r WHERE ` + c + ` AND r.state = ?`
	args = append(args, f.State)
	if f.Space != "" {
		query += ` AND r.space_id = ? AND r.space_id <> ''`
		args = append(args, f.Space)
	}
	if f.Person != "" {
		query += ` AND r.person = ? AND r.person <> ''`
		args = append(args, f.Person)
	}
	cmp, order := ">", "r.due_at, r.id"
	if f.State == ReportClosed {
		cmp, order = "<", "r.due_at DESC, r.id DESC"
	}
	if f.After {
		query += ` AND (r.due_at, r.id) ` + cmp + ` (?, ?)`
		args = append(args, f.AfterDue, f.AfterID)
	}
	return query + ` ORDER BY ` + order + ` LIMIT ?`, append(args, f.Limit)
}

// ListReports reads a page of the list.
func ListReports(ctx context.Context, q Q, f ReportFilter) ([]Report, error) {
	query, args := ListReportsSQL(f)
	return queryReports(ctx, q, query, args...)
}

// CountOverdueReports counts the viewer's open reports past their time, up to ReportOverdueCap.
func CountOverdueReports(ctx context.Context, q Q, v ReportViewer, now time.Time) (int, error) {
	c, args := v.cond()
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM reports r WHERE `+c+` AND r.state = 'open' AND r.due_at <= ? LIMIT `+strconv.Itoa(ReportOverdueCap)+`) x`,
		append(args, ms(now))...).Scan(&n)
	return n, err
}

// EarlierReports counts the earlier closed reports the same handlers handled about a person or, with person "", a
// space: those with action and those without; overturned ones are left out.
func EarlierReports(ctx context.Context, q Q, v ReportViewer, before, person, space string) (action, none int, err error) {
	col, val := "person", person
	if person == "" {
		col, val = "space_id", space
	}
	c, args := v.cond()
	args = append([]any{val}, args...)
	err = q.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN r.actions <> '' THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN r.actions = '' THEN 1 ELSE 0 END), 0)
		FROM reports r WHERE r.`+col+` = ? AND r.`+col+` <> '' AND `+c+` AND r.state = 'closed' AND r.overturned = 0 AND r.id < ?`, append(args, before)...).Scan(&action, &none)
	return action, none, err
}

// CloseReport closes an open report: ErrReportClosed when it was closed already. person, when not "", becomes the
// one the report is about, unless it is a report of a person, which stays about them. It is deleted keep after now unless held.
// With an action, the version of a public page that is shown is done with: the filter reports the same words in a later one.
func CloseReport(ctx context.Context, q Q, id, by string, actions []string, note, person string, keep time.Duration, now time.Time) error {
	if len(actions) > 0 {
		return atomically(ctx, q, func(q Q) error {
			if err := closeReport(ctx, q, id, by, actions, note, person, keep, now); err != nil {
				return err
			}
			_, err := q.Exec(ctx, `UPDATE public_pages SET flags = '', flagged = '' WHERE space_id = (SELECT space_id FROM reports WHERE id = ? AND kind = 'public_page') AND page_id = (SELECT page_id FROM reports WHERE id = ?)`, id, id)
			return err
		})
	}
	return closeReport(ctx, q, id, by, actions, note, person, keep, now)
}

func closeReport(ctx context.Context, q Q, id, by string, actions []string, note, person string, keep time.Duration, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE reports SET state = 'closed', actions = ?, note = ?, closed_by = ?, closed_at = ?, expires = ?, person = CASE WHEN ? <> '' AND kind <> 'person' THEN ? ELSE person END
		WHERE id = ? AND state = 'open'`, strings.Join(actions, ","), note, by, ms(now), ms(now.Add(keep)), person, person, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrReportClosed
	}
	return nil
}

// HoldReport stops or resumes the deletion of a report.
func HoldReport(ctx context.Context, q Q, id string, held bool) error {
	res, err := q.Exec(ctx, `UPDATE reports SET held = ? WHERE id = ?`, b2i(held), id)
	return oneRow(res, err)
}

// OverturnReport withdraws the decision of a report closed with an action.
func OverturnReport(ctx context.Context, q Q, id, note string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE reports SET overturned = ?, overturned_note = ? WHERE id = ? AND state = 'closed' AND actions <> '' AND overturned = 0`, ms(now), note, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrReportDecision
	}
	return nil
}

// DeleteExpiredReports deletes up to limit closed reports whose time is up and that are not held, and returns the
// files their copies named and how many went.
func DeleteExpiredReports(ctx context.Context, q Q, now time.Time, limit int) (files []string, n int, err error) {
	err = atomically(ctx, q, func(q Q) error {
		ids, err := strCol(ctx, q, `SELECT id FROM reports WHERE expires > 0 AND held = 0 AND expires <= ? ORDER BY expires LIMIT ?`, ms(now), limit)
		if err != nil {
			return err
		}
		files, n = nil, len(ids)
		for _, id := range ids {
			f, err := deleteReport(ctx, q, id)
			if err != nil {
				return err
			}
			files = append(files, f...)
		}
		return nil
	})
	return files, n, err
}

func deleteReport(ctx context.Context, q Q, id string) ([]string, error) {
	copies, err := ReportCopiesOf(ctx, q, id)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, c := range copies {
		files = append(files, copyFiles(c.Files)...)
	}
	_, err = q.Exec(ctx, `DELETE FROM reports WHERE id = ?`, id)
	return files, err
}

// ReportFileNames calls fn with the name of every file a copy names, a page of copies at a time: what the daily sweep
// of stray files keeps.
func ReportFileNames(ctx context.Context, q Q, fn func(string)) error {
	report, n := "", int64(0)
	for {
		rows, err := q.Query(ctx, `SELECT report_id, n, files FROM report_copies WHERE (report_id, n) > (?, ?) ORDER BY report_id, n LIMIT 500`, report, n)
		if err != nil {
			return err
		}
		got := 0
		for rows.Next() {
			var raw string
			if err := rows.Scan(&report, &n, &raw); err != nil {
				rows.Close()
				return err
			}
			got++
			var files []ReportFile
			if json.Unmarshal([]byte(raw), &files) == nil {
				for _, f := range copyFiles(files) {
					fn(f)
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil || got < 500 {
			return err
		}
	}
}

// OpenOrganisationReports is a page of the organisations' open reports, by (tenant, target) after the given one.
func OpenOrganisationReports(ctx context.Context, q Q, afterTenant, afterKey string, limit int) ([]Report, error) {
	return queryReports(ctx, q, `SELECT `+reportCols+` FROM reports WHERE state = 'open' AND to_kind = 'organisation' AND (tenant_id, target_key) > (?, ?)
		ORDER BY tenant_id, target_key LIMIT ?`, afterTenant, afterKey, limit)
}

// MoveReport hands an open or closed report to other handlers. Where they have an open report of the same target, the
// entries and copies of the two join in the older one; the files of copies that went are returned.
func MoveReport(ctx context.Context, q Q, id, to, tenant string) (kept string, dropped []string, err error) {
	err = atomically(ctx, q, func(q Q) error {
		// Held until the transaction ends, so a hold or a closing at the same time is not lost.
		if err := lockRow(ctx, q, "reports", id); err != nil {
			return err
		}
		r, err := ReportByID(ctx, q, id)
		if err != nil {
			return err
		}
		var other *Report
		if r.State == ReportOpen {
			if other, err = openReport(ctx, q, to, tenant, r.TargetKey); err != nil {
				return err
			}
		}
		kept, dropped = r.ID, nil
		if other == nil || other.ID == r.ID {
			_, err = q.Exec(ctx, `UPDATE reports SET to_kind = ?, tenant_id = ? WHERE id = ?`, to, tenant, r.ID)
			return err
		}
		into, from := other, r
		if r.ID < other.ID {
			into, from = r, other
		}
		kept = into.ID
		dropped, err = joinReports(ctx, q, into, from)
		if err != nil {
			return err
		}
		_, err = q.Exec(ctx, `UPDATE reports SET to_kind = ?, tenant_id = ? WHERE id = ?`, to, tenant, into.ID)
		return err
	})
	return kept, dropped, err
}

// joinReports moves what from holds into into and deletes from. A hold on either holds for both, and then no copy goes.
func joinReports(ctx context.Context, q Q, into, from *Report) (dropped []string, err error) {
	// A person with an entry in both keeps the older report's.
	res, err := q.Exec(ctx, `UPDATE report_entries SET report_id = ? WHERE report_id = ? AND (user_id = '' OR user_id NOT IN
		(SELECT user_id FROM report_entries WHERE report_id = ? AND user_id <> ''))`, into.ID, from.ID, into.ID)
	if err != nil {
		return nil, err
	}
	moved, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO report_owners(report_id, user_id) SELECT ?, user_id FROM report_owners WHERE report_id = ? ON CONFLICT DO NOTHING`, into.ID, from.ID); err != nil {
		return nil, err
	}
	held := into.Held || from.Held
	copies, err := ReportCopiesOf(ctx, q, from.ID)
	if err != nil {
		return nil, err
	}
	for _, c := range copies {
		kept, gone, err := putReportCopy(ctx, q, into.ID, c, c.Created, held, false)
		if err != nil {
			return nil, err
		}
		dropped = append(dropped, gone...)
		if !kept {
			dropped = append(dropped, copyFiles(c.Files)...)
		}
	}
	// The row goes before the change of into's handlers: the index holds one open report for a target.
	if _, err := q.Exec(ctx, `DELETE FROM reports WHERE id = ?`, from.ID); err != nil {
		return nil, err
	}
	category, due := into.Category, into.DueAt
	if from.Category == ReportChildSafety && category != ReportChildSafety {
		category, due = ReportChildSafety, into.Created
	}
	_, err = q.Exec(ctx, `UPDATE reports SET entries = entries + ?, last_at = ?, category = ?, due_at = ?, held = ? WHERE id = ?`,
		moved, max(into.LastAt, from.LastAt), category, due, b2i(held), into.ID)
	return dropped, err
}

// MoveReportsTenant is a merge: the source's reports go to the target (to the site when the target is the default
// tenant), and the things that were in the source are in the target. It is part of the merge's one transaction, which
// every other write waits for: only the targets that are open on both sides are joined one by one.
func MoveReportsTenant(ctx context.Context, q Q, source, target string) (dropped []string, err error) {
	to := ReportToOrganisation
	orgID := target
	if target == DefaultTenantID {
		to, orgID = ReportToSite, ""
	}
	err = atomically(ctx, q, func(q Q) error {
		dropped = nil
		ids, err := strCol(ctx, q, `SELECT s.id FROM reports s JOIN reports t ON t.to_kind = ? AND t.tenant_id = ? AND t.target_key = s.target_key AND t.state = 'open'
			WHERE s.to_kind = 'organisation' AND s.tenant_id = ? AND s.state = 'open' ORDER BY s.id`, to, target, source)
		if err != nil {
			return err
		}
		for _, id := range ids {
			_, gone, err := MoveReport(ctx, q, id, to, target)
			if err != nil {
				return err
			}
			dropped = append(dropped, gone...)
		}
		if _, err := q.Exec(ctx, `UPDATE reports SET to_kind = ?, tenant_id = ?, org_id = CASE WHEN org_id = ? THEN ? ELSE org_id END WHERE to_kind = 'organisation' AND tenant_id = ?`,
			to, target, source, orgID, source); err != nil {
			return err
		}
		_, err = q.Exec(ctx, `UPDATE reports SET org_id = ? WHERE org_id = ?`, orgID, source)
		return err
	})
	return dropped, err
}

// ReportDeleteTenantSQL deletes the reports an organisation handled (its one argument is its id); their entries and
// copies go with them, their files with the next sweep.
const ReportDeleteTenantSQL = `DELETE FROM reports WHERE to_kind = 'organisation' AND tenant_id = ?`

// ReportReceived tells each handler that a report opened: at most one notification an hour for each, whose count is
// raised meanwhile, except urgent ones, which are each their own. It returns those who got a new notification (they
// are mailed too).
func ReportReceived(ctx context.Context, q Q, tenant, to, ref string, readers []string, urgent bool, now time.Time) ([]string, error) {
	var fresh []string
	for _, user := range readers {
		if !urgent {
			var id, payload string
			err := q.QueryRow(ctx, `SELECT id, payload FROM notifications WHERE user_id = ? AND id >= ? AND kind = ? AND ref = ? ORDER BY id DESC LIMIT 1`,
				user, fmt.Sprintf("%012x", ms(now.Add(-time.Hour))), NotifyReportReceived, ref).Scan(&id, &payload)
			if err == nil {
				var p struct {
					To    string `json:"to"`
					Count int    `json:"count"`
				}
				if json.Unmarshal([]byte(payload), &p) != nil || p.Count < 1 {
					p.Count = 1
				}
				p.To = to
				p.Count++
				raw, _ := json.Marshal(p)
				if _, err := q.Exec(ctx, `UPDATE notifications SET payload = ? WHERE id = ?`, string(raw), id); err != nil {
					return nil, err
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if err := NotifyUserIn(ctx, q, tenant, user, NotifyReportReceived, ref, map[string]any{"to": to, "count": 1}, now); err != nil {
			return nil, err
		}
		fresh = append(fresh, user)
	}
	return fresh, nil
}

// ReportExclusion is who may not handle a report: the person it is about, the owners of its space and, with the id of
// a report that exists, those kept with it.
type ReportExclusion struct{ Person, Space, Report string }

func (x ReportExclusion) cond(col string) (string, []any) {
	return ` AND ` + col + ` <> ?
		AND NOT EXISTS (SELECT 1 FROM space_members m WHERE m.space_id = ? AND m.user_id = ` + col + ` AND m.role = 'owner')
		AND NOT EXISTS (SELECT 1 FROM space_groups sg JOIN group_members gm ON gm.group_id = sg.group_id WHERE sg.space_id = ? AND sg.role = 'owner' AND gm.user_id = ` + col + `)
		AND NOT EXISTS (SELECT 1 FROM report_owners o WHERE o.report_id = ? AND o.user_id = ` + col + `)`,
		[]any{x.Person, x.Space, x.Space, x.Report}
}

// roleHolderIDs are up to limit enabled people who hold key by a custom role granted in grantTenant ("" for the
// site), themselves or through a group. memberOf, when not "", keeps the active members of that organisation.
func roleHolderIDs(ctx context.Context, q Q, key, grantTenant, memberOf string, x ReportExclusion, limit int) ([]string, error) {
	excl, exclArgs := x.cond("u.id")
	like := `%"` + key + `"%`
	member := ""
	var memberArgs []any
	if memberOf != "" && memberOf != DefaultTenantID {
		member = ` AND EXISTS (SELECT 1 FROM tenant_members tm WHERE tm.tenant_id = ? AND tm.user_id = u.id AND tm.state = 'active')`
		memberArgs = []any{memberOf}
	}
	args := []any{grantTenant, like, grantTenant, like}
	args = append(args, memberArgs...)
	args = append(append(args, exclArgs...), limit)
	return strCol(ctx, q, `SELECT u.id FROM users u WHERE u.id IN (
			SELECT g.subject_id FROM role_grants g JOIN roles r ON r.id = g.role_id WHERE g.subject_kind = 'user' AND g.tenant_id = ? AND r.keys LIKE ?
			UNION SELECT gm.user_id FROM role_grants g JOIN roles r ON r.id = g.role_id JOIN group_members gm ON gm.group_id = g.subject_id
				WHERE g.subject_kind = 'group' AND g.tenant_id = ? AND r.keys LIKE ?)
		AND u.deleted_at IS NULL AND u.disabled = 0`+member+excl+` ORDER BY u.id LIMIT ?`, args...)
}

// ReportHandlers are up to limit enabled people who may handle a report of an organisation: its administrators,
// and the holders of tenant.reports.manage by a role, without those it concerns. With tenant "" they are the
// site's: its administrators and the holders of site.reports.manage.
func (s *Store) ReportHandlers(ctx context.Context, q Q, tenant string, x ReportExclusion, limit int) ([]string, error) {
	excl, exclArgs := x.cond("u.id")
	var out []string
	var err error
	key, grantTenant := authz.TenantReportsManage.Name(), tenant
	switch {
	case tenant == "":
		key = authz.SiteReportsManage.Name()
		out, err = strCol(ctx, q, `SELECT u.id FROM users u WHERE u.site_admin = 1 AND u.deleted_at IS NULL AND u.disabled = 0`+excl+` ORDER BY u.id LIMIT ?`,
			append(exclArgs, limit)...)
	default:
		from, order, args := tenantAdminsFrom(InTenant(tenant))
		args = append(append(args, exclArgs...), limit)
		out, err = strCol(ctx, q, `SELECT u.id FROM `+from+` AND u.disabled = 0`+excl+` ORDER BY `+order+` LIMIT ?`, args...)
	}
	if err != nil || len(out) >= limit || !s.CustomRoles() || !s.rolesOn(ctx, grantTenant) {
		return out, err
	}
	more, err := roleHolderIDs(ctx, q, key, grantTenant, tenant, x, limit)
	if err != nil {
		return nil, err
	}
	for _, id := range more {
		if len(out) < limit && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// SoleSiteAdmin says whether user is the only enabled administrator of the site.
func SoleSiteAdmin(ctx context.Context, q Q, user string) (bool, error) {
	ids, err := strCol(ctx, q, `SELECT id FROM users WHERE site_admin = 1 AND deleted_at IS NULL AND disabled = 0 LIMIT 2`)
	return len(ids) == 1 && ids[0] == user, err
}

// ReportName is a person as a report names them.
type ReportName struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

// ReportPeople are the people of the ids that still have an account row.
func ReportPeople(ctx context.Context, q Q, ids []string) (map[string]ReportName, error) {
	out := map[string]ReportName{}
	var args []any
	for _, id := range ids {
		if id != "" {
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, username, name FROM users WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ReportName
		if err := rows.Scan(&p.ID, &p.Username, &p.Name); err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	return out, rows.Err()
}
