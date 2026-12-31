package store

// The candidates of the storage pressure controller (3.5): the spaces that
// have not been opened for a while, from which a step reclaims. One query for a
// step, cut by one index.

import (
	"context"
	"time"
)

// IdleQuery says which spaces the controller may look at to reclaim from.
type IdleQuery struct {
	// Archive asks for the spaces that may be archived (an evicted space, which
	// a tenant does not keep: the controller evicts before it archives); without
	// it, for the spaces that may be evicted (a clone is on the server).
	Archive bool
	// Before: last used before this, for every tenant. TenantBefore are the
	// tenants whose own days are fewer, with their later cutoff: their spaces
	// count from there. Both are only a first cut: the caller looks at each
	// space's tenant again.
	Before       time.Time
	TenantBefore map[string]time.Time
	// ProtectBefore: neither used nor restored since this (protectHours).
	ProtectBefore time.Time
	// TenantID, when set, lists the spaces of that tenant only (a tenant
	// administrator's own next candidates).
	TenantID string
	// After is the last space of an earlier batch: the ones that follow it.
	After *Idle
	Limit int
}

// Idle is a space the controller may reclaim from, with what its score needs.
type Idle struct {
	ID, Name, TenantID string
	LastUsed           time.Time
	Cache              string
	CloneBytes         int64 // the clone's stored size (0 once it left), without attachments on the disk
	IndexBytes         int64
	RestoreBytes       int64 // what a restore fetches
	Favourites         int64 // favourites in the space
	MembersActive      time.Time
}

// maxTenantCuts is the most tenants with a day count of their own a query names.
const maxTenantCuts = 100

// IdleSpaces lists the spaces that follow a remote whose remote is ok, that are
// not pinned and not exempt, that nothing has used or restored since
// ProtectBefore and that were last used before the cutoff of their tenant, the
// least recently used first. The batch is cut by one index in the order of use
// (spaces_idle), and only the spaces it holds are looked at for their favourites
// and their members, so the cost is that of the batch, not of the server. The
// checks that need a clone come after it, for one space at a time. A space that
// was never used has last_used 0 and goes first.
func IdleSpaces(ctx context.Context, q Q, f IdleQuery) ([]Idle, error) {
	state := `i.cache_state NOT IN ('evicted', 'evicting', 'archived', 'archiving')`
	if f.Archive {
		state = `i.cache_state = 'evicted' AND i.kept = 0`
	}
	cut := `i.last_used < ?`
	var args []any
	only := ""
	if f.TenantID != "" {
		only = ` AND i.tenant_id = ?`
		args = append(args, f.TenantID)
	}
	args = append(args, ms(f.ProtectBefore), ms(f.ProtectBefore), ms(f.Before))
	n := 0
	for tenant, at := range f.TenantBefore {
		if !at.After(f.Before) {
			continue
		}
		if n++; n > maxTenantCuts {
			break
		}
		cut += ` OR (i.tenant_id = ? AND i.last_used < ?)`
		args = append(args, tenant, ms(at))
	}
	after := ""
	if f.After != nil {
		used := int64(0) // never used
		if !f.After.LastUsed.IsZero() {
			used = ms(f.After.LastUsed)
		}
		after = ` AND (i.last_used, i.id) > (?, ?)`
		args = append(args, used, f.After.ID)
	}
	args = append(args, f.Limit)
	rows, err := q.Query(ctx, `SELECT s.id, s.name, s.tenant_id, s.last_used, s.cache_state, CASE WHEN s.size_bytes IS NULL THEN 0 ELSE s.size_bytes - s.disk_bytes END, s.index_bytes, s.restore_bytes,
		(SELECT COUNT(*) FROM favorites fv WHERE fv.space_id = s.id),
		COALESCE((SELECT MAX(COALESCE(u.last_active, 0)) FROM space_members m JOIN users u ON u.id = m.user_id WHERE m.space_id = s.id AND u.deleted_at IS NULL), 0)
		FROM spaces s WHERE s.id IN (
			SELECT i.id FROM spaces i
			WHERE i.remote_via <> '' AND i.remote_state = 'ok' AND i.pinned = 0 AND i.exempt = 0
			AND `+state+only+`
			AND i.last_used < ? AND i.restored_at < ? AND (`+cut+`)`+after+`
			ORDER BY i.last_used, i.id LIMIT ?)
		ORDER BY s.last_used, s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Idle
	for rows.Next() {
		var c Idle
		var used, active int64
		if err := rows.Scan(&c.ID, &c.Name, &c.TenantID, &used, &c.Cache, &c.CloneBytes, &c.IndexBytes, &c.RestoreBytes, &c.Favourites, &active); err != nil {
			return nil, err
		}
		if used > 0 {
			c.LastUsed = fromMS(used)
		}
		if active > 0 {
			c.MembersActive = fromMS(active)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
