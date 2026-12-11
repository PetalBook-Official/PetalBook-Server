package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// In-app feedback (item 7; docs/api.md, "Feedback"). A row is what a person wrote
// to the administrators of an organisation or of the site; the screenshot they
// chose is a file of its own (DATA/feedback/<name>), named in the row.

// The targets and states of feedback.
const (
	FeedbackToOrganisation = "organisation"
	FeedbackToSite         = "site"
	FeedbackOpen           = "open"
	FeedbackClosed         = "closed"
)

// The limits of feedback.
const (
	// FeedbackPerDay is how many a person sends in 24 hours.
	FeedbackPerDay = 10
	// FeedbackMaxUploads is how many screenshots a person holds that no feedback has taken.
	FeedbackMaxUploads = 5
	// FeedbackKeep is how long feedback is kept; FeedbackUploadKeep how long an upload nothing took is.
	FeedbackKeep       = 365 * 24 * time.Hour
	FeedbackUploadKeep = time.Hour
	// FeedbackMaxReaders is how many of a target's administrators are told of new feedback (the
	// longest-serving first; the others find it in the list). It bounds the work of one item.
	FeedbackMaxReaders = 50
)

var (
	// ErrFeedbackUpload: the upload a feedback names is not the person's, or was used or deleted.
	ErrFeedbackUpload = errors.New("store: no such upload")
	// ErrFeedbackUploads: the person holds as many uploads as they may.
	ErrFeedbackUploads = errors.New("store: too many uploads waiting")
	// ErrFeedbackClosed: the feedback was closed already.
	ErrFeedbackClosed = errors.New("store: feedback already closed")
)

// FeedbackLimitError: the person sent FeedbackPerDay in the last day; Retry is when the oldest of them leaves it.
type FeedbackLimitError struct{ Retry time.Time }

func (e *FeedbackLimitError) Error() string { return "store: too much feedback today" }

// Feedback is one row.
type Feedback struct {
	ID     string
	UserID string
	// To is the target; Tenant the organisation for FeedbackToOrganisation and the default tenant (the site's) for FeedbackToSite.
	To, Tenant string
	Kind       string
	Text       string
	Page       string
	// Diagnostics is a JSON object, or "".
	Diagnostics string
	// Screenshot is the name of the file ("<upload id>.png"), or "".
	Screenshot string
	State      string
	Reply      string
	ClosedBy   string
	Closed     time.Time
	Created    time.Time
}

// FeedbackRow is a row with the names of the person who sent it and of the one who closed it.
type FeedbackRow struct {
	Feedback
	Username, Name             string
	ClosedUsername, ClosedName string
}

// FeedbackUpload is a screenshot no feedback has taken.
type FeedbackUpload struct {
	ID, UserID, Ext string
	Bytes           int64
	Created         time.Time
}

// File is the name the upload's file has in DATA/feedback.
func (u FeedbackUpload) File() string { return u.ID + "." + u.Ext }

// NewFeedbackID is an id for a row made at t: Unix milliseconds as 12 hexadecimal digits, then a sequence, so ids sort by time.
func NewFeedbackID(t time.Time) string { return NewNotificationID(t) }

// feedbackIDBefore is the id every row made before t sorts below.
func feedbackIDBefore(t time.Time) string { return fmt.Sprintf("%012x", ms(t)) }

