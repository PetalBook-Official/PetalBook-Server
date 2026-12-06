package store

import "context"

// TenantHeldBytes is what the server holds for each of the tenants (the clones
// and the indexes of their spaces, from the usage rows: no disk is read). A
// tenant with no row holds nothing.
func TenantHeldBytes(ctx context.Context, q Q, ids []string) (map[string]int64, error) {
	out := make(map[string]int64, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), 500)
		args := make([]any, n)
		marks := ""
		for i, id := range ids[:n] {
			args[i] = id
			if i > 0 {
				marks += ","
			}
			marks += "?"
		}
		rows, err := q.Query(ctx, `SELECT id, held_bytes FROM usage WHERE kind = 'tenant' AND tenant_id = id AND id IN (`+marks+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var b int64
			if err := rows.Scan(&id, &b); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = b
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}
