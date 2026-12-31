package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The states of a job (the jobs table; internal/jobs runs them).
const (
	JobQueued  = "queued"
	JobRunning = "running"
	JobDone    = "done"
	// JobInterrupted: the server stopped while it was queued or running, and
	// its kind does not take it up again; what was not done is not done.
	JobInterrupted = "interrupted"
	// JobFailed: the job broke (a panic, an error of its own, or its progress
	// could not be written); failed lists what was being done.
	JobFailed = "failed"
	// JobCancelled: someone stopped it.
	JobCancelled = "cancelled"
)

// JobTrouble, in a JobFilter, is no state of a job: it lists those that failed
// or are done with items that failed.
const JobTrouble = "trouble"

// JobEnded reports whether a job in this state has ended.
func JobEnded(state string) bool { return state != JobQueued && state != JobRunning }

// JobFailure is one item of a job that did not work, and why.
type JobFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
	// Path and Bytes are the file of the item it failed for, when it was one.
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	// StartAgain is spaces.HistoryIncompleteError.StartAgain of a connection.
	StartAgain bool `json:"startAgain,omitempty"`
}

// Job is a row of jobs.
type Job struct {
	ID, TenantID, Kind string
	// Subject is what the job works on (a space, a recycle item), or "" for
	// many.
	Subject string
	// LockKey, when set, allows one queued or running job per key.
	LockKey            string
	MadeBy, MadeByName string
	// Capacity is the acting scope the job was asked in: site_admin,
	// tenant_admin, or "" (the server's own work).
	Capacity string
	// SiteOnly: a site administrator started it; only site administrators see
	// it (as such an export, see Export.SiteOnly).
	SiteOnly bool
	// Params is the request, as its kind reads it (JSON).
	Params                json.RawMessage
	State                 string
	Total, Done           int64
	BytesTotal, BytesDone int64
	Failed                []JobFailure
	Error                 string
	Result                json.RawMessage
	Attempt               int
	Runner                string
	Created, Started      time.Time
	Updated, Expires      time.Time
	// Progressed is when the job's progress was last written while it ran (zero until it is claimed): what
	// "no progress for N minutes" reads, which Updated cannot say (it is not touched by a progress write).
	Progressed time.Time
	LeaseUntil time.Time
	// Step names where a running job is ("" for a kind with none). NotBefore is when a queued job that
	// waits is started again; Stalled counts its claims since its last progress.
	Step      string
	NotBefore time.Time
	Stalled   int
}

const jobCols = `id, tenant_id, kind, subject, lock_key, made_by, made_by_name, capacity, site_only, params, state, total, done, bytes_total, bytes_done,
	failed, error, result, attempt, runner, lease_until, created, started, updated, expires, progressed, step, not_before, stalled`