// InsertFeedback writes a row as it is (State "open" when empty). The sending of feedback is AddFeedback.
func InsertFeedback(ctx context.Context, q Q, f Feedback) error {
	if f.State == "" {
		f.State = FeedbackOpen
	}
	if f.ID == "" {
		f.ID = NewFeedbackID(f.Created)
	}
	_, err := q.Exec(ctx, `INSERT INTO feedback(id, user_id, to_kind, tenant_id, kind, body, page, diagnostics, screenshot, state, reply, closed_by, closed_at, created)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.ID, f.UserID, f.To, f.Tenant, f.Kind, f.Text, f.Page, f.Diagnostics, f.Screenshot, f.State, f.Reply, f.ClosedBy, feedbackMS(f.Closed), ms(f.Created))
	return err
}

func feedbackMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// FeedbackDayCountSQL reads the creation times of the person's last day, oldest first, up to FeedbackPerDay of them (the person's index).
var FeedbackDayCountSQL = fmt.Sprintf(`SELECT created FROM feedback WHERE user_id = ? AND id >= ? ORDER BY id LIMIT %d`, FeedbackPerDay)

// AddFeedback sends: in one transaction it checks the person's day (a *FeedbackLimitError at FeedbackPerDay in
// the 24 hours before now), takes the upload named (ErrFeedbackUpload unless it is the person's own, free and not
// older than FeedbackUploadKeep) and
// writes the row. A refusal leaves everything as it was.
func AddFeedback(ctx context.Context, q Q, f Feedback, upload string, now time.Time) error {
	return atomically(ctx, q, func(q Q) error {
		rows, err := q.Query(ctx, FeedbackDayCountSQL, f.UserID, feedbackIDBefore(now.Add(-24*time.Hour)))
		if err != nil {
			return err
		}
		var oldest time.Time
		n := 0
		for rows.Next() {
			var c int64
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return err
			}
			if n == 0 {
				oldest = fromMS(c)
			}
			n++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if n >= FeedbackPerDay {
			return &FeedbackLimitError{Retry: oldest.Add(24 * time.Hour)}
		}
		if upload != "" {
			var ext string
			// One older than the keep is the sweep's: its file may be gone already.
			err := q.QueryRow(ctx, `SELECT ext FROM feedback_uploads WHERE id = ? AND user_id = ? AND created >= ?`, upload, f.UserID, ms(now.Add(-FeedbackUploadKeep))).Scan(&ext)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrFeedbackUpload
			}
			if err != nil {
				return err
			}
			res, err := q.Exec(ctx, `DELETE FROM feedback_uploads WHERE id = ? AND user_id = ?`, upload, f.UserID)
			if err != nil {
				return err
			}
			if c, _ := res.RowsAffected(); c != 1 {
				return ErrFeedbackUpload
			}
			f.Screenshot = upload + "." + ext
		}
		return InsertFeedback(ctx, q, f)
	})
}

// AddFeedbackUpload records an upload (its file is written by the caller), refusing the sixth waiting one.
func AddFeedbackUpload(ctx context.Context, q Q, u FeedbackUpload) error {
	return atomically(ctx, q, func(q Q) error {
		// The count and the insert are one step for the person: their row is locked (on PostgreSQL; SQLite has one
		// writer) until the transaction ends, without blocking the foreign-key checks of rows that name them.
		if err := lockRow(ctx, q, "users", u.UserID); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM feedback_uploads WHERE user_id = ?`, u.UserID).Scan(&n); err != nil {
			return err
		}
		if n >= FeedbackMaxUploads {
			return ErrFeedbackUploads
		}
		_, err := q.Exec(ctx, `INSERT INTO feedback_uploads(id, user_id, ext, bytes, created) VALUES (?, ?, ?, ?, ?)`, u.ID, u.UserID, u.Ext, u.Bytes, ms(u.Created))
		return err
	})
}

