package store

// The lists of who is not done (docs/api.md, "Who is not done"): the people and
// the organizations with spaces that have a last day.

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// DueFilter narrows a list to those with spaces that have a last day, and asks
// for what each of its items says of them.
type DueFilter struct {
	// Missing: "notes", "assets" or "any"; "" keeps everybody (organizations only).
	Missing       string
	Notes, Assets RemotePolicy
}

// DueCounts is what is not done of a person or an organization.
type DueCounts struct {
	// Spaces whose notes have a last day, and those whose attachments have one.
	Notes, Assets int64
	// The nearest of those days, and the prolonged day (zero: none).
	Deadline, AssetsDeadline, Until time.Time
	// MoveFailed is set when the last move of one of those spaces failed.
	MoveFailed bool
}

// moveJobs are the kinds of job that move a space's notes or attachments.
const moveJobs = `('` + JobStorageOwn + `', '` + JobRemoteConnect + `', '` + JobStorageMove + `', 'assets.move')`

// moveFailedSQL says whether the last move of a space s failed.
const moveFailedSQL = `(CASE WHEN EXISTS (SELECT 1 FROM jobs j WHERE j.subject = s.id AND j.subject <> '' AND j.kind IN ` + moveJobs + ` AND j.state = '` + JobFailed + `'
	AND NOT EXISTS (SELECT 1 FROM jobs l WHERE l.subject = s.id AND l.subject <> '' AND l.kind IN ` + moveJobs + `
		AND (l.created > j.created OR (l.created = j.created AND l.id > j.id)))) THEN 1 ELSE 0 END)`

// dueByOwner is the table of who is not done, one row for a person (SubjectUser)
// or an organization, by the column who.
func dueByOwner(kind string, f DueFilter) (string, []any) {
	cols, args := dueColumns(f.Notes, f.Assets)
	spaces := `SELECT ` + cols + `, ` + moveFailedSQL + ` AS failed FROM spaces s`
	who, from := `d.tenant_id`, `(`+spaces+`) d`
	cond := `d.personal = 0 AND d.tenant_id <> '` + DefaultTenantID + `'`
	if kind == SubjectUser {
		who, from = `om.user_id`, from+` JOIN space_members om ON om.space_id = d.id AND om.role = 'owner'`
		cond = `(d.personal = 1 OR d.tenant_id = '` + DefaultTenantID + `')`
	}
	return `(SELECT who, COUNT(nday) AS notes, COUNT(aday) AS assets, MIN(nday) AS nday, MIN(aday) AS aday, MAX(failed) AS failed,
			CASE WHEN MIN(aday) IS NULL OR MIN(nday) <= MIN(aday) THEN MIN(nday) ELSE MIN(aday) END AS day
		FROM (SELECT ` + who + ` AS who, d.nday AS nday, d.aday AS aday, d.failed AS failed FROM ` + from + `
			WHERE ` + cond + ` AND (d.nday IS NOT NULL OR d.aday IS NOT NULL)) x GROUP BY who)`, args
}

// missingDue keeps the rows of the table of dueByOwner, named due, that miss what
// is asked for.
func missingDue(missing string) (string, bool) {
	switch missing {
	case "":
		return "", true
	case "notes":
		return `due.notes > 0`, true
	case "assets":
		return `due.assets > 0`, true
	case "any":
		return `due.who IS NOT NULL`, true
	}
	return "", false
}

// dueScan takes the columns of dueSelect.
type dueScan struct {
	notes, assets, failed, until sql.NullInt64
	nday, aday                   sql.NullInt64
}

func dueSelect(kind, id string) string {
	return `due.notes, due.assets, due.nday, due.aday, due.failed,
		(SELECT sd.until FROM storage_deadlines sd WHERE sd.subject_kind = '` + kind + `' AND sd.subject_id = ` + id + `)`
}

