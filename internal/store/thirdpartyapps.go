package store

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"

	"petalbook.app/server/internal/perm"
)

// What the lists of third-party apps, and the ending of them, ask of the database
// ("Third-party apps and tokens: who limits them, who disconnects them" in docs/api.md).
// Each reading is one statement or two, whatever the number of people.

// GrantStanding is one way the owner of a grant holds one of the spaces it
// names: the row of their own membership, or of one of their groups. There is
// one row with no role where they are no member.
type GrantStanding struct {
	GrantID, SpaceID string
	Name, TenantID   string
	// PersonalOf is whose personal space it is ("" for a shared one).
	PersonalOf string
	Disabled   bool
	// UserRole and State are the owner's membership of the space's tenant.
	UserRole, State string
	SiteAdmin       bool
	Role            string
	// Perms is what Role holds, before any ceiling (as UserAccess.Perms).
	Perms  perm.Set
	Custom bool
}

// IsMember reports whether the owner is an active member of the space's tenant
// and no administrator of the site.
func (g GrantStanding) IsMember() bool { return g.State == MemberActive && !g.SiteAdmin }

// Stands reports whether a role the owner holds in the space counts: they are in
// its tenant, the tenant is the one of everybody, or they administer the site.
func (g GrantStanding) Stands() bool {
	return g.State == MemberActive || g.TenantID == DefaultTenantID || g.SiteAdmin
}

