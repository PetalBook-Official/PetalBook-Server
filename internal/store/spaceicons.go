package store

import "context"

// A space's icon as the state database keeps it (spaces.icon, spaces.icon_small;
// see the schema): enough for a list of spaces to show it without opening them,
// and for the image of an evicted or archived space to be served.

// SpaceIcons are the icons of the spaces that have one, by space id.
func SpaceIcons(ctx context.Context, q Q) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT id, icon FROM spaces WHERE icon <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, icon string
		if err := rows.Scan(&id, &icon); err != nil {
			return nil, err
		}
		out[id] = icon
	}
	return out, rows.Err()
}

// SetSpaceIcon records the icon of a space and the small copy of its image
// ("" when it is not one). It says whether the space is there.
func SetSpaceIcon(ctx context.Context, q Q, id, icon, small string) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE spaces SET icon = ?, icon_small = ? WHERE id = ?`, icon, small, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SpaceIconSmall is the icon of a space and the small copy of its image.
// ErrNotFound for a space that is not there.
func SpaceIconSmall(ctx context.Context, q Q, id string) (icon, small string, err error) {
	err = q.QueryRow(ctx, `SELECT icon, icon_small FROM spaces WHERE id = ?`, id).Scan(&icon, &small)
	return icon, small, mapNoRows(err)
}