func (d *dueScan) dest() []any {
	return []any{&d.notes, &d.assets, &d.nday, &d.aday, &d.failed, &d.until}
}

func (d *dueScan) counts() DueCounts {
	at := func(v sql.NullInt64) time.Time {
		if !v.Valid || v.Int64 == 0 {
			return time.Time{}
		}
		return fromMS(v.Int64)
	}
	return DueCounts{Notes: d.notes.Int64, Assets: d.assets.Int64, Deadline: at(d.nday), AssetsDeadline: at(d.aday), Until: at(d.until),
		MoveFailed: d.failed.Int64 != 0}
}

// DueOrganization is an organization with its enabled administrators and what it
// has not done.
type DueOrganization struct {
	ID, Slug, Name string
	Administrators int64
	Due            DueCounts
	nameKey        string
	day            sql.NullInt64
}

// OrganizationSorts are the names ListDueOrganizations sorts by.
var OrganizationSorts = []string{"name", "deadline"}

var organizationSorts = []sortSpec{
	{name: "name", col: "t.name_key", text: true},
	{name: "deadline", col: "due.day", none: "due.day IS NULL", has: "due.day IS NOT NULL"},
}

// OrganizationFilter picks a page of ListDueOrganizations.
type OrganizationFilter struct {
	Query       string
	Due         DueFilter
	Sort, Order string
	After       string
	Limit       int
}

// ListDueOrganizations returns one page of the organizations, the default one
// never among them.
func ListDueOrganizations(ctx context.Context, q Q, f OrganizationFilter) (out []DueOrganization, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Sort == "" {
		f.Sort = "name"
	}
	k, ok := pickSort("organizations", organizationSorts, f.Sort, f.Order)
	missing, known := missingDue(f.Due.Missing)
	if !ok || !known {
		return nil, "", ErrBadFilter
	}
	table, targs := dueByOwner(SubjectTenant, f.Due)
	where := []string{`t.id <> '` + DefaultTenantID + `'`}
	args := append([]any(nil), targs...)
	if f.Query != "" {
		pat := "%" + likeEscape(FoldName(f.Query)) + "%"
		where = append(where, `(t.name_key LIKE ? ESCAPE '\' OR t.slug LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat)
	}
	if missing != "" {
		where = append(where, missing)
	}
	// Those the administrators' list counts, and who can sign in.
	admins := `(SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.tenant_id = t.id AND m.role = 'admin' AND m.state = 'active')`
	pq := pageQuery{k: k, idCol: "t.id", cursor: f.After, limit: f.Limit}
	err = pq.run(func(extra string, eargs []any, orderBy string, n int, none bool) (int, error) {
		w := append(append([]string(nil), where...), extra)
		a := append(append(append([]any(nil), args...), eargs...), n)
		rows, err := q.Query(ctx, `SELECT t.id, t.slug, t.name, t.name_key, due.day, `+admins+`, `+dueSelect(SubjectTenant, "t.id")+`
			FROM tenants t LEFT JOIN `+table+` due ON due.who = t.id WHERE `+strings.Join(nonEmpty(w), " AND ")+` ORDER BY `+orderBy+` LIMIT ?`, a...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		got := 0
		for rows.Next() {
			var o DueOrganization
			var d dueScan
			if err := rows.Scan(append([]any{&o.ID, &o.Slug, &o.Name, &o.nameKey, &o.day, &o.Administrators}, d.dest()...)...); err != nil {
				return 0, err
			}
			o.Due = d.counts()
			out = append(out, o)
			got++
		}
		return got, rows.Err()
	})
	if err != nil {
		return nil, "", err
	}
	if len(out) > f.Limit {
		last := out[f.Limit-1]
		var v any = last.nameKey
		if f.Sort == "deadline" {
			v = last.day.Int64
		}
		next = k.cursorOf(v, last.ID, f.Sort == "deadline" && !last.day.Valid)
		out = out[:f.Limit]
	}
	return out, next, nil
}
