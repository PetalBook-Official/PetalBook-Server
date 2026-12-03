package store

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// The lists the administration's home reads. Each one is a range of an index
// cut at DashCap+1 rows: what the home shows is a short sample, a count that
// stops at DashCap and whether it was cut there. Nothing here walks spaces,
// people or tenants: a function that cannot be answered from an index that ends
// where it is cut is not in this file.

// DashCap is how many rows the home counts up to: a count of DashCap with More
// set is "DashCap+" (the web shows 99+).
const DashCap = 100

// Ref is one thing the home names: a space, a job, a token, a domain, a
// tenant, a request, a person. Detail is the one word that says what is wrong
// with it (an error kind, a job's kind, a quota) and At when.
type Ref struct {
	ID, Name, TenantID, Detail string
	At                         time.Time
}

// Capped is a short list with the count it was taken from: Count stops at
// DashCap and More says it was cut there. Items has at most the sample asked
// for.
type Capped struct {
	Items []Ref
	Count int
	More  bool
}

// capped makes the answer from the rows read (at most DashCap+1 of them): the
// sample is the first rows.
func capped(rows []Ref, sample int) Capped {
	c := Capped{Count: len(rows)}
	if len(rows) > DashCap {
		c.Count, c.More = DashCap, true
	}
	c.Items = rows[:min(len(rows), sample)]
	return c
}

