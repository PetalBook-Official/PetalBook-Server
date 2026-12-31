package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// The keys of tenant_usage_daily. The first four and the last two counters
// (edits, active people) are counted as they happen (AddUsageDaily); the others
// are totals the daily recount sets (SetUsageDaily). site_usage_daily has the
// same keys for the whole server, and SiteKeyActiveAccounts besides.
const (
	UsageKeyAPIRequests = "apiRequests"
	UsageKeyMCPRequests = "mcpRequests"
	UsageKeyMail        = "mail"
	UsageKeyOutgoing    = "outgoing"
	// UsageKeyEdits counts the requests that changed content (a page saved,
	// deleted, moved, a file uploaded; a draft is not one); UsageKeyActivePeople
	// the people of the tenant who used the server that day, once each.
	UsageKeyEdits        = "edits"
	UsageKeyActivePeople = "activePeople"
	UsageKeyPeople       = "people"
	UsageKeySpaces       = "spaces"
	UsageKeyBytes        = "bytes"
	UsageKeyPinnedBytes  = "pinnedBytes"
)

// SiteKeyActiveAccounts is the key of site_usage_daily that counts the accounts
// that were active on the day, once each (an account in several organisations
// is one here and one in each of theirs).
const SiteKeyActiveAccounts = "activeAccounts"