func scanJob(sc interface{ Scan(...any) error }) (*Job, error) {
	var j Job
	var params, failed, result string
	var site int64
	var lease, created, started, updated, expires, progressed, notBefore int64
	if err := sc.Scan(&j.ID, &j.TenantID, &j.Kind, &j.Subject, &j.LockKey, &j.MadeBy, &j.MadeByName, &j.Capacity, &site, &params, &j.State,
		&j.Total, &j.Done, &j.BytesTotal, &j.BytesDone, &failed, &j.Error, &result, &j.Attempt, &j.Runner, &lease, &created, &started, &updated, &expires, &progressed, &j.Step, &notBefore, &j.Stalled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	j.SiteOnly = site != 0
	j.Params, j.Result = json.RawMessage(params), json.RawMessage(result)
	_ = json.Unmarshal([]byte(failed), &j.Failed)
	j.LeaseUntil, j.Created, j.Started, j.Updated, j.Expires = msOrZero(lease), fromMS(created), msOrZero(started), fromMS(updated), msOrZero(expires)
	j.Progressed, j.NotBefore = msOrZero(progressed), msOrZero(notBefore)
	return &j, nil
}

func jsonOr(b json.RawMessage, empty string) string {
	if len(b) == 0 {
		return empty
	}
	return string(b)
}

func failedJSON(f []JobFailure) string {
	if len(f) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(f)
	return string(b)
}

func msOrZeroOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// ErrJobLocked is returned by InsertJob when a queued or running job holds the
// lock key already.
var ErrJobLocked = errors.New("store: another job holds the lock")

// InsertJob adds a job, queued unless State says otherwise. A job whose lock
// key a queued or running job holds is refused with ErrJobLocked (jobs_lock:
// two inserts at once, one wins).
func InsertJob(ctx context.Context, q Q, j Job) error {
	if j.State == "" {
		j.State = JobQueued
	}
	_, err := q.Exec(ctx, `INSERT INTO jobs(`+jobCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.TenantID, j.Kind, j.Subject, j.LockKey, j.MadeBy, j.MadeByName, j.Capacity, b2i(j.SiteOnly), jsonOr(j.Params, "{}"), j.State,
		j.Total, j.Done, j.BytesTotal, j.BytesDone, failedJSON(j.Failed), j.Error, jsonOr(j.Result, "{}"), j.Attempt, j.Runner, msOrZeroOf(j.LeaseUntil),
		ms(j.Created), msOrZeroOf(j.Started), ms(j.Created), msOrZeroOf(j.Expires), msOrZeroOf(j.Progressed),
		j.Step, msOrZeroOf(j.NotBefore), j.Stalled)
	if err != nil && j.LockKey != "" && IsUnique(err) {
		return ErrJobLocked
	}
	return err
}

// GetJob returns a job of a tenant in the scope; a tenant's scope does not see
// the site's jobs (SiteOnly).
func GetJob(ctx context.Context, q Q, sc Scope, id string) (*Job, error) {
	cond, args := sc.cond("tenant_id")
	if !sc.all && !sc.siteJobs {
		cond += " AND site_only = 0"
	}
	return scanJob(q.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs WHERE id = ? AND `+cond, append([]any{id}, args...)...))
}

// Sees reports whether the scope sees a job of this tenant (as GetJob does).
func (sc Scope) Sees(j *Job) bool {
	if sc.all {
		return true
	}
	return sc.tenant != "" && j.TenantID == sc.tenant && (!j.SiteOnly || sc.siteJobs)
}

// ActiveJobs returns the queued and running jobs, oldest first. It reads
// jobs_active, which holds only them: a handful of rows.
func ActiveJobs(ctx context.Context, q Q) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE state IN ('queued', 'running') ORDER BY state, created, id`)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// JobsUnderWay returns the queued and running jobs of the kinds that have
// recorded something of what they did (JobCheckpoint). The many that may wait
// without having run are left out by the database: ten thousand of them
// would take a good part of a second to read.
func JobsUnderWay(ctx context.Context, q Q, kinds ...string) ([]*Job, error) {
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE state IN ('queued', 'running') AND result <> '{}'
		AND kind IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(kinds)), ", ")+`)`, args...)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// JobsActiveWith returns the queued and running jobs of a kind whose params match
// the LIKE pattern, whether they have recorded anything or not.
func JobsActiveWith(ctx context.Context, q Q, kind, pattern string) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE state IN ('queued', 'running') AND kind = ? AND params LIKE ?`, kind, pattern)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// JobsBy returns every job of a kind the person made, the newest first.
func JobsBy(ctx context.Context, q Q, kind, person string) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE made_by = ? AND kind = ? ORDER BY created DESC, id DESC`, person, kind)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// JobsOfKind returns every job of a kind, the newest first.
func JobsOfKind(ctx context.Context, q Q, kind string) ([]*Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE kind = ? ORDER BY created DESC, id DESC`, kind)
	if err != nil {
		return nil, err
	}
	return scanJobs(rows)
}

// SetEndedJobResult writes the result of a job that has ended.
func SetEndedJobResult(ctx context.Context, q Q, id string, result []byte) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET result = ? WHERE id = ? AND state NOT IN ('queued', 'running')`, jsonOr(result, "{}"), id)
	return oneRow(res, err)
}

