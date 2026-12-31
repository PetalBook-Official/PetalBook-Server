package store

// Exports (milestone 3.5, docs/api.md "Exports"): a zip of what some spaces
// hold, made on request and kept for exports.days. An export is a job of kind
// "export" (internal/jobs): its params are an ExportParams, its result an
// ExportResult, its progress the sources done and the bytes written, and its
// expires the end of its days.

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"petalbook.app/core/engine/export"
)

// JobExport is the kind of the jobs that make an export.
const JobExport = "export"

// ExportParams is what an export job's params hold.
type ExportParams struct {
	Spaces  []ExportSource `json:"spaces"`
	History bool           `json:"history,omitempty"`
	// Format, when set, makes the export that of a person's space as the pages are
	// downloaded (engine/export): "md" or "site", of Folder ("" for the whole
	// space). Without it the export is the administration's full copy.
	Format string `json:"format,omitempty"`
	Folder string `json:"folder,omitempty"`
}

// MemberCapacity is the capacity of an export a person asked for in a space they
// read: it is theirs alone, and the administration neither lists nor downloads it.
const MemberCapacity = "member"

// ExportResult is what an export job's result holds once it has ended.
type ExportResult struct {
	// Path is the file, relative to the data directory.
	Path string `json:"path"`
	// Warnings is what the export could not include, a line each (of many, the
	// first), and Missing how many attachments that is.
	Warnings string `json:"warnings,omitempty"`
	Missing  int    `json:"missing,omitempty"`
	// Lacks says the same as Warnings for a program, one for each line.
	Lacks []export.Lack `json:"lacks,omitempty"`
	// ErrorCode is why the export failed (export.FailedFull and so on), kept by one
	// that the server's own work ended; the job's error is the sentence.
	ErrorCode string `json:"errorCode,omitempty"`
}

// ExportParamsOf reads the params of an export job.
func ExportParamsOf(j *Job) (p ExportParams) {
	_ = json.Unmarshal(j.Params, &p)
	return p
}

// ExportResultOf reads the result of an export job.
func ExportResultOf(j *Job) (r ExportResult) {
	_ = json.Unmarshal(j.Result, &r)
	return r
}

// ExportSource is one thing an export holds: a space (Space), or the space of a
// recycle item (Item).
type ExportSource struct {
	Space string `json:"space,omitempty"`
	Item  string `json:"item,omitempty"`
	Name  string `json:"name,omitempty"`
	// SpaceID is the space either way (for an item, the space it held), so that
	// a list of exports can link back to it while it exists.
	SpaceID string `json:"spaceId,omitempty"`
}

