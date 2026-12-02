package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
)

// Space roles (docs/design/custom-roles.md, 3): roles with scope 'space'. A member of a space, or a group that is
// one, holds either a built-in role's name or the id of a space role of the space's organisation, in
// space_members.role and space_groups.role. This file reads them into permissions; the access cache
// (internal/spaces) and every list that names an effective role go through it, and nothing else turns a stored
// role into permissions.

// RolesOn says whether the organisation has the feature custom roles. It reads the settings' cache, so it is not
// called inside a transaction.
func (s *Store) RolesOn(ctx context.Context, tenant string) bool { return s.rolesOn(ctx, tenant) }

// rolesGate says whether the custom roles of a tenant count where q reads: the feature custom roles of the tenant,
// asked of the settings' cache. Inside a transaction the settings are never read, so every stored role counts.
func rolesGate(ctx context.Context, q Q, tenant string) bool {
	b, ok := q.(bound)
	if !ok {
		return true
	}
	if _, inTx := b.r.(*sql.Tx); inTx {
		return true
	}
	return b.s.rolesOn(ctx, tenant)
}

// spaceRolePerms is what a stored space role holds: a built-in role's set, or, for the id of a space role the join
// found (keys is valid), the set of its keys. Anything else holds nothing.
func spaceRolePerms(role string, keys sql.NullString) (ps perm.Set, custom bool) {
	if s, ok := perm.ForRole(role); ok {
		return s, false
	}
	if !keys.Valid {
		return 0, false
	}
	return permsOfKeys(keys.String), true
}

// permsOfKeys reads a stored list of key names as the space permissions it names.
func permsOfKeys(raw string) perm.Set {
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return 0
	}
	return authz.SpacePerms(names)
}

// SpaceRole is a space role of an organisation: what a member may be given in any of its spaces.
type SpaceRole struct {
	ID, Name, Description string
	Perms                 perm.Set
}

// ListSpaceRoles lists the space roles of an organisation by name.
func ListSpaceRoles(ctx context.Context, q Q, tenant string) ([]SpaceRole, error) {
	rs, err := ListRolesOf(ctx, q, tenant, RoleScopeSpace)
	if err != nil {
		return nil, err
	}
	out := make([]SpaceRole, len(rs))
	for i, r := range rs {
		out[i] = SpaceRole{ID: r.ID, Name: r.Name, Description: r.Description, Perms: authz.SpacePerms(r.Keys)}
	}
	return out, nil
}

// SpaceRoleDef is what the lists that name a stored space role need of it: its name and what it holds.
type SpaceRoleDef struct {
	Name  string
	Perms perm.Set
}

// SpaceRoleSets is what each space role of an organisation holds, by id: for the lists that name a person's
// effective role and a stored role. Nil, with no query, while no custom role exists.
func SpaceRoleSets(ctx context.Context, q Q, tenant string) (map[string]SpaceRoleDef, error) {
	if !customRolesKnown(q) || tenant == "" || tenant == DefaultTenantID {
		return nil, nil
	}
	rows, err := ListSpaceRoles(ctx, q, tenant)
	if err != nil {
		return nil, err
	}
	out := make(map[string]SpaceRoleDef, len(rows))
	for _, r := range rows {
		out[r.ID] = SpaceRoleDef{r.Name, r.Perms}
	}
	return out, nil
}

// SpaceRolePerms checks that role may be given in the space and says what it holds: a built-in role's name, or the
// id of a space role of the space's own organisation. A personal space, which is nobody's organisation, takes
// the built-in roles only. ErrInvalidRole for anything else. On PostgreSQL the role's row is share-locked, so a
// role being deleted (which locks it first) is never given at the same moment: the writer then finds it gone.
func SpaceRolePerms(ctx context.Context, q Q, spaceID, role string) (perm.Set, error) {
	if ps, ok := perm.ForRole(role); ok {
		return ps, nil
	}
	lock := ""
	if isPostgres(q) {
		lock = ` FOR SHARE OF r`
	}
	var keys string
	err := q.QueryRow(ctx, `SELECT r.keys FROM roles r JOIN spaces s ON s.tenant_id = r.tenant_id
		WHERE r.id = ? AND r.scope = 'space' AND s.id = ? AND s.personal_of IS NULL AND s.tenant_id <> ?`+lock, role, spaceID, DefaultTenantID).Scan(&keys)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: no such role in this space", ErrInvalidRole)
	}
	if err != nil {
		return 0, err
	}
	return permsOfKeys(keys), nil
}