func scanJobs(rows *sql.Rows) ([]*Job, error) {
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

// ClaimJob takes a queued job for the runner: one statement on the primary key,
// which only one of two runners asking at once wins (false for the other, and
// for a job that is not queued any more).
func ClaimJob(ctx context.Context, q Q, id, runner string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE jobs SET state = 'running', runner = ?, attempt = attempt + 1, started = ?, updated = ?, progressed = ?, stalled = stalled + 1, not_before = 0 WHERE id = ? AND state = 'queued'`,
		runner, ms(now), ms(now), ms(now), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// JobProgress records how far a running job is (its step and counts), and when (progressed);
// advanced says it got further than any run before, which clears stalled. It changes no indexed
// column (not even updated), so on PostgreSQL it is a HOT update.
func JobProgress(ctx context.Context, q Q, j Job, advanced bool, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET step = ?, done = ?, total = ?, bytes_done = ?, bytes_total = ?, failed = ?, progressed = ?,
		stalled = CASE WHEN ? = 1 THEN 0 ELSE stalled END WHERE id = ? AND state = 'running'`,
		j.Step, j.Done, j.Total, j.BytesDone, j.BytesTotal, failedJSON(j.Failed), ms(now), b2i(advanced), j.ID)
	return oneRow(res, err)
}

// DeferJob puts a running job back in the queue with how far it is, not to be started before
// notBefore. A wait that is not counted takes back the claim's count in stalled.
func DeferJob(ctx context.Context, q Q, j Job, notBefore time.Time, counted bool, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET state = 'queued', runner = '', progressed = 0, updated = ?, not_before = ?,
		stalled = CASE WHEN ? = 0 AND stalled > 0 THEN stalled - 1 ELSE stalled END,
		step = ?, done = ?, total = ?, bytes_done = ?, bytes_total = ?, failed = ? WHERE id = ? AND state = 'running'`,
		ms(now), msOrZeroOf(notBefore), b2i(counted), j.Step, j.Done, j.Total, j.BytesDone, j.BytesTotal, failedJSON(j.Failed), j.ID)
	return oneRow(res, err)
}

// JobCheckpoint writes the result of a running job ahead of its end: what a later run reads of
// where this one was.
func JobCheckpoint(ctx context.Context, q Q, id string, result []byte) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET result = ? WHERE id = ? AND state = 'running'`, jsonOr(result, "{}"), id)
	return oneRow(res, err)
}

// LastJobOf returns the newest job of a kind on the subject, whatever became of it (ErrNotFound
// when there is none). It reads jobs_subject.
func LastJobOf(ctx context.Context, q Q, kind, subject string) (*Job, error) {
	return scanJob(q.QueryRow(ctx, `SELECT `+jobCols+` FROM jobs WHERE subject = ? AND subject <> '' AND kind = ? ORDER BY created DESC, id DESC LIMIT 1`, subject, kind))
}

// LastJobsOf is LastJobOf of many subjects at once, by subject; one without a job
// is not in the answer.
func LastJobsOf(ctx context.Context, q Q, kind string, subjects []string) (map[string]*Job, error) {
	out := map[string]*Job{}
	for part := range slices.Chunk(subjects, 200) {
		args := []any{kind}
		for _, s := range part {
			args = append(args, s)
		}
		rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE kind = ? AND subject <> '' AND subject IN (`+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)
			ORDER BY created, id`, args...)
		if err != nil {
			return nil, err
		}
		jobs, err := scanJobs(rows)
		if err != nil {
			return nil, err
		}
		for _, j := range jobs {
			out[j.Subject] = j
		}
	}
	return out, nil
}