// OpenableSpaces says which of the spaces exist and are in the scope (a personal
// one never for a tenant administrator's scope, see AdminScopeOf): the ones an
// administrator with the scope may open. Spaces in the recycle bin do not exist.
// One query for each 500 ids.
func OpenableSpaces(ctx context.Context, q Q, sc Scope, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	const chunk = 500
	for len(ids) > 0 {
		n := min(chunk, len(ids))
		part := ids[:n]
		ids = ids[n:]
		cond, args := sc.spaceCond("tenant_id", "personal_of IS NULL")
		for _, id := range part {
			args = append(args, id)
		}
		rows, err := q.Query(ctx, `SELECT id FROM spaces WHERE `+cond+` AND id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(part)), ", ")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ExportBytes is the size of every export on the server that is made or being
// made: what counts against exports.maxBytes. Running exports count what they
// have written so far (bytes_done).
func ExportBytes(ctx context.Context, q Q) (n int64, err error) {
	err = q.QueryRow(ctx, `SELECT COALESCE(SUM(bytes_done), 0) FROM jobs WHERE kind = 'export' AND state IN ('done', 'running')`).Scan(&n)
	return
}

// ExpiredExports lists the export jobs whose days are over and that have ended
// (the oldest first, at most limit): the daily pass deletes their files and
// rows. It reads jobs_expires.
func ExpiredExports(ctx context.Context, q Q, now time.Time, limit int) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE kind = 'export' AND expires > 0 AND expires < ? AND state NOT IN ('queued', 'running') ORDER BY expires LIMIT ?`, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// MemberExportUse is what a person's exports take, those they made of one space and
// their account data (not the administration's archives: those have their organisation's
// cap, AdminExportUseOf, or the server's only): how many are queued or running (Active), how
// many are ready and not past their days (Kept), and the bytes of the ready ones and of
// those being written. A ready one past its days is not counted: the sweeper deletes it
// and nobody can download it.
type MemberExportUse struct {
	Active, Kept int
	Bytes        int64
}

// MemberExportUseOf reads it from jobs_made_by.
func MemberExportUseOf(ctx context.Context, q Q, user string, now time.Time) (u MemberExportUse, err error) {
	rows, err := q.Query(ctx, `SELECT state, COUNT(*), COALESCE(SUM(bytes_done), 0) FROM jobs WHERE made_by = ? AND kind = 'export' AND capacity = ?
		AND (state IN ('queued', 'running') OR (state = 'done' AND (expires = 0 OR expires >= ?))) GROUP BY state`, user, MemberCapacity, ms(now))
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		var b int64
		if err := rows.Scan(&state, &n, &b); err != nil {
			return u, err
		}
		switch state {
		case JobDone:
			u.Kept += n
			u.Bytes += b
		default:
			u.Active += n
			u.Bytes += b
		}
	}
	return u, rows.Err()
}

// AdminExportUseOf is what the console's archives of an organisation take, those every
// administrator of it made together (capacity tenant_admin; the site's administrator's are
// the server's only): how many are queued or running (Active) and how many are ready and
// not past their days (Kept). It reads jobs_tenant.
func AdminExportUseOf(ctx context.Context, q Q, tenant string, now time.Time) (u MemberExportUse, err error) {
	rows, err := q.Query(ctx, `SELECT state, COUNT(*) FROM jobs WHERE tenant_id = ? AND kind = 'export' AND capacity = 'tenant_admin'
		AND (state IN ('queued', 'running') OR (state = 'done' AND (expires = 0 OR expires >= ?))) GROUP BY state`, tenant, ms(now))
	if err != nil {
		return u, err
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return u, err
		}
		if state == JobDone {
			u.Kept += n
		} else {
			u.Active += n
		}
	}
	return u, rows.Err()
}

// ListMemberExports lists a person's exports of spaces, newest first, without
// those they cancelled or that the server's stop interrupted.
func ListMemberExports(ctx context.Context, q Q, user string, limit int) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE made_by = ? AND kind = 'export' AND capacity = ? AND state NOT IN ('cancelled', 'interrupted')
		ORDER BY created DESC, id DESC LIMIT ?`, user, MemberCapacity, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// GetMemberExport is one of the person's own exports of spaces; ErrNotFound for
// anyone else's, whoever asks.
func GetMemberExport(ctx context.Context, q Q, user, id string) (*Job, error) {
	return scanJob(q.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ? AND made_by = ? AND kind = 'export' AND capacity = ?`, id, user, MemberCapacity))
}

// ExpireJobNow sets the end of a job's days to now, so that the next pass of the
// sweeper deletes it (a cancelled export is not listed any more).
func ExpireJobNow(ctx context.Context, q Q, id string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE jobs SET expires = ? WHERE id = ?`, ms(now), id)
	return err
}

// QueuedExports is how many export jobs wait on the server (any person's).
func QueuedExports(ctx context.Context, q Q) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM jobs WHERE kind = 'export' AND state = 'queued'`).Scan(&n)
	return
}

// StampExportExpiry gives an export that ended its days, counted from now, unless it
// has an end of its days already (a person who deleted it set it to then: the
// sweeper takes it).
func StampExportExpiry(ctx context.Context, q Q, id string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE jobs SET expires = ? WHERE id = ? AND expires = 0`, ms(at), id)
	return err
}