// UsageDay is the text of a day in tenant_usage_daily: the UTC date.
func UsageDay(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// UsageDailyRow is one key of one day of one tenant.
type UsageDailyRow struct {
	TenantID, Day, Key string
	Value              int64
}

// AddUsageDaily adds delta to a counter of a tenant's day, making it when
// there is none. It is one statement (no read before the write), so
// concurrent adds all count on SQLite and on PostgreSQL.
func AddUsageDaily(ctx context.Context, q Q, tenantID, day, key string, delta int64) error {
	_, err := q.Exec(ctx, `INSERT INTO tenant_usage_daily(tenant_id, day, key, value) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id, day, key) DO UPDATE SET value = tenant_usage_daily.value + excluded.value`,
		tenantID, day, key, delta)
	return err
}

// SetUsageDaily sets a total of a tenant's day (the daily recount's), replacing
// an earlier one.
func SetUsageDaily(ctx context.Context, q Q, tenantID, day, key string, value int64) error {
	_, err := q.Exec(ctx, `INSERT INTO tenant_usage_daily(tenant_id, day, key, value) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id, day, key) DO UPDATE SET value = excluded.value`,
		tenantID, day, key, value)
	return err
}

// ListUsageDaily returns a tenant's rows for the days from through to (both
// included, as UsageDay texts), in the order of the usage export: by day, then
// key.
func ListUsageDaily(ctx context.Context, q Q, tenantID, from, to string) ([]UsageDailyRow, error) {
	rows, err := q.Query(ctx, `SELECT tenant_id, day, key, value FROM tenant_usage_daily
		WHERE tenant_id = ? AND day >= ? AND day <= ? ORDER BY day, key`, tenantID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageDailyRow
	for rows.Next() {
		var r UsageDailyRow
		if err := rows.Scan(&r.TenantID, &r.Day, &r.Key, &r.Value); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FirstUsageDay is the first day a tenant has a daily row of any key ("" for
// none): the day counting began for it. One lookup at the start of the
// tenant's range of the primary key.
func FirstUsageDay(ctx context.Context, q Q, tenantID string) (string, error) {
	return firstDay(ctx, q, `SELECT day FROM tenant_usage_daily WHERE tenant_id = ? ORDER BY day LIMIT 1`, tenantID)
}

// FirstSiteUsageDay is FirstUsageDay for the server's rows: the first entry of
// the primary key of site_usage_daily.
func FirstSiteUsageDay(ctx context.Context, q Q) (string, error) {
	return firstDay(ctx, q, `SELECT day FROM site_usage_daily ORDER BY day LIMIT 1`)
}

// firstDay reads the one day a query selects ("" when it selects none).
func firstDay(ctx context.Context, q Q, query string, args ...any) (string, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	day := ""
	if rows.Next() {
		if err := rows.Scan(&day); err != nil {
			return "", err
		}
	}
	return day, rows.Err()
}

// TenantTotals are the totals the daily recount sets for a tenant.
type TenantTotals struct {
	TenantID                           string
	People, Spaces, Bytes, PinnedBytes int64
	// OrgPeople is the default tenant's row's count of the accounts in an
	// organisation (0 for every other tenant).
	OrgPeople int64
}

// pinnedBytesSQL is the disk a space keeps on the server when pinned: what the
// last measurement found of its clone, else what the quotas count of it.
const pinnedBytesSQL = `(COALESCE(size_bytes, usage_bytes, 0) - disk_bytes)`

// PinnedBytes is the disk the pinned spaces of a tenant take, leaving out the
// space named by except ("" for none): one indexed read.
func PinnedBytes(ctx context.Context, q Q, tenantID, except string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(`+pinnedBytesSQL+`), 0) FROM spaces WHERE pinned <> 0 AND tenant_id = ? AND id <> ?`,
		tenantID, except).Scan(&n)
	return n, err
}

// SpaceUsageBytes is what the space is counted with in the usage of its owner and tenant.
func SpaceUsageBytes(ctx context.Context, q Q, id string) (n int64, err error) {
	err = q.QueryRow(ctx, `SELECT usage_bytes FROM spaces WHERE id = ?`, id).Scan(&n)
	return n, err
}

// SpaceDiskBytes is what pinning a space would keep on the server's disk.
func SpaceDiskBytes(ctx context.Context, q Q, id string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT `+pinnedBytesSQL+` FROM spaces WHERE id = ?`, id).Scan(&n)
	return n, err
}

// ListTenantTotals reads the totals of every tenant: the people, spaces and
// bytes of the usage rows (a tenant with no row has none) and the disk of its
// pinned spaces. Two queries, whatever the number of tenants.
func ListTenantTotals(ctx context.Context, q Q) ([]TenantTotals, error) {
	rows, err := q.Query(ctx, `SELECT t.id, COALESCE(u.people, 0), COALESCE(u.spaces, 0), COALESCE(u.bytes, 0), COALESCE(u.org_people, 0)
		FROM tenants t LEFT JOIN usage u ON u.kind = 'tenant' AND u.id = t.id ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	var out []TenantTotals
	for rows.Next() {
		var t TenantTotals
		if err := rows.Scan(&t.TenantID, &t.People, &t.Spaces, &t.Bytes, &t.OrgPeople); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pin, err := q.Query(ctx, `SELECT tenant_id, COALESCE(SUM(`+pinnedBytesSQL+`), 0) FROM spaces WHERE pinned <> 0 GROUP BY tenant_id`)
	if err != nil {
		return nil, err
	}
	defer pin.Close()
	byTenant := map[string]int64{}
	for pin.Next() {
		var id string
		var n int64
		if err := pin.Scan(&id, &n); err != nil {
			return nil, err
		}
		byTenant[id] = n
	}
	if err := pin.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].PinnedBytes = byTenant[out[i].TenantID]
	}
	return out, nil
}

// SetTenantTotals sets the totals of one tenant's day in one transaction's worth
// of statements (the caller's Q).
func SetTenantTotals(ctx context.Context, q Q, day string, t TenantTotals) error {
	for _, kv := range []struct {
		key string
		v   int64
	}{{UsageKeyPeople, t.People}, {UsageKeySpaces, t.Spaces}, {UsageKeyBytes, t.Bytes}, {UsageKeyPinnedBytes, t.PinnedBytes}} {
		if err := SetUsageDaily(ctx, q, t.TenantID, day, kv.key, kv.v); err != nil {
			return err
		}
	}
	return nil
}

// UsageDailyValue is the value of a counter of a tenant's day (0 when none).
func UsageDailyValue(ctx context.Context, q Q, tenantID, day, key string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT value FROM tenant_usage_daily WHERE tenant_id = ? AND day = ? AND key = ?`, tenantID, day, key).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// UsageDailyOfTenants returns the rows of one day of the given tenants (an
// index range of the primary key for each), as tenant -> key -> value.
func UsageDailyOfTenants(ctx context.Context, q Q, day string, ids []string) (map[string]map[string]int64, error) {
	out := map[string]map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(ids)), ", ")
	args := []any{day}
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := q.Query(ctx, `SELECT tenant_id, key, value FROM tenant_usage_daily WHERE day = ? AND tenant_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t, k string
		var v int64
		if err := rows.Scan(&t, &k, &v); err != nil {
			return nil, err
		}
		if out[t] == nil {
			out[t] = map[string]int64{}
		}
		out[t][k] = v
	}
	return out, rows.Err()
}

// SetTenantTotalKeys sets some of the totals of a tenant's day: only the keys
// of vals.
func SetTenantTotalKeys(ctx context.Context, q Q, tenantID, day string, vals map[string]int64) error {
	for k, v := range vals {
		if err := SetUsageDaily(ctx, q, tenantID, day, k, v); err != nil {
			return err
		}
	}
	return nil
}

// Values are the totals of a tenant as key -> value.
func (t TenantTotals) Values() map[string]int64 {
	return map[string]int64{UsageKeyPeople: t.People, UsageKeySpaces: t.Spaces, UsageKeyBytes: t.Bytes, UsageKeyPinnedBytes: t.PinnedBytes}
}

// AddSiteUsageDaily adds delta to a counter of the whole server's day: one
// statement, as AddUsageDaily.
func AddSiteUsageDaily(ctx context.Context, q Q, day, key string, delta int64) error {
	_, err := q.Exec(ctx, `INSERT INTO site_usage_daily(day, key, value) VALUES (?, ?, ?)
		ON CONFLICT (day, key) DO UPDATE SET value = site_usage_daily.value + excluded.value`, day, key, delta)
	return err
}

// SetSiteUsageDaily sets a total of the server's day (the recount's), replacing
// an earlier one.
func SetSiteUsageDaily(ctx context.Context, q Q, day, key string, value int64) error {
	_, err := q.Exec(ctx, `INSERT INTO site_usage_daily(day, key, value) VALUES (?, ?, ?)
		ON CONFLICT (day, key) DO UPDATE SET value = excluded.value`, day, key, value)
	return err
}

// ListSiteUsageDaily returns the server's rows for the days from through to
// (both included): a range of the primary key, by day then key. TenantID of
// each row is empty.
func ListSiteUsageDaily(ctx context.Context, q Q, from, to string) ([]UsageDailyRow, error) {
	rows, err := q.Query(ctx, `SELECT day, key, value FROM site_usage_daily WHERE day >= ? AND day <= ? ORDER BY day, key`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageDailyRow
	for rows.Next() {
		var r UsageDailyRow
		if err := rows.Scan(&r.Day, &r.Key, &r.Value); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SiteValues are the site-wide totals of the tenants' (TenantTotals): the
// spaces and bytes summed, and the people as the accounts counted once each (the
// default tenant's row has the personal home's and, in OrgPeople, those in an
// organisation).
func SiteValues(ts []TenantTotals) map[string]int64 {
	var spaces, bytes, people int64
	for _, t := range ts {
		spaces += t.Spaces
		bytes += t.Bytes
		people += t.People + t.OrgPeople
	}
	return map[string]int64{UsageKeySpaces: spaces, UsageKeyBytes: bytes, UsageKeyPeople: people}
}