// ceilingOf is the most of a space's permissions the person of the row holds in it (a viewer reads; their own
// personal space is theirs and is not capped).
func (a UserAccess) ceilingFor(userID string) perm.Set {
	if a.PersonalOf == userID {
		return perm.All
	}
	return authz.SpaceCeiling(a.UserRole)
}

// SpacePermsOf is what a person may do in a space, from the database: the union of their own role and their groups'
// roles under the ceiling of their account, nothing when they do not stand in the space's organisation. It is the
// cache's rule read for one space, for the checks that run inside a change's transaction; it reads every stored
// role whatever the feature custom roles says (the settings are never read in a transaction).
func SpacePermsOf(ctx context.Context, q Q, spaceID, userID string) (perm.Set, error) {
	rows, err := userAccess(ctx, q, userID, spaceID)
	if err != nil {
		return 0, err
	}
	var out perm.Set
	for _, a := range rows {
		if !a.Member && a.PersonalOf != userID {
			continue
		}
		out |= a.Perms & a.ceilingFor(userID)
	}
	return out, nil
}

// CoverSpaceRoles refuses (ErrOutranked) a person who does not hold, in the space, every permission of the roles:
// they would give them to someone, or take them away (docs/design/custom-roles.md, 3.4). A role that is not one
// (a stored id that matches no role) holds nothing and is covered. Call it inside the transaction of the change.
func CoverSpaceRoles(ctx context.Context, q Q, spaceID, userID string, roles ...string) error {
	var want perm.Set
	for _, r := range roles {
		if r == "" {
			continue
		}
		ps, err := SpaceRolePerms(ctx, q, spaceID, r)
		if errors.Is(err, ErrInvalidRole) {
			continue
		}
		if err != nil {
			return err
		}
		want |= ps
	}
	if want == 0 {
		return nil
	}
	have, err := SpacePermsOf(ctx, q, spaceID, userID)
	if err != nil {
		return err
	}
	if want&^have != 0 {
		return ErrOutranked
	}
	return nil
}

// customRoleOnly is the predicate of the partial indexes on space_members.role and space_groups.role: the reads of
// who holds a role say it too, so they use them (a server with no custom role has no rows in them).
const customRoleOnly = `role NOT IN ('owner', 'editor', 'viewer')`

// SpaceRoleUse is how a space role is held: by how many members of spaces and how many groups, in how many spaces.
type SpaceRoleUse struct {
	Members, Groups, Spaces int
}

// Held says whether anything holds the role.
func (u SpaceRoleUse) Held() bool { return u.Members+u.Groups > 0 }