// GrantStandings reads how the owners of these grants hold the spaces the grants name.
func GrantStandings(ctx context.Context, q Q, grantIDs []string) ([]GrantStanding, error) {
	if len(grantIDs) == 0 {
		return nil, nil
	}
	custom := customRolesKnown(q)
	keys := func(role string) (col, join string) {
		if !custom {
			return ", NULL", ""
		}
		return ", r.keys", ` LEFT JOIN roles r ON r.id = ` + role + ` AND r.scope = 'space' AND r.tenant_id = s.tenant_id`
	}
	marks, ids := inList(grantIDs)
	part := func(role, join string) string {
		col, roles := keys(role)
		return `SELECT g.id, gs.space_id, s.name, s.tenant_id, COALESCE(s.personal_of, ''), s.disabled, COALESCE(tm.role, ''), COALESCE(tm.state, ''),
				CASE WHEN ` + siteAdminSQL("u") + ` THEN 1 ELSE 0 END, COALESCE(` + role + `, '')` + col + `
			FROM oauth_grants g JOIN users u ON u.id = g.user_id
			JOIN oauth_grant_spaces gs ON gs.grant_id = g.id
			JOIN spaces s ON s.id = gs.space_id
			LEFT JOIN tenant_members tm ON tm.tenant_id = s.tenant_id AND tm.user_id = g.user_id` + join + roles + ` WHERE g.id IN ` + marks
	}
	rows, err := q.Query(ctx, part("dm.role", ` LEFT JOIN space_members dm ON dm.space_id = gs.space_id AND dm.user_id = g.user_id`)+
		` UNION ALL `+part("sg.role", ` JOIN space_groups sg ON sg.space_id = gs.space_id JOIN group_members gm ON gm.group_id = sg.group_id AND gm.user_id = g.user_id`),
		append(slices.Clone(ids), ids...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GrantStanding
	for rows.Next() {
		var a GrantStanding
		var disabled, site int64
		var keys sql.NullString
		if err := rows.Scan(&a.GrantID, &a.SpaceID, &a.Name, &a.TenantID, &a.PersonalOf, &disabled, &a.UserRole, &a.State, &site, &a.Role, &keys); err != nil {
			return nil, err
		}
		a.Disabled, a.SiteAdmin = disabled != 0, site != 0
		if a.Role != "" {
			a.Perms, a.Custom = spaceRolePerms(a.Role, keys)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteOAuthGrants ends grants and reports the ids of those that were there.
func DeleteOAuthGrants(ctx context.Context, q Q, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	marks, args := inList(ids)
	return strCol(ctx, q, `DELETE FROM oauth_grants WHERE id IN `+marks+` RETURNING id`, args...)
}

// GrantReduced is what ReduceOAuthGrant took away from a grant.
type GrantReduced struct {
	// Found is false for a grant that is not there.
	Found bool
	// Write: the grant could write and reads now. Spaces are those it names no more.
	Write  bool
	Spaces []string
	// Ended: no space was left, and the grant is gone.
	Ended bool
}

// ReduceOAuthGrant makes a grant smaller: read only when readOnly, and without
// the spaces of remove; a grant left with no space ends. It never adds
// anything, however two of them interleave. Call it in a transaction.
func ReduceOAuthGrant(ctx context.Context, q Q, id string, readOnly bool, remove []string) (out GrantReduced, err error) {
	if err := lockRow(ctx, q, "oauth_grants", id); err != nil {
		if err == ErrNotFound {
			return out, nil
		}
		return out, err
	}
	out.Found = true
	if readOnly {
		res, err := q.Exec(ctx, `UPDATE oauth_grants SET access = 'read' WHERE id = ? AND access = 'write'`, id)
		if err != nil {
			return out, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return out, err
		}
		out.Write = n > 0
	}
	if len(remove) > 0 {
		marks, args := inList(remove)
		if out.Spaces, err = strCol(ctx, q, `DELETE FROM oauth_grant_spaces WHERE grant_id = ? AND space_id IN `+marks+` RETURNING space_id`, append([]any{id}, args...)...); err != nil {
			return out, err
		}
		slices.Sort(out.Spaces)
	}
	var left int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM oauth_grant_spaces WHERE grant_id = ?`, id).Scan(&left); err != nil {
		return out, err
	}
	if left == 0 && len(out.Spaces) > 0 {
		out.Ended, err = DeleteOAuthGrant(ctx, q, id)
	}
	return out, err
}

// spaceGrantsCond is the condition on a grant (its columns unqualified) that it
// names the space, acts in the space's tenant and its owner still reaches the
// space: by their own membership or a group's, or, when the space is open to
// its organisation, by their membership of that.
func spaceGrantsCond(space, tenant string, open bool) (string, []any) {
	stands := `1 = 1`
	args := []any{space, tenant, space, space}
	if tenant != DefaultTenantID {
		stands = `(user_id IN (SELECT user_id FROM tenant_members WHERE tenant_id = ? AND state = 'active') OR user_id IN (SELECT id FROM users WHERE ` + siteAdminSQL("users") + `))`
		args = append(args, tenant)
	}
	reach := `((user_id IN (SELECT user_id FROM space_members WHERE space_id = ?) OR user_id IN (SELECT gm.user_id FROM space_groups sg JOIN group_members gm ON gm.group_id = sg.group_id WHERE sg.space_id = ?)) AND ` + stands + `)`
	if open && tenant != DefaultTenantID {
		reach = `(` + reach + ` OR user_id IN (SELECT user_id FROM tenant_members WHERE tenant_id = ? AND state = 'active'))`
		args = append(args, tenant)
	}
	return `id IN (SELECT grant_id FROM oauth_grant_spaces WHERE space_id = ?) AND tenant_id = ? AND ` + reach, args
}

// AppUse is one app of the list of connected apps.
type AppUse struct {
	App            string
	Names          []string
	People, Grants int
	LastUsed       int64 // ms
}

// AppsFilter selects the grants the list of apps counts, and the page of it.
type AppsFilter struct {
	Grants GrantFilter
	// Query narrows the apps to those whose host, or a name they gave themselves, has it.
	Query string
	// Sort is "people", "used" or "app". After and AfterValue continue a page.
	Sort       string
	After      *string
	AfterValue int64
	Limit      int
}

// apps is the table "a" of one row for each app of the grants f selects, and its arguments.
func (f AppsFilter) apps() (string, []any) {
	where, args := f.Grants.where()
	with := `WITH g AS (SELECT app, client_name, user_id, last_used FROM oauth_grants WHERE ` + where + `),
		a AS (SELECT app, COUNT(DISTINCT user_id) AS people, COUNT(*) AS grants, MAX(last_used) AS used FROM g GROUP BY app)`
	cond := `1 = 1`
	if f.Query != "" {
		pat := "%" + likeEscape(strings.ToLower(f.Query)) + "%"
		cond = `app IN (SELECT app FROM g WHERE app LIKE ? ESCAPE '\' OR lower(client_name) LIKE ? ESCAPE '\' OR client_name LIKE ? ESCAPE '\')`
		args = append(args, pat, pat, "%"+likeEscape(f.Query)+"%")
	}
	return with + `, m AS (SELECT * FROM a WHERE ` + cond + `)`, args
}

// ListApps returns one page of the connected apps, in one statement. Names are
// the three most used of the names the grants of an app carry.
func ListApps(ctx context.Context, q Q, f AppsFilter) ([]AppUse, error) {
	with, args := f.apps()
	order, after := `app`, `app > ?`
	switch f.Sort {
	case "people":
		order, after = `people DESC, app`, `(people < ? OR (people = ? AND app > ?))`
	case "used":
		order, after = `used DESC, app`, `(used < ? OR (used = ? AND app > ?))`
	}
	cond := `1 = 1`
	if f.After != nil {
		cond = after
		if f.Sort == "app" {
			args = append(args, *f.After)
		} else {
			args = append(args, f.AfterValue, f.AfterValue, *f.After)
		}
	}
	rows, err := q.Query(ctx, with+`, p AS (SELECT * FROM m WHERE `+cond+` ORDER BY `+order+` LIMIT `+strconv.Itoa(f.Limit)+`),
		n AS (SELECT app, client_name, ROW_NUMBER() OVER (PARTITION BY app ORDER BY COUNT(*) DESC, client_name) AS rn FROM g WHERE app IN (SELECT app FROM p) GROUP BY app, client_name)
		SELECT p.app, p.people, p.grants, p.used, n.client_name FROM p LEFT JOIN n ON n.app = p.app AND n.rn <= 3 ORDER BY `+
		strings.NewReplacer("people", "p.people", "used", "p.used", "app", "p.app").Replace(order)+`, n.rn`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppUse
	for rows.Next() {
		var cur AppUse
		var name sql.NullString
		if err := rows.Scan(&cur.App, &cur.People, &cur.Grants, &cur.LastUsed, &name); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].App != cur.App {
			out = append(out, cur)
		}
		if name.Valid {
			last := &out[len(out)-1]
			last.Names = append(last.Names, name.String)
		}
	}
	return out, rows.Err()
}

// CountApps is how many apps, people and grants the whole list has, in one statement.
func CountApps(ctx context.Context, q Q, f AppsFilter) (apps, people, grants int, err error) {
	with, args := f.apps()
	err = q.QueryRow(ctx, with+` SELECT (SELECT COUNT(*) FROM m), COUNT(DISTINCT user_id), COUNT(*) FROM g WHERE app IN (SELECT app FROM m)`, args...).Scan(&apps, &people, &grants)
	return
}

// CountGrants is how many grants f selects, and of how many people.
func CountGrants(ctx context.Context, q Q, f GrantFilter) (grants, people int, err error) {
	where, args := f.where()
	err = q.QueryRow(ctx, `SELECT COUNT(*), COUNT(DISTINCT user_id) FROM oauth_grants WHERE `+where, args...).Scan(&grants, &people)
	return
}