// DeleteStaleFeedbackUploads deletes the rows of uploads made before the time, of one person (user) or of all (""),
// oldest first, at most limit, and returns the ones it deleted for their files to be deleted: one statement, so an
// upload that feedback takes meanwhile is not among them (its file is the feedback's now).
func DeleteStaleFeedbackUploads(ctx context.Context, q Q, user string, before time.Time, limit int) ([]FeedbackUpload, error) {
	where, args := `created < ?`, []any{ms(before)}
	if user != "" {
		where, args = `user_id = ? AND created < ?`, []any{user, ms(before)}
	}
	rows, err := q.Query(ctx, `DELETE FROM feedback_uploads WHERE id IN (SELECT id FROM feedback_uploads WHERE `+where+` ORDER BY created, id LIMIT ?) RETURNING id, user_id, ext, bytes, created`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedbackUpload
	for rows.Next() {
		var u FeedbackUpload
		var c int64
		if err := rows.Scan(&u.ID, &u.UserID, &u.Ext, &u.Bytes, &c); err != nil {
			return nil, err
		}
		u.Created = fromMS(c)
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.Before(out[j].Created)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// FeedbackFilter is what the administrator's list asks for: one target (To and Tenant), a state ("" for both), the
// rows below After (a cursor, "" for the newest) and at most Limit.
type FeedbackFilter struct {
	To, Tenant, State, After string
	Limit                    int
}

const feedbackCols = `f.id, f.user_id, f.to_kind, f.tenant_id, f.kind, f.body, f.page, f.diagnostics, f.screenshot, f.state, f.reply, f.closed_by, f.closed_at, f.created,
	COALESCE(u.username, ''), COALESCE(u.name, ''), COALESCE(c.username, ''), COALESCE(c.name, '')`

const feedbackFrom = ` FROM feedback f LEFT JOIN users u ON u.id = f.user_id LEFT JOIN users c ON c.id = f.closed_by AND f.closed_by <> ''`

// FeedbackListSQL is the administrator's list: the newest first, a page one read of the target's index (the one
// with the state in its key when a state is asked for).
func FeedbackListSQL(withState, withAfter bool) string {
	q := `SELECT ` + feedbackCols + feedbackFrom + ` WHERE f.to_kind = ? AND f.tenant_id = ?`
	if withState {
		q += ` AND f.state = ?`
	}
	if withAfter {
		q += ` AND f.id < ?`
	}
	return q + ` ORDER BY f.id DESC LIMIT ?`
}

// ListFeedback returns the rows of the filter, newest first.
func ListFeedback(ctx context.Context, q Q, f FeedbackFilter) ([]FeedbackRow, error) {
	args := []any{f.To, f.Tenant}
	if f.State != "" {
		args = append(args, f.State)
	}
	if f.After != "" {
		args = append(args, f.After)
	}
	rows, err := q.Query(ctx, FeedbackListSQL(f.State != "", f.After != ""), append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedbackRow
	for rows.Next() {
		r, err := scanFeedback(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func scanFeedback(s interface{ Scan(...any) error }) (*FeedbackRow, error) {
	var r FeedbackRow
	var closed, created int64
	if err := s.Scan(&r.ID, &r.UserID, &r.To, &r.Tenant, &r.Kind, &r.Text, &r.Page, &r.Diagnostics, &r.Screenshot, &r.State, &r.Reply, &r.ClosedBy, &closed, &created,
		&r.Username, &r.Name, &r.ClosedUsername, &r.ClosedName); err != nil {
		return nil, err
	}
	if closed > 0 {
		r.Closed = fromMS(closed)
	}
	r.Created = fromMS(created)
	return &r, nil
}

// GetFeedback is the row of an id in a target; ErrNotFound for one that is another's or gone.
func GetFeedback(ctx context.Context, q Q, id, to, tenant string) (*FeedbackRow, error) {
	r, err := scanFeedback(q.QueryRow(ctx, `SELECT `+feedbackCols+feedbackFrom+` WHERE f.id = ? AND f.to_kind = ? AND f.tenant_id = ?`, id, to, tenant))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// CloseFeedback closes an open row of the target with a reply ("" for none): ErrNotFound, or ErrFeedbackClosed
// when it was closed already (the update itself says, so two administrators at once close it once).
func CloseFeedback(ctx context.Context, q Q, id, to, tenant, by, reply string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE feedback SET state = 'closed', reply = ?, closed_by = ?, closed_at = ? WHERE id = ? AND to_kind = ? AND tenant_id = ? AND state = 'open'`,
		reply, by, ms(now), id, to, tenant)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var state string
	err = q.QueryRow(ctx, `SELECT state FROM feedback WHERE id = ? AND to_kind = ? AND tenant_id = ?`, id, to, tenant).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return ErrFeedbackClosed
}

// DeleteOldFeedback deletes the rows made before the time, oldest first, at most limit, and returns the files they
// named and how many rows went.
func DeleteOldFeedback(ctx context.Context, q Q, before time.Time, limit int) (files []string, n int, err error) {
	err = atomically(ctx, q, func(q Q) error {
		files = files[:0]
		rows, err := q.Query(ctx, `SELECT id, screenshot FROM feedback WHERE id < ? ORDER BY id LIMIT ?`, feedbackIDBefore(before), limit)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, shot string
			if err := rows.Scan(&id, &shot); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			if shot != "" {
				files = append(files, shot)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		n = len(ids)
		for _, id := range ids {
			if _, err := q.Exec(ctx, `DELETE FROM feedback WHERE id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return append([]string(nil), files...), n, nil
}

// FeedbackFilesOfUser are the files a person's feedback and waiting uploads hold: what is deleted with their account.
func FeedbackFilesOfUser(ctx context.Context, q Q, user string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT screenshot FROM feedback WHERE user_id = ? AND screenshot <> '' UNION ALL SELECT id || '.' || ext FROM feedback_uploads WHERE user_id = ?`, user, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FeedbackFilesKnownSQL reads the file names among the marks (one ? each, twice in the arguments: the names, then
// the upload ids) that a feedback names or a waiting upload is.
func FeedbackFilesKnownSQL(marks string) string {
	return `SELECT screenshot FROM feedback WHERE screenshot <> '' AND screenshot IN (` + marks + `) UNION ALL SELECT id || '.' || ext FROM feedback_uploads WHERE id IN (` + marks + `)`
}

// FeedbackFilesKnown says which of the file names a row names (a feedback's screenshot, or a waiting upload).
func FeedbackFilesKnown(ctx context.Context, q Q, names []string) (map[string]bool, error) {
	known := map[string]bool{}
	for len(names) > 0 {
		n := min(len(names), 200)
		chunk := names[:n]
		names = names[n:]
		marks := strings.TrimSuffix(strings.Repeat("?,", n), ",")
		args := make([]any, 0, 2*n)
		for _, f := range chunk {
			args = append(args, f)
		}
		stems := make([]any, 0, n)
		for _, f := range chunk {
			stem, _, _ := strings.Cut(f, ".")
			stems = append(stems, stem)
		}
		args = append(args, stems...)
		rows, err := q.Query(ctx, FeedbackFilesKnownSQL(marks), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var f string
			if err := rows.Scan(&f); err != nil {
				rows.Close()
				return nil, err
			}
			known[f] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return known, nil
}

// MoveFeedbackTenant hands an organisation's feedback to the organisation it is merged into.
func MoveFeedbackTenant(ctx context.Context, q Q, source, target string) error {
	_, err := q.Exec(ctx, `UPDATE feedback SET tenant_id = ? WHERE to_kind = 'organisation' AND tenant_id = ?`, target, source)
	return err
}

// NotifyFeedbackReaders tells each reader of new feedback at the target (ref: the organisation's id, or "site"), at
// most one notification an hour for each: a reader whose latest notice for the target is less than an hour old gets
// its count raised instead (its read state is left alone). tenant is where the rows are listed (the organisation;
// the personal home for the site's).
func NotifyFeedbackReaders(ctx context.Context, q Q, tenant, to, ref string, readers []string, now time.Time) error {
	for _, user := range readers {
		var id, payload string
		err := q.QueryRow(ctx, `SELECT id, payload FROM notifications WHERE user_id = ? AND id >= ? AND kind = ? AND ref = ? ORDER BY id DESC LIMIT 1`,
			user, fmt.Sprintf("%012x", ms(now.Add(-time.Hour))), NotifyFeedbackReceived, ref).Scan(&id, &payload)
		switch {
		case err == nil:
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
				return err
			}
		case errors.Is(err, sql.ErrNoRows):
			if err := NotifyUserIn(ctx, q, tenant, user, NotifyFeedbackReceived, ref, map[string]any{"to": to, "count": 1}, now); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

// FeedbackReaders are the enabled administrators told of feedback at a target: the organisation's, or the site's
// when tenant is the default tenant's (the site's own); the sender is left out; at most FeedbackMaxReaders of them.
func FeedbackReaders(ctx context.Context, q Q, to, tenant, sender string) ([]string, error) {
	var ids []string
	if to == FeedbackToSite {
		// The enabled site administrators, the longest-serving first (the order of the default tenant's administrators).
		rows, err := q.Query(ctx, `SELECT id FROM users WHERE site_admin = 1 AND deleted_at IS NULL AND disabled = 0 AND id <> ? ORDER BY created, id LIMIT ?`, sender, FeedbackMaxReaders)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		// The query cuts at the limit, after the disabled and the sender are left out.
		var err error
		if ids, err = EnabledTenantAdminIDs(ctx, q, InTenant(tenant), sender, FeedbackMaxReaders); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, min(len(ids), FeedbackMaxReaders))
	for _, id := range ids {
		if id != sender && len(out) < FeedbackMaxReaders {
			out = append(out, id)
		}
	}
	return out, nil
}