// SpaceRoleUseOf counts what holds a space role.
func SpaceRoleUseOf(ctx context.Context, q Q, roleID string) (SpaceRoleUse, error) {
	var u SpaceRoleUse
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members WHERE role = ? AND `+customRoleOnly, roleID).Scan(&u.Members); err != nil {
		return u, err
	}
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_groups WHERE role = ? AND `+customRoleOnly, roleID).Scan(&u.Groups); err != nil {
		return u, err
	}
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT space_id FROM space_members WHERE role = ? AND `+customRoleOnly+` UNION SELECT space_id FROM space_groups WHERE role = ? AND `+customRoleOnly+`) x`, roleID, roleID).Scan(&u.Spaces)
	return u, err
}

// SpaceRoleReach is the people a space role gives permissions to: its direct holders and the members of the groups
// that hold it. It is who the access cache drops when the role changes.
func SpaceRoleReach(ctx context.Context, q Q, roleID string) ([]string, error) {
	return strCol(ctx, q, `SELECT user_id FROM space_members WHERE role = ? AND `+customRoleOnly+`
		UNION
		SELECT gm.user_id FROM space_groups sg JOIN group_members gm ON gm.group_id = sg.group_id WHERE sg.role = ? AND sg.`+customRoleOnly, roleID, roleID)
}

// ReplaceSpaceRole rewrites every holder of a space role to the built-in role `to`, for the role's deletion.
func ReplaceSpaceRole(ctx context.Context, q Q, roleID, to string) error {
	if _, err := q.Exec(ctx, `UPDATE space_members SET role = ? WHERE role = ? AND `+customRoleOnly, to, roleID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `UPDATE space_groups SET role = ? WHERE role = ? AND `+customRoleOnly, to, roleID)
	return err
}

// DropDanglingSpaceRoles rewrites to viewer every role held in a space that is neither a built-in role nor a space
// role of the space's organisation: a space put back from the recycle bin after the role it recorded was deleted.
// (Nothing moves a space to another organisation, so no other way leaves one.) It runs in the transaction that
// restores the rows.
func DropDanglingSpaceRoles(ctx context.Context, q Q, spaceID string) error {
	for _, t := range []string{"space_members", "space_groups"} {
		if _, err := q.Exec(ctx, `UPDATE `+t+` SET role = 'viewer' WHERE space_id = ? AND role NOT IN ('owner', 'editor', 'viewer')
			AND role NOT IN (SELECT r.id FROM roles r JOIN spaces s ON s.tenant_id = r.tenant_id
				WHERE s.id = ? AND r.scope = 'space' AND s.personal_of IS NULL AND s.tenant_id <> '`+DefaultTenantID+`')`, spaceID, spaceID); err != nil {
			return err
		}
	}
	return nil
}

// SpaceRoleUses is how each space role of the organisation is held, by id (the roles that nothing holds are in it
// with zeros): one statement, a look up in the partial indexes for each role (at most 50).
func SpaceRoleUses(ctx context.Context, q Q, tenant string) (map[string]SpaceRoleUse, error) {
	rows, err := q.Query(ctx, `SELECT r.id,
			(SELECT COUNT(*) FROM space_members m WHERE m.role = r.id AND m.`+customRoleOnly+`),
			(SELECT COUNT(*) FROM space_groups g WHERE g.role = r.id AND g.`+customRoleOnly+`),
			(SELECT COUNT(*) FROM (SELECT m.space_id FROM space_members m WHERE m.role = r.id AND m.`+customRoleOnly+`
				UNION SELECT g.space_id FROM space_groups g WHERE g.role = r.id AND g.`+customRoleOnly+`) x)
		FROM roles r WHERE r.tenant_id = ? AND r.scope = 'space'`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SpaceRoleUse{}
	for rows.Next() {
		var id string
		var u SpaceRoleUse
		if err := rows.Scan(&id, &u.Members, &u.Groups, &u.Spaces); err != nil {
			return nil, err
		}
		out[id] = u
	}
	return out, rows.Err()
}

// SpaceRoleHolder is a person or a group that holds a space role in one space.
type SpaceRoleHolder struct {
	Kind, ID, Name, Username string
	SpaceID, SpaceName       string
	Since                    time.Time
}

// SpaceRoleHolders lists who holds a space role, in which space: people (live accounts) and groups, by space and
// name, at most limit of each kind.
func SpaceRoleHolders(ctx context.Context, q Q, roleID string, limit int) (people, groups []SpaceRoleHolder, err error) {
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name, s.id, s.name, m.created FROM space_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL
		JOIN spaces s ON s.id = m.space_id WHERE m.role = ? AND m.`+customRoleOnly+` ORDER BY s.name_key, s.id, u.name_key, u.id LIMIT ?`, roleID, limit)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		h := SpaceRoleHolder{Kind: GrantToUser}
		var cr int64
		if err := rows.Scan(&h.ID, &h.Username, &h.Name, &h.SpaceID, &h.SpaceName, &cr); err != nil {
			rows.Close()
			return nil, nil, err
		}
		h.Since = fromMS(cr)
		people = append(people, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = q.Query(ctx, `SELECT gr.id, gr.name, s.id, s.name, g.created FROM space_groups g JOIN groups gr ON gr.id = g.group_id
		JOIN spaces s ON s.id = g.space_id WHERE g.role = ? AND g.`+customRoleOnly+` ORDER BY s.name_key, s.id, gr.name_key, gr.id LIMIT ?`, roleID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h := SpaceRoleHolder{Kind: GrantToGroup}
		var cr int64
		if err := rows.Scan(&h.ID, &h.Name, &h.SpaceID, &h.SpaceName, &cr); err != nil {
			return nil, nil, err
		}
		h.Since = fromMS(cr)
		groups = append(groups, h)
	}
	return people, groups, rows.Err()
}
