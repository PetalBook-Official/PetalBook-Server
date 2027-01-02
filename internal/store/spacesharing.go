package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// A space open to its organisation, or to who opened its link (spaces.open_to and
// open_role), and the open spaces a person has put in their own list
// (space_prefs.added_at). Core's docs/api.md, "Sharing".

// What general access gives (open_role of spaces and page_sharing).
const (
	OpenRoleNone   = ""
	OpenRoleViewer = "viewer"
	OpenRoleEditor = "editor"
)

// SpaceOpen is the general access stored for a space: To is OpenToMembers,
// OpenToOrganization or OpenToSignedIn, Role what it gives ("" with members).
type SpaceOpen struct {
	To, Role string
}

// OpenSpaceRow is a space's stored general access with all that decides whether
// its link opens it.
type OpenSpaceRow struct {
	ID, TenantID string
	Open         SpaceOpen
	TakenDown    bool
	LinkID       string // "" for none
	PassRev      string // of the link's password
	Ends         int64  // ms; 0 for none
}

// openSpaces reads the rows of from, which has the spaces as s and their links as l.
func openSpaces(ctx context.Context, q Q, from string, args ...any) ([]OpenSpaceRow, error) {
	rows, err := q.Query(ctx, `SELECT s.id, s.tenant_id, s.open_to, s.open_role, EXISTS (SELECT 1 FROM publish_takedowns d WHERE d.space_id = s.id), COALESCE(l.id, ''), COALESCE(l.pass_rev, ''), COALESCE(l.ends, 0) `+from, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenSpaceRow
	for rows.Next() {
		var r OpenSpaceRow
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Open.To, &r.Open.Role, &r.TakenDown, &r.LinkID, &r.PassRev, &r.Ends); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListOpenSpaces are all the spaces open to more than their members: one query
// over the partial index spaces_open.
func ListOpenSpaces(ctx context.Context, q Q) ([]OpenSpaceRow, error) {
	return openSpaces(ctx, q, `FROM spaces s LEFT JOIN share_links l ON l.space_id = s.id AND l.page_id = '' WHERE s.open_to <> ''`)
}

// GetOpenSpace is a space's organisation and its stored choice; ErrNotFound for
// a space that is not there.
func GetOpenSpace(ctx context.Context, q Q, id string) (OpenSpaceRow, error) {
	l, err := openSpaces(ctx, q, `FROM spaces s LEFT JOIN share_links l ON l.space_id = s.id AND l.page_id = '' WHERE s.id = ?`, id)
	switch {
	case err != nil:
		return OpenSpaceRow{}, err
	case len(l) == 0:
		return OpenSpaceRow{}, ErrNotFound
	}
	return l[0], nil
}

// SetSpaceOpen stores a space's choice. The caller has checked that the space may
// have it (not personal, not open to an organisation in the default tenant).
func SetSpaceOpen(ctx context.Context, q Q, id string, o SpaceOpen) error {
	res, err := q.Exec(ctx, `UPDATE spaces SET open_to = ?, open_role = ? WHERE id = ?`, o.To, o.Role, id)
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

// SpaceOpening is a link by which a person opened a whole space, and the PassRev of
// its password then.
type SpaceOpening struct {
	SpaceID, LinkID, PassRev string
}

// UserOwnSpaces are the spaces a person put in their list, and those they opened
// by a link and are not blocked from (the link may be another one by now).
func UserOwnSpaces(ctx context.Context, q Q, userID string) (added []string, opened []SpaceOpening, err error) {
	rows, err := q.Query(ctx, `SELECT space_id, '', '' FROM space_prefs WHERE user_id = ? AND added_at IS NOT NULL
		UNION ALL SELECT space_id, link_id, pass_rev FROM page_openers WHERE user_id = ? AND page_id = '' AND blocked = 0`, userID, userID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var o SpaceOpening
		if err := rows.Scan(&o.SpaceID, &o.LinkID, &o.PassRev); err != nil {
			return nil, nil, err
		}
		if o.LinkID == "" {
			added = append(added, o.SpaceID)
		} else {
			opened = append(opened, o)
		}
	}
	return added, opened, rows.Err()
}

// NoteSpaceOpener records that the person opened the whole space by the link. It
// reports false, and changes nothing, for one who is blocked. Call it inside Tx.
func NoteSpaceOpener(ctx context.Context, q Q, spaceID, userID, linkID, passRev string, now time.Time) (bool, error) {
	if _, err := q.Exec(ctx, `INSERT INTO page_sharing(space_id, page_id, updated) VALUES (?, '', ?) ON CONFLICT (space_id, page_id) DO NOTHING`, spaceID, ms(now)); err != nil {
		return false, err
	}
	return NoteOpener(ctx, q, spaceID, "", userID, linkID, passRev, now)
}

// SpaceAdders are the people who have the space in their list by adding it, or
// opened it by its link: asked before a change that takes it out, so that what is
// kept of them is read again.
func SpaceAdders(ctx context.Context, q Q, spaceID string) ([]string, error) {
	return stringColumn(ctx, q, `SELECT user_id FROM space_prefs WHERE space_id = ? AND added_at IS NOT NULL
		UNION SELECT user_id FROM page_openers WHERE space_id = ? AND page_id = ''`, spaceID, spaceID)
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
	ID, Name, NameKey, Icon string
	Open                    SpaceOpen
}

// OrgSpacesFilter selects a page of an organisation's open spaces, by name.
type OrgSpacesFilter struct {
	Tenant string
	// Roles are what a space is open to the organisation for by its stored choice,
	// where that gives access now; one open by its link is not listed. "" among
	// them (the access is forced) is every shared space of the organisation.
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
		if r == OpenRoleNone {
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
		where = append(where, `open_to <> ''`, `open_to = 'organization'`, `open_role IN (?`+strings.Repeat(", ?", len(roles)-1)+`)`)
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
	rows, err := q.Query(ctx, `SELECT id, name, name_key, icon, open_to, open_role FROM spaces WHERE `+strings.Join(where, " AND ")+
		` ORDER BY name_key, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrgSpaceRow
	for rows.Next() {
		var r OrgSpaceRow
		if err := rows.Scan(&r.ID, &r.Name, &r.NameKey, &r.Icon, &r.Open.To, &r.Open.Role); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
