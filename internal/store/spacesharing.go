package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// A space open to its organisation (spaces.org_role) and the open spaces a
// person has put in their own list (space_prefs.added_at). Core's docs/api.md,
// "Sharing".

// The values of spaces.org_role.
const (
	OrgRoleNone   = ""
	OrgRoleViewer = "viewer"
	OrgRoleEditor = "editor"
)

// OpenSpaceRow is a space whose organisation may do something in it by its own
// choice.
type OpenSpaceRow struct {
	ID, TenantID, Role string
}

// ListOpenSpaces are all the spaces with an organisation role: one query over
// the partial index spaces_open.
func ListOpenSpaces(ctx context.Context, q Q) ([]OpenSpaceRow, error) {
	rows, err := q.Query(ctx, `SELECT id, tenant_id, org_role FROM spaces WHERE org_role <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenSpaceRow
	for rows.Next() {
		var r OpenSpaceRow
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Role); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SpaceOrgRole is a space's organisation and its stored choice; ErrNotFound for
// a space that is not there.
func SpaceOrgRole(ctx context.Context, q Q, id string) (tenant, role string, err error) {
	err = q.QueryRow(ctx, `SELECT tenant_id, org_role FROM spaces WHERE id = ?`, id).Scan(&tenant, &role)
	return tenant, role, mapNoRows(err)
}

// SetSpaceOrgRole stores a space's choice. The caller has checked that the
// space may have one (not personal, not of the default tenant).
func SetSpaceOrgRole(ctx context.Context, q Q, id, role string) error {
	res, err := q.Exec(ctx, `UPDATE spaces SET org_role = ? WHERE id = ?`, role, id)
	return oneRow(res, err)
}

// OrgStanding is one organisation a person stands in and their role there.
type OrgStanding struct {
	TenantID, Role string
	// Suspended: the membership is, so the person stands there for nothing.
	Suspended bool
}

// UserOrgs are the organisations a person is a member of,
// without the default tenant, which is no organisation.
func UserOrgs(ctx context.Context, q Q, userID string) ([]OrgStanding, error) {
	rows, err := q.Query(ctx, `SELECT tenant_id, role, CASE WHEN state = ? THEN 0 ELSE 1 END FROM tenant_members WHERE user_id = ? AND tenant_id <> ?`,
		MemberActive, userID, DefaultTenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgStanding
	for rows.Next() {
		var s OrgStanding
		var off int64
		if err := rows.Scan(&s.TenantID, &s.Role, &off); err != nil {
			return nil, err
		}
		s.Suspended = off != 0
		out = append(out, s)
	}
	return out, rows.Err()
}

func stringColumn(ctx context.Context, q Q, query string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// UserAddedSpaces are the spaces a person put in their list.
func UserAddedSpaces(ctx context.Context, q Q, userID string) ([]string, error) {
	return stringColumn(ctx, q, `SELECT space_id FROM space_prefs WHERE user_id = ? AND added_at IS NOT NULL`, userID)
}

// SpaceAdders are the people who have the space in their list by adding it:
// asked before a change that takes it out, so that their lists are read again.
func SpaceAdders(ctx context.Context, q Q, spaceID string) ([]string, error) {
	return stringColumn(ctx, q, `SELECT user_id FROM space_prefs WHERE space_id = ? AND added_at IS NOT NULL`, spaceID)
}

// AddSpaceToList puts a space in a person's list, unless they have max added
// already (false). Adding one that is there changes nothing. Call it in a
// transaction: the person's row is the lock. ErrNotFound when the person or the
// space is gone.
func AddSpaceToList(ctx context.Context, q Q, userID, spaceID string, max int, now time.Time) (bool, error) {
	if err := lockRow(ctx, q, "users", userID); err != nil {
		return false, err
	}
	var at *int64
	err := q.QueryRow(ctx, `SELECT added_at FROM space_prefs WHERE user_id = ? AND space_id = ?`, userID, spaceID).Scan(&at)
	if err = mapNoRows(err); err != nil && !errors.Is(err, ErrNotFound) {
		return false, err
	}
	if at != nil {
		return true, nil
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_prefs WHERE user_id = ? AND added_at IS NOT NULL`, userID).Scan(&n); err != nil {
		return false, err
	}
	if n >= max {
		return false, nil
	}
	res, err := q.Exec(ctx, `INSERT INTO space_prefs(user_id, space_id, added_at)
		SELECT ?, s.id, ? FROM spaces s WHERE s.id = ?
		ON CONFLICT (user_id, space_id) DO UPDATE SET added_at = excluded.added_at`, userID, ms(now), spaceID)
	if err := oneRow(res, err); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveSpaceFromList takes a space out of a person's list, and their pin of it
// with it; a row that holds nothing else goes.
func RemoveSpaceFromList(ctx context.Context, q Q, userID, spaceID string) error {
	if _, err := q.Exec(ctx, `UPDATE space_prefs SET added_at = NULL, pinned_at = NULL WHERE user_id = ? AND space_id = ?`, userID, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM space_prefs WHERE user_id = ? AND space_id = ? AND pinned_at IS NULL AND visited_at IS NULL AND added_at IS NULL`, userID, spaceID)
	return err
}

// OrgSpaceRow is one shared space of an organisation in the list of those open
// to it.
type OrgSpaceRow struct {
	ID, Name, NameKey, Icon, Role string
}

// OrgSpacesFilter selects a page of an organisation's open spaces, by name.
type OrgSpacesFilter struct {
	Tenant string
	// Roles are the stored choices that give access now. "" among them (the
	// access is forced) is every shared space of the organisation.
	Roles []string
	Query string
	// AfterKey and AfterID continue after the last row of the page before
	// (AfterID "" for the first).
	AfterKey, AfterID string
	Limit             int
}

// ListOrgSpaces answers a filter: disabled and personal spaces are left out.
// With stored choices only it walks spaces_open, else spaces_name_t.
func ListOrgSpaces(ctx context.Context, q Q, f OrgSpacesFilter) ([]OrgSpaceRow, error) {
	all := false
	var roles []any
	for _, r := range f.Roles {
		if r == OrgRoleNone {
			all = true
		}
		roles = append(roles, r)
	}
	if len(roles) == 0 {
		return nil, nil
	}
	where := []string{`tenant_id = ?`, `disabled = 0`, `personal_of IS NULL`}
	args := []any{f.Tenant}
	if !all {
		where = append(where, `org_role <> ''`, `org_role IN (?`+strings.Repeat(", ?", len(roles)-1)+`)`)
		args = append(args, roles...)
	}
	if f.Query != "" {
		where = append(where, `name_key LIKE ? ESCAPE '\'`)
		args = append(args, "%"+likeEscape(FoldName(f.Query))+"%")
	}
	if f.AfterID != "" {
		where = append(where, `(name_key, id) > (?, ?)`)
		args = append(args, f.AfterKey, f.AfterID)
	}
	args = append(args, f.Limit)
	rows, err := q.Query(ctx, `SELECT id, name, name_key, icon, org_role FROM spaces WHERE `+strings.Join(where, " AND ")+
		` ORDER BY name_key, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgSpaceRow
	for rows.Next() {
		var r OrgSpaceRow
		if err := rows.Scan(&r.ID, &r.Name, &r.NameKey, &r.Icon, &r.Role); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
