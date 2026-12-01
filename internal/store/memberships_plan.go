package store

import "context"

// OtherActiveAdmins counts the tenant's active administrators who can sign in
// (enabled, not deleted) other than the person: what the plan of taking one
// out reads to say the last one stays. The change itself counts again under
// the tenant's lock (keepAnAdmin).
func OtherActiveAdmins(ctx context.Context, q Q, tenant, user string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.tenant_id = ? AND m.role = 'admin' AND m.state = 'active' AND m.user_id <> ?`, tenant, user).Scan(&n)
	return n, err
}