// scanRefs runs a query that selects id, name, tenant, detail and a time in
// milliseconds (0: none) and reads its rows.
func scanRefs(ctx context.Context, q Q, query string, args ...any) ([]Ref, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ref
	for rows.Next() {
		var r Ref
		var at int64
		if err := rows.Scan(&r.ID, &r.Name, &r.TenantID, &r.Detail, &at); err != nil {
			return nil, err
		}
		if at > 0 {
			r.At = fromMS(at)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FailingRemotes lists the spaces whose remote is in one of states ('error' and
// 'rewritten' together, or 'offline'), oldest first: what the spaces list's
// remote=error and remote=offline show, so that a card counts what its View all
// opens (a space whose content was set aside is in it too, its kind saying so,
// and RescuedRemotes lists those apart as well). One range of the index on the
// remote's state for each state, cut at DashCap+1; the rows join the remote's
// primary key for what kind of error it is. A scope that leaves personal spaces
// out does (spaceCond).
func FailingRemotes(ctx context.Context, q Q, sc Scope, states []string, sample int) (Capped, error) {
	cond, args := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	var all []Ref
	var created = map[string]int64{}
	for _, state := range states {
		rows, err := q.Query(ctx, `SELECT s.id, s.name, s.tenant_id, COALESCE(r.error_kind, ''), s.created
			FROM spaces s LEFT JOIN remotes r ON r.space_id = s.id AND r.role = 'content'
			WHERE s.remote_state = ? AND `+cond+`
			ORDER BY s.created, s.id LIMIT ?`, append(append([]any{state}, args...), DashCap+1)...)
		if err != nil {
			return Capped{}, err
		}
		for rows.Next() {
			var r Ref
			var c int64
			if err := rows.Scan(&r.ID, &r.Name, &r.TenantID, &r.Detail, &c); err != nil {
				rows.Close()
				return Capped{}, err
			}
			created[r.ID] = c
			all = append(all, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Capped{}, err
		}
	}
	if len(states) > 1 {
		sort.Slice(all, func(i, j int) bool {
			if a, b := created[all[i].ID], created[all[j].ID]; a != b {
				return a < b
			}
			return all[i].ID < all[j].ID
		})
	}
	return capped(all, sample), nil
}

// RescuedRemotes lists the spaces whose content a refetch set aside: the rows of
// the partial index remotes_rescued, each joined to its space by key.
func RescuedRemotes(ctx context.Context, q Q, sc Scope, sample int) (Capped, error) {
	cond, args := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	rows, err := scanRefs(ctx, q, `SELECT s.id, s.name, s.tenant_id, r.error_kind, 0
		FROM remotes r JOIN spaces s ON s.id = r.space_id
		WHERE r.role = 'content' AND r.error_kind = 'rescued' AND `+cond+` ORDER BY r.space_id LIMIT ?`, append(args, DashCap+1)...)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// TroubleJobs lists the jobs of the kinds that failed, or finished with some
// part failed, since a time, newest first: a range of jobs_trouble (of its
// tenant, or across tenants). An empty kinds list is no job at all.
func TroubleJobs(ctx context.Context, q Q, sc Scope, kinds []string, since time.Time, sample int) (Capped, error) {
	if len(kinds) == 0 {
		return Capped{}, nil
	}
	cond, args := jobCond(sc)
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(kinds)), ", ")
	args = append(args, ms(since))
	for _, k := range kinds {
		args = append(args, k)
	}
	rows, err := scanRefs(ctx, q, `SELECT id, subject, tenant_id, kind, updated FROM jobs
		WHERE (state = 'failed' OR (state = 'done' AND failed <> '[]')) AND `+cond+` AND updated >= ? AND kind IN (`+marks+`)
		ORDER BY updated DESC, id LIMIT ?`, append(args, DashCap+1)...)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// TroubleDomains lists the domain claims the daily recheck cancelled or whose
// record it did not find: the rows of the partial index tenant_domains_trouble.
func TroubleDomains(ctx context.Context, q Q, sc Scope, sample int) (Capped, error) {
	cond, args := sc.cond("tenant_id")
	rows, err := scanRefs(ctx, q, `SELECT domain, domain, tenant_id, CASE WHEN lapsed_at > 0 THEN 'lapsed' ELSE 'missing' END,
		CASE WHEN lapsed_at > 0 THEN lapsed_at ELSE missing_since END
		FROM tenant_domains WHERE (lapsed_at > 0 OR missing_since > 0) AND `+cond+` ORDER BY tenant_id, domain LIMIT ?`, append(args, DashCap+1)...)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// ExpiringTokens lists the tokens that expire between from and before and are
// not revoked, the soonest first: a range of api_tokens_expiring.
func ExpiringTokens(ctx context.Context, q Q, sc Scope, from, before time.Time, sample int) (Capped, error) {
	cond, args := sc.cond("tenant_id")
	rows, err := scanRefs(ctx, q, `SELECT id, name, tenant_id, '', expires FROM api_tokens
		WHERE expires > 0 AND revoked = 0 AND expires >= ? AND expires <= ? AND `+cond+` ORDER BY expires, id LIMIT ?`,
		append([]any{ms(from), ms(before)}, append(args, DashCap+1)...)...)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// TenantsOver lists the tenants that are over one of their totals (Detail is
// the quotas, comma separated; the name is the caller's to give, from memory):
// the rows of the partial index usage_tenant_over, which holds only them.
func TenantsOver(ctx context.Context, q Q, sample int) (Capped, error) {
	rows, err := scanRefs(ctx, q, `SELECT id, '', id, over, 0 FROM usage WHERE kind = 'tenant' AND over <> '' ORDER BY id LIMIT ?`, DashCap+1)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// PendingJoins lists the requests to join a tenant that wait and have not
// expired, oldest first: a range of join_requests_list.
func PendingJoins(ctx context.Context, q Q, tenant string, now time.Time, sample int) (Capped, error) {
	rows, err := scanRefs(ctx, q, `SELECT id, name, tenant_id, domain, created FROM join_requests
		WHERE tenant_id = ? AND state = 'pending' AND expires > ? ORDER BY created, id LIMIT ?`, tenant, ms(now), DashCap+1)
	if err != nil {
		return Capped{}, err
	}
	return capped(rows, sample), nil
}

// MarkedUser is a person's usage row that is over a limit or near one.
type MarkedUser struct {
	ID, Username, Name, TenantID string
	Over, Near                   []string
}

// MarkedUsers is a short list of the people whose usage is over a limit or
// near one, by id (not by how much: it is a list of who to look at, and View
// all has the ranking): the rows of the partial index usage_marks (of one
// tenant) or usage_marks_all, with the scope's condition of the plain list of
// people by usage (Scope.usageRows), cut before the names are looked up. Count
// counts the rows, a person with rows in several tenants once for each; a
// deleted person is left out, as the list leaves them out.
func MarkedUsers(ctx context.Context, q Q, sc Scope, sample int) (out []MarkedUser, count int, more bool, err error) {
	cond, args := sc.usageRows()
	rows, err := q.Query(ctx, `SELECT p.id, p.tenant_id, p.over, p.near, u.username, u.name
		FROM (SELECT id, tenant_id, over, near FROM usage WHERE kind = 'user' AND (over <> '' OR near <> '') AND `+cond+` ORDER BY id, tenant_id LIMIT ?) p
		JOIN users u ON u.id = p.id AND u.deleted_at IS NULL`, append(args, DashCap+1)...)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var m MarkedUser
		var over, near string
		if err := rows.Scan(&m.ID, &m.TenantID, &over, &near, &m.Username, &m.Name); err != nil {
			return nil, 0, false, err
		}
		m.Over, m.Near = splitOver(over), splitOver(near)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	// The join does not promise the order of its left side: at most DashCap+1 rows
	// are put back in order of id here.
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].TenantID < out[j].TenantID
	})
	count = len(out)
	if count > DashCap {
		count, more = DashCap, true
	}
	return out[:min(len(out), sample)], count, more, nil
}

// TenantFacts are the stored counts of a tenant's usage row that the home
// shows: one primary-key read.
type TenantFacts struct {
	People, Spaces, Bytes, Pages, HeldBytes, Overdue int64
	Over, Near                                       []string
}

// GetTenantFacts reads a tenant's usage row (all zeros when it has none).
func GetTenantFacts(ctx context.Context, q Q, id string) (TenantFacts, error) {
	var f TenantFacts
	var over, near string
	err := q.QueryRow(ctx, `SELECT people, spaces, bytes, pages, held_bytes, overdue_spaces, over, near FROM usage WHERE kind = 'tenant' AND id = ? AND tenant_id = ?`, id, id).
		Scan(&f.People, &f.Spaces, &f.Bytes, &f.Pages, &f.HeldBytes, &f.Overdue, &over, &near)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return f, err
	}
	f.Over, f.Near = splitOver(over), splitOver(near)
	return f, nil
}

// SiteFacts are the sums of every tenant's usage row (the people counted once
// each, as the storage summary counts them): one aggregate over the rows of the
// tenants, O(tenants). The home keeps it for a minute.
type SiteFacts struct {
	People, Spaces, Bytes, HeldBytes, Overdue int64
}

// GetSiteFacts sums the tenants' usage rows.
func GetSiteFacts(ctx context.Context, q Q) (SiteFacts, error) {
	var f SiteFacts
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(spaces), 0), COALESCE(SUM(bytes), 0), COALESCE(SUM(held_bytes), 0), COALESCE(SUM(overdue_spaces), 0),
		COALESCE(SUM(CASE WHEN id = '`+DefaultTenantID+`' THEN people + org_people ELSE 0 END), 0) FROM usage WHERE kind = 'tenant'`).
		Scan(&f.Spaces, &f.Bytes, &f.HeldBytes, &f.Overdue, &f.People)
	return f, err
}

// LastMeasured is when a space of the scope was last measured (zero: never): the
// newest of the queue, one lookup of its index.
func LastMeasured(ctx context.Context, q Q, sc Scope) (time.Time, error) {
	cond, args := sc.cond("tenant_id")
	var at int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(measured_at), 0) FROM space_measure WHERE `+cond, args...).Scan(&at); err != nil {
		return time.Time{}, err
	}
	if at == 0 {
		return time.Time{}, nil
	}
	return fromMS(at), nil
}