// EndJob records how a job ended, from the state it was in (from): a job that
// another hand ended first (cancelled while queued, say) is left as it is, and
// ErrNotFound says so.
func EndJob(ctx context.Context, q Q, j Job, from string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET state = ?, done = ?, bytes_done = ?, total = ?, bytes_total = ?, failed = ?, error = ?, result = ?, runner = '', updated = ?
		WHERE id = ? AND state = ?`,
		j.State, j.Done, j.BytesDone, j.Total, j.BytesTotal, failedJSON(j.Failed), j.Error, jsonOr(j.Result, "{}"), ms(now), j.ID, from)
	return oneRow(res, err)
}

// RequeueJob puts a job that was running back in the queue (its kind takes it
// up again after a restart). An export starts again from nothing: what it had
// written is removed, so its progress is not counted (it would count twice, in
// its size and in a person's quota, once the second run ends).
func RequeueJob(ctx context.Context, q Q, id string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET state = 'queued', runner = '', updated = ?,
		progressed = 0, done = CASE WHEN kind = 'export' THEN 0 ELSE done END, bytes_done = CASE WHEN kind = 'export' THEN 0 ELSE bytes_done END
		WHERE id = ? AND state = 'running'`, ms(now), id)
	return oneRow(res, err)
}

// SetJobState moves a job from one state to another (a restart's outcome, a
// cancel of a queued job); ErrNotFound when it was not in from.
func SetJobState(ctx context.Context, q Q, id, from, to string, now time.Time) error {
	res, err := q.Exec(ctx, `UPDATE jobs SET state = ?, runner = '', updated = ? WHERE id = ? AND state = ?`, to, ms(now), id, from)
	return oneRow(res, err)
}

// JobKeep is how long a job that ended is kept after its last change: GET
// /api/admin/jobs/{id} answers it until then.
const JobKeep = 30 * 24 * time.Hour

// PruneJobs deletes the jobs that ended before the given time (the daily pass;
// a queued or running job is never deleted, nor an export, whose file its days
// decide (ExpiredExports), nor a job that holds a recycle item). A person's
// moves to their own repositories (storage.own) stay together until the last of
// them has been over for that long. It reads jobs_updated.
func PruneJobs(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM jobs WHERE updated < ? AND state NOT IN ('queued', 'running') AND expires = 0
		AND id NOT IN (SELECT job_id FROM recycle_items WHERE job_id <> '')
		AND (kind <> '`+JobStorageOwn+`' OR made_by NOT IN (SELECT made_by FROM jobs WHERE kind = '`+JobStorageOwn+`'
			AND (state IN ('queued', 'running') OR updated >= ?)))`, ms(before), ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// TenantsOf returns the tenant of each of the spaces, people or recycle items
// (kind "spaces", "users", "items") with these ids, whoever they belong to: what
// a bulk job works on, for its queue. Ids that are not there are left out.
func TenantsOf(ctx context.Context, q Q, kind string, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	var query string
	switch kind {
	case "spaces":
		query = `SELECT id, tenant_id FROM spaces WHERE id IN (` + ph + `)`
	case "users":
		query = `SELECT id, '` + DefaultTenantID + `' FROM users WHERE deleted_at IS NULL AND id IN (` + ph + `)`
	case "items":
		query = `SELECT id, tenant_id FROM recycle_items WHERE id IN (` + ph + `)`
	default:
		return out, nil
	}
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, t string
		if err := rows.Scan(&id, &t); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}

// DeleteJob removes the row of a job that has ended (an export deleted or
// expired).
func DeleteJob(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM jobs WHERE id = ? AND state NOT IN ('queued', 'running')`, id)
	return oneRow(res, err)
}

// jobCond is which jobs the scope sees (as GetJob has it).
func jobCond(sc Scope) (string, []any) {
	cond, args := sc.cond("tenant_id")
	if !sc.all && !sc.siteJobs {
		cond += " AND site_only = 0"
	}
	return cond, args
}

