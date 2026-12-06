package store

import "context"

// The versions of the pictures (users.avatar_version, tenants.logo_version) are
// counts of changes that never go back: a new picture is the next number after
// the one before, whether that one was removed or not, so that an address with
// ?v= that a browser keeps for a year never shows an older picture. Positive
// means there is one; a removal makes the number negative.

// NextUserAvatar records a new picture of a person (the file is already in place)
// and returns its version. ErrNotFound for a person who is not there or is deleted.
func NextUserAvatar(ctx context.Context, q Q, id string) (int64, error) {
	var v int64
	err := q.QueryRow(ctx, `UPDATE users SET avatar_version = ABS(avatar_version) + 1 WHERE id = ? AND deleted_at IS NULL RETURNING avatar_version`, id).Scan(&v)
	return v, mapNoRows(err)
}

// ClearUserAvatar records that a person has no picture now, and says whether
// they had one.
func ClearUserAvatar(ctx context.Context, q Q, id string) (had bool, err error) {
	res, err := q.Exec(ctx, `UPDATE users SET avatar_version = -avatar_version WHERE id = ? AND avatar_version > 0 AND deleted_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// NextTenantLogo records a new logo of a tenant and returns its version.
func (s *Store) NextTenantLogo(ctx context.Context, id string) (int64, error) {
	var v int64
	err := s.Q().QueryRow(ctx, `UPDATE tenants SET logo_version = ABS(logo_version) + 1 WHERE id = ? RETURNING logo_version`, id).Scan(&v)
	if err = mapNoRows(err); err != nil {
		return 0, err
	}
	return v, s.loadTenantState(ctx)
}

// ClearTenantLogo records that a tenant has no logo now, and says whether it had one.
func (s *Store) ClearTenantLogo(ctx context.Context, id string) (had bool, err error) {
	res, err := s.Q().Exec(ctx, `UPDATE tenants SET logo_version = -logo_version WHERE id = ? AND logo_version > 0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	return true, s.loadTenantState(ctx)
}