// JobFilter picks a page of ListJobs.
type JobFilter struct {
	// Kinds, when set, are the kinds listed ("export", "bulk", ...).
	Kinds []string
	// State, when set, is the state listed; JobTrouble for the jobs that failed
	// or finished with failures.
	State string
	// NotCapacity, when set, leaves out the jobs made with this capacity.
	NotCapacity string
	// After is the cursor of the page ("<created ms>:<id>"; "" for the first).
	After string
	Limit int
}

// ListJobs returns a page of the jobs the scope sees, newest first; next is the
// cursor of the following page. It reads jobs_tenant for a tenant; the table
// holds the jobs of the last month and the active ones, so the whole server's
// list is a scan of a few rows.
func ListJobs(ctx context.Context, q Q, sc Scope, f JobFilter) (out []*Job, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	cond, args := jobCond(sc)
	where := []string{cond}
	if len(f.Kinds) > 0 {
		where = append(where, `kind IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(f.Kinds)), ", ")+`)`)
		for _, k := range f.Kinds {
			args = append(args, k)
		}
	}
	if f.State == JobTrouble {
		where = append(where, `(state = 'failed' OR (state = 'done' AND failed <> '[]'))`)
	} else if f.State != "" {
		where, args = append(where, `state = ?`), append(args, f.State)
	}
	if f.NotCapacity != "" {
		where, args = append(where, `capacity <> ?`), append(args, f.NotCapacity)
	}
	if f.After != "" {
		at, id, ok := strings.Cut(f.After, ":")
		n, perr := strconv.ParseInt(at, 10, 64)
		if !ok || perr != nil {
			return nil, "", ErrBadCursor
		}
		where = append(where, `(created < ? OR (created = ? AND id < ?))`)
		args = append(args, n, n, id)
	}
	args = append(args, f.Limit+1)
	rows, err := q.Query(ctx, `SELECT `+jobCols+` FROM jobs WHERE `+strings.Join(where, " AND ")+` ORDER BY created DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(out) > f.Limit {
		out = out[:f.Limit]
		last := out[len(out)-1]
		next = strconv.FormatInt(ms(last.Created), 10) + ":" + last.ID
	}
	return out, next, nil
}

// LastJobCreated is when the newest job of a kind that belongs to the tenant was
// made, whatever became of it (false when there is none): one read of
// jobs_tenant. The daily pass of a kind that runs once a day asks it.
func LastJobCreated(ctx context.Context, q Q, tenant, kind string) (time.Time, bool, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT created FROM jobs WHERE tenant_id = ? AND kind = ? ORDER BY created DESC, id DESC LIMIT 1`, tenant, kind).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return fromMS(at), err == nil, err
}

// JobLockHeld says whether a queued or running job holds the lock key: one read
// of jobs_lock.
func JobLockHeld(ctx context.Context, q Q, key string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM jobs WHERE lock_key = ? AND state IN ('queued', 'running') LIMIT 1`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// LastMoveDone is when the newest job of the kind on the subject that ended well
// ended, leaving out those marked "exempt" in their params; ErrNotFound when
// there is none.
func LastMoveDone(ctx context.Context, q Q, kind, subject string) (time.Time, error) {
	rows, err := q.Query(ctx, `SELECT updated, params FROM jobs WHERE subject = ? AND subject <> '' AND kind = ? AND state = ? ORDER BY updated DESC`, subject, kind, JobDone)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var params string
		if err := rows.Scan(&at, &params); err != nil {
			return time.Time{}, err
		}
		var p struct {
			Exempt bool `json:"exempt"`
		}
		if json.Unmarshal([]byte(params), &p) == nil && p.Exempt {
			continue
		}
		return time.UnixMilli(at).UTC(), nil
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, err
	}
	return time.Time{}, ErrNotFound
}
