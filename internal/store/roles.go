package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
)

// Custom roles (docs/design/custom-roles.md). A role is a named
// list of permission keys (internal/authz) of one scope; a grant gives it to a
// person or a group, across the site, in a tenant, or in a space. The built-in
// roles are code and are not stored.
//
// Reading a person's grants costs a query, so the session cache asks for them
// only while some role exists: Store.CustomRoles is one atomic load, set when
// the store opens and when a role is inserted.

// The scopes of a role.
const (
	RoleScopeSite   = "site"
	RoleScopeTenant = "tenant"
	RoleScopeSpace  = "space"
)

// Who a grant is to.
const (
	GrantToUser  = "user"
	GrantToGroup = "group"
)

// ErrInvalidRole is a role or grant the rules refuse: a key that does not
// exist, is not of the role's scope or is held by the built-in roles only; a
// role of the site in a tenant or of a tenant in none; a tenant's role held
// in another tenant.
var ErrInvalidRole = errors.New("invalid role")

// The limits of custom roles (docs/design/custom-roles.md, 2.1 and 2.3).
const (
	// MaxRoleNameLen and MaxRoleDescriptionLen are in characters.
	MaxRoleNameLen        = 64
	MaxRoleDescriptionLen = 200
	// MaxRolesPerLevel is how many roles of one level (organisation or space) an organisation has.
	MaxRolesPerLevel = 50
	// MaxDirectRoles is how many roles a person holds directly in one organisation.
	MaxDirectRoles = 20
)

var (
	// ErrRoleExists: the name is taken in the organisation, whatever its case.
	ErrRoleExists = errors.New("store: a role of that name exists")
	// ErrRoleLimit: the organisation has the most roles of the level it may, or the person the most roles they may hold.
	ErrRoleLimit = errors.New("store: role limit")
	// ErrOutranked refuses an act that would give more than the caller holds in the organisation, or that changes
	// someone who holds more than the caller does (docs/design/custom-roles.md, 2.4).
	ErrOutranked = errors.New("store: outranked")
)

// reservedRoleNames are the names of the built-in roles of accounts and of spaces: a custom role is never called one.
var reservedRoleNames = []string{"admin", "member", "viewer", "owner", "editor"}

// CleanRoleName trims a role's name and checks it: 1 to 64 characters, none of them a control character, and not
// the name of a built-in role (whatever its case). ErrInvalidRole otherwise.
func CleanRoleName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n < 1 || n > MaxRoleNameLen {
		return "", fmt.Errorf("%w: a name is 1 to %d characters", ErrInvalidRole, MaxRoleNameLen)
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: a name holds no control character", ErrInvalidRole)
	}
	folded := FoldName(name)
	for _, r := range reservedRoleNames {
		if folded == r {
			return "", fmt.Errorf("%w: %s is the name of a built-in role", ErrInvalidRole, r)
		}
	}
	return name, nil
}

// CleanRoleDescription trims a role's description: at most 200 characters, none of them a control character
// other than a line break.
func CleanRoleDescription(d string) (string, error) {
	d = strings.TrimSpace(d)
	if utf8.RuneCountInString(d) > MaxRoleDescriptionLen {
		return "", fmt.Errorf("%w: a description is at most %d characters", ErrInvalidRole, MaxRoleDescriptionLen)
	}
	if strings.IndexFunc(d, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }) >= 0 {
		return "", fmt.Errorf("%w: a description holds no control character", ErrInvalidRole)
	}
	return d, nil
}

// roleKeys checks a role's keys for its scope: a site role holds site and
// tenant keys, a tenant role tenant keys, a space role space keys; none holds a
// key only the built-in roles hold.
func roleKeys(scope, tenantID string, names []string) ([]string, error) {
	var allowed authz.Set
	switch scope {
	case RoleScopeSite:
		if tenantID != "" {
			return nil, fmt.Errorf("%w: a role of the site belongs to no tenant", ErrInvalidRole)
		}
		allowed = authz.OfScope(authz.ScopeSite).Union(authz.OfScope(authz.ScopeTenant))
	case RoleScopeTenant:
		if tenantID == "" {
			return nil, fmt.Errorf("%w: a role of a tenant belongs to one", ErrInvalidRole)
		}
		allowed = authz.OfScope(authz.ScopeTenant)
	case RoleScopeSpace:
		allowed = authz.OfScope(authz.ScopeSpace)
	default:
		return nil, fmt.Errorf("%w: no scope %q", ErrInvalidRole, scope)
	}
	allowed = allowed.Intersect(authz.GrantableKeys())
	out := make([]string, 0, len(names))
	for _, n := range names {
		k, ok := authz.Lookup(n)
		if !ok {
			return nil, fmt.Errorf("%w: no key %q", ErrInvalidRole, n)
		}
		if !allowed.Has(k) {
			return nil, fmt.Errorf("%w: a %s role cannot hold %s", ErrInvalidRole, scope, k.Name())
		}
		out = append(out, k.Name())
	}
	if scope == RoleScopeSpace && !slices.Contains(out, authz.SpaceRead.Name()) {
		return nil, fmt.Errorf("%w: a space role holds %s", ErrInvalidRole, authz.SpaceRead.Name())
	}
	return out, nil
}

// JoinRoles are the account roles a person joining an organisation by the
// domain of their address may be given (auto, or when an administrator
// approves the request): the roles that exist and are not the administrator's.
// A role added to accounts later is added here, and the organisation's setting
// domains.joinRole offers it. DefaultJoinRole is what a joiner gets until the
// organisation chooses.
var JoinRoles = []string{"member", "viewer"}

// DefaultJoinRole is the role a person who joins by domain gets by default.
const DefaultJoinRole = "member"

// IsAdminRole reports whether an account role is the administrator's. The
// rules about an account itself (an invitation's role, a person signing in)
// ask this; what a caller may do is asked of their keys (internal/authz).
func IsAdminRole(role string) bool { return role == "admin" }

// MakesAdmin says what a request to make an account or an invitation would make
// of the person, from the role and the site-administrator flag it asks for: an
// administrator at all, and one of the site. It is about the account to be
// made, not about the caller.
func MakesAdmin(role string, siteAdmin *bool) (admin, ofSite bool) {
	ofSite = siteAdmin != nil && *siteAdmin
	return IsAdminRole(role) || ofSite, ofSite
}

// IsViewer reports whether the account's role is the viewer's: a fact about the
// account, for the rules about it as the one acted on (it owns no space of its
// organisation, and its credentials read only).
func (u User) IsViewer() bool { return u.Role == authz.RoleViewer }

// SpaceCeiling is the most of a space's permissions the account holds in the
// spaces of its organisation (authz.SpaceCeiling).
func (u User) SpaceCeiling() perm.Set { return authz.SpaceCeiling(u.Role) }

// IsAdmin reports whether the account is an administrator (of its tenant, or
// with SiteAdmin of the server): a fact about the account, for the rules about
// it as the one acted on (an administrator is never merged by address; one
// signs in with a password where others may not).
func (u User) IsAdmin() bool { return IsAdminRole(u.Role) }

// IsSiteAdmin reports whether the account is an administrator of the whole
// server: for the rules about it as the one acted on (only those who manage
// site administrators change one; the last one is kept).
func (u User) IsSiteAdmin() bool { return IsSiteAdminRole(u.Role, u.SiteAdmin) }

// IsSiteAdminRole reports whether an account of role with the flag siteAdmin
// is an administrator of the whole server: only an administrator can be one.
func IsSiteAdminRole(role string, siteAdmin bool) bool { return IsAdminRole(role) && siteAdmin }

// Role is a custom role.
type Role struct {
	ID string
	// TenantID is the tenant the role belongs to, "" for a role of the site.
	TenantID string
	Scope    string
	Name     string
	// Description is what the role is for (at most 200 characters).
	Description string
	// Keys are the names of its permission keys, as stored.
	Keys []string
	// Ceiling is the most of a space's permissions a holder has: "" for none
	// set, "read" or "write" (reserved: nothing sets it yet).
	Ceiling          string
	Created, Updated time.Time
}

// RoleGrant is a role held by a person or a group.
type RoleGrant struct {
	RoleID      string
	SubjectKind string // GrantToUser or GrantToGroup
	SubjectID   string
	// TenantID is where the role is held, "" across the site.
	TenantID string
	Created  time.Time
}

// HeldRole is one role a person holds, directly or through a group, as the
// session cache builds their permissions from it.
type HeldRole struct {
	Scope string
	Keys  []string
	// TenantID is where it is held: the grant's tenant, or else the role's.
	TenantID string
}

// CustomRoles reports whether any custom role may exist: one atomic load. It
// is false only while none does, so a person's grants are not looked for.
func (s *Store) CustomRoles() bool { return s.customRoles.Load() }

func (s *Store) loadCustomRoles(ctx context.Context) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM roles LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		s.customRoles.Store(false)
		return nil
	}
	if err != nil {
		return err
	}
	s.customRoles.Store(true)
	return nil
}

// customRolesRecheck is how long a process that knows of no role waits before it looks at the table again: a role
// written by another process on the same database is seen within it.
const customRolesRecheck = 30 * time.Second

// RefreshCustomRoles looks at the roles table again while no role is known, at most once in customRolesRecheck, so
// that a role made by another process is taken in. The session cache calls it when it loads a person. One atomic
// load once a role is known.
func (s *Store) RefreshCustomRoles(ctx context.Context, now time.Time) {
	if s.customRoles.Load() {
		return
	}
	last := s.customRolesRead.Load()
	if now.UnixMilli()-last < customRolesRecheck.Milliseconds() || !s.customRolesRead.CompareAndSwap(last, now.UnixMilli()) {
		return
	}
	if err := s.loadCustomRoles(ctx); err != nil {
		slog.Warn("could not look for custom roles", "error", err)
	}
}

// SetRoleGate says how the store asks whether a tenant has the feature custom roles
// (settings.FeatureCustomRoles): a person's subject is built without the roles of a tenant that has not, so that
// they give nothing there while it is off and are back when it is on. The gate reads the settings' cache; it is
// never called inside a transaction (the settings are never read in one), so the checks of a transaction see a
// person's roles whatever the feature says.
func (s *Store) SetRoleGate(f func(ctx context.Context, tenant string) bool) {
	if f == nil {
		s.roleGate.Store(nil)
		return
	}
	s.roleGate.Store(&f)
}

func (s *Store) rolesOn(ctx context.Context, tenant string) bool {
	if f := s.roleGate.Load(); f != nil && tenant != "" {
		return (*f)(ctx, tenant)
	}
	return true
}

func keysJSON(keys []string) (string, error) {
	if keys == nil {
		keys = []string{}
	}
	b, err := json.Marshal(keys)
	return string(b), err
}

// InsertRole adds a role. Its name is cleaned (CleanRoleName) and unique in its tenant without regard to case
// (ErrRoleExists); a tenant has at most MaxRolesPerLevel roles of a scope (ErrRoleLimit, counted under the
// tenant's lock in the same transaction as the insert). CustomRoles is true from before the row is written, so no
// reader of a grant ever misses it (in a transaction that rolls back, it stays true until the next start, which
// costs only the look for grants).
func (s *Store) InsertRole(ctx context.Context, q Q, r Role) error {
	name, err := CleanRoleName(r.Name)
	if err != nil {
		return err
	}
	desc, err := CleanRoleDescription(r.Description)
	if err != nil {
		return err
	}
	names, err := roleKeys(r.Scope, r.TenantID, r.Keys)
	if err != nil {
		return err
	}
	keys, err := keysJSON(names)
	if err != nil {
		return err
	}
	s.customRoles.Store(true)
	return atomically(ctx, q, func(q Q) error {
		if r.TenantID != "" {
			if err := lockTenantRow(ctx, q, r.TenantID); err != nil {
				return err
			}
			if r.Scope != RoleScopeSite {
				var n int
				if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM roles WHERE tenant_id = ? AND scope = ?`, r.TenantID, r.Scope).Scan(&n); err != nil {
					return err
				}
				if n >= MaxRolesPerLevel {
					return ErrRoleLimit
				}
			}
		}
		if taken, err := roleNameTaken(ctx, q, r.TenantID, name, ""); err != nil {
			return err
		} else if taken {
			return ErrRoleExists
		}
		_, err := q.Exec(ctx, `INSERT INTO roles(id, tenant_id, scope, name, name_key, description, keys, ceiling, created, updated) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.TenantID, r.Scope, name, FoldName(name), desc, keys, r.Ceiling, ms(r.Created), ms(r.Updated))
		return roleNameClash(err)
	})
}

// roleNameClash is ErrRoleExists for a violation of the name's unique index (roles.tenant_id, roles.name_key on
// SQLite; roles_tenant_id_name_key_key on PostgreSQL), which a name written at the same moment meets, and err as it
// is otherwise: a taken id is not a taken name, and is not reported as one.
func roleNameClash(err error) error {
	if on, ok := UniqueOn(err); ok && strings.Contains(on, "name_key") {
		return ErrRoleExists
	}
	return err
}

// roleNameTaken says whether a role of the tenant other than except has the name, whatever its case.
func roleNameTaken(ctx context.Context, q Q, tenant, name, except string) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM roles WHERE tenant_id = ? AND name_key = ? AND id <> ?`, tenant, FoldName(name), except).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// UpdateRole changes a role's name, description and keys, which are checked as InsertRole does.
func UpdateRole(ctx context.Context, q Q, id, name, description string, keys []string, now time.Time) error {
	var scope, tenant string
	if err := q.QueryRow(ctx, `SELECT scope, tenant_id FROM roles WHERE id = ?`, id).Scan(&scope, &tenant); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	name, err := CleanRoleName(name)
	if err != nil {
		return err
	}
	description, err = CleanRoleDescription(description)
	if err != nil {
		return err
	}
	names, err := roleKeys(scope, tenant, keys)
	if err != nil {
		return err
	}
	k, err := keysJSON(names)
	if err != nil {
		return err
	}
	if taken, err := roleNameTaken(ctx, q, tenant, name, id); err != nil {
		return err
	} else if taken {
		return ErrRoleExists
	}
	res, err := q.Exec(ctx, `UPDATE roles SET name = ?, name_key = ?, description = ?, keys = ?, updated = ? WHERE id = ?`, name, FoldName(name), description, k, ms(now), id)
	return oneRow(res, roleNameClash(err))
}

// DeleteRole deletes a role and its grants.
func DeleteRole(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM roles WHERE id = ?`, id)
	return oneRow(res, err)
}

const roleCols = `id, tenant_id, scope, name, description, keys, ceiling, created, updated`

func scanRole(sc interface{ Scan(...any) error }) (*Role, error) {
	var r Role
	var keys string
	var cr, up int64
	if err := sc.Scan(&r.ID, &r.TenantID, &r.Scope, &r.Name, &r.Description, &keys, &r.Ceiling, &cr, &up); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(keys), &r.Keys); err != nil {
		return nil, err
	}
	r.Created, r.Updated = fromMS(cr), fromMS(up)
	return &r, nil
}

// GetRole returns a role, or ErrNotFound.
func GetRole(ctx context.Context, q Q, id string) (*Role, error) {
	return scanRole(q.QueryRow(ctx, `SELECT `+roleCols+` FROM roles WHERE id = ?`, id))
}

// ListRoles lists the roles of a tenant ("" for the site's) by name.
func ListRoles(ctx context.Context, q Q, tenantID string) ([]Role, error) {
	return ListRolesOf(ctx, q, tenantID, "")
}

// ListRolesOf lists the roles of a tenant ("" for the site's) of one scope ("" for all), by folded name.
func ListRolesOf(ctx context.Context, q Q, tenantID, scope string) ([]Role, error) {
	query, args := `SELECT `+roleCols+` FROM roles WHERE tenant_id = ?`, []any{tenantID}
	if scope != "" {
		query, args = query+` AND scope = ?`, append(args, scope)
	}
	rows, err := q.Query(ctx, query+` ORDER BY name_key, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Role{}
	for rows.Next() {
		r, err := scanRole(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// SubjectRole is an organisation role a person or a group holds, for the page of that person or group.
type SubjectRole struct {
	Role
	// Direct says the subject holds it themselves (a grant to them); a person may also hold it through groups.
	Direct bool
	// ViaGroups are the groups of a person that hold it (never set for a group).
	ViaGroups []RoleGroup
}

// RoleGroup is a group named beside a role it gives.
type RoleGroup struct{ ID, Name string }

// RolesHeldBy lists the organisation roles (not the roles of spaces) of the tenant that a person or a group holds,
// by name, in two queries that read role_grants by its index on the subject: those given to the subject, and, for a
// person, those given to the groups of the tenant they are in. A subject that is not of the tenant holds none of its
// roles (a grant, and a place in a group, need a membership), so it is answered with an empty list.
func RolesHeldBy(ctx context.Context, q Q, tenant, kind, subject string) ([]SubjectRole, error) {
	const cols = `r.id, r.tenant_id, r.scope, r.name, r.description, r.keys, r.ceiling, r.created, r.updated`
	out := []SubjectRole{}
	at := map[string]int{}
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM role_grants g JOIN roles r ON r.id = g.role_id
		WHERE g.subject_kind = ? AND g.subject_id = ? AND r.tenant_id = ? AND r.scope = 'tenant' ORDER BY r.name_key, r.id`, kind, subject, tenant)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		r, err := scanRole(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		at[r.ID] = len(out)
		out = append(out, SubjectRole{Role: *r, Direct: true})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if kind != GrantToUser {
		return out, nil
	}
	rows, err = q.Query(ctx, `SELECT `+cols+`, gr.id, gr.name FROM (SELECT DISTINCT group_id FROM group_members WHERE user_id = ?) gm
		JOIN groups gr ON gr.id = gm.group_id AND gr.tenant_id = ?
		JOIN role_grants g ON g.subject_kind = 'group' AND g.subject_id = gm.group_id
		JOIN roles r ON r.id = g.role_id AND r.tenant_id = gr.tenant_id AND r.scope = 'tenant'
		ORDER BY gr.name_key, gr.id`, subject, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r Role
		var keys string
		var cr, up int64
		var g RoleGroup
		if err := rows.Scan(&r.ID, &r.TenantID, &r.Scope, &r.Name, &r.Description, &keys, &r.Ceiling, &cr, &up, &g.ID, &g.Name); err != nil {
			return nil, err
		}
		i, seen := at[r.ID]
		if !seen {
			if err := json.Unmarshal([]byte(keys), &r.Keys); err != nil {
				return nil, err
			}
			r.Created, r.Updated = fromMS(cr), fromMS(up)
			i = len(out)
			at[r.ID] = i
			out = append(out, SubjectRole{Role: r})
		}
		out[i].ViaGroups = append(out[i].ViaGroups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Roles held only through groups come after the direct ones' order by name: sort them together.
	slices.SortStableFunc(out, func(a, b SubjectRole) int {
		if c := strings.Compare(FoldName(a.Name), FoldName(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// RoleHolderCounts is, for each role of the tenant that is held outside a space, how many people and how many groups hold it
// directly: one grouped query.
func RoleHolderCounts(ctx context.Context, q Q, tenantID string) (people, groups map[string]int, err error) {
	rows, err := q.Query(ctx, `SELECT g.role_id, g.subject_kind, COUNT(*) FROM role_grants g JOIN roles r ON r.id = g.role_id
		WHERE r.tenant_id = ? GROUP BY g.role_id, g.subject_kind`, tenantID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	people, groups = map[string]int{}, map[string]int{}
	for rows.Next() {
		var id, kind string
		var n int
		if err := rows.Scan(&id, &kind, &n); err != nil {
			return nil, nil, err
		}
		if kind == GrantToGroup {
			groups[id] = n
		} else {
			people[id] = n
		}
	}
	return people, groups, rows.Err()
}

// RoleHolder is a person or a group that holds a role.
type RoleHolder struct {
	Kind, ID, Name string
	// Username is a person's; "" for a group.
	Username string
	Since    time.Time
}

// RoleHolders lists who holds a role directly outside a space: people (live accounts) and groups, by name, at
// most limit of each kind.
func RoleHolders(ctx context.Context, q Q, roleID string, limit int) (people, groups []RoleHolder, err error) {
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name, g.created FROM role_grants g JOIN users u ON u.id = g.subject_id AND u.deleted_at IS NULL
		WHERE g.role_id = ? AND g.subject_kind = 'user' ORDER BY u.name_key, u.id LIMIT ?`, roleID, limit)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		h := RoleHolder{Kind: GrantToUser}
		var cr int64
		if err := rows.Scan(&h.ID, &h.Username, &h.Name, &cr); err != nil {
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
	rows, err = q.Query(ctx, `SELECT gr.id, gr.name, g.created FROM role_grants g JOIN groups gr ON gr.id = g.subject_id
		WHERE g.role_id = ? AND g.subject_kind = 'group' ORDER BY gr.name_key, gr.id LIMIT ?`, roleID, limit)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h := RoleHolder{Kind: GrantToGroup}
		var cr int64
		if err := rows.Scan(&h.ID, &h.Name, &cr); err != nil {
			return nil, nil, err
		}
		h.Since = fromMS(cr)
		groups = append(groups, h)
	}
	return people, groups, rows.Err()
}

// RoleReach is the people whose keys a role gives: those who hold it directly and the members of the groups that
// hold it. It is who the session cache drops when the role changes.
func RoleReach(ctx context.Context, q Q, roleID string) ([]string, error) {
	return strCol(ctx, q, `SELECT subject_id FROM role_grants WHERE role_id = ? AND subject_kind = 'user'
		UNION
		SELECT gm.user_id FROM role_grants g JOIN group_members gm ON gm.group_id = g.subject_id WHERE g.role_id = ? AND g.subject_kind = 'group'`, roleID, roleID)
}

// InsertRoleGrant gives a role; the same grant twice is a unique violation. A
// tenant's role is held in that tenant only (ErrInvalidRole for another).
func InsertRoleGrant(ctx context.Context, q Q, g RoleGrant) error {
	var tenant, scope string
	if err := q.QueryRow(ctx, `SELECT tenant_id, scope FROM roles WHERE id = ?`, g.RoleID).Scan(&tenant, &scope); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if scope == RoleScopeSpace {
		return fmt.Errorf("%w: a space role is held through the members of a space", ErrInvalidRole)
	}
	if tenant != "" && g.TenantID != "" && g.TenantID != tenant {
		return fmt.Errorf("%w: a role of a tenant is held in that tenant only", ErrInvalidRole)
	}
	// A person holds a role in a tenant only while they are in it: the insert
	// selects from the membership, so a grant to a stranger writes nothing. The
	// default tenant has no memberships (everyone is in it).
	held := g.TenantID
	if held == "" {
		held = tenant
	}
	// On PostgreSQL the membership row is share-locked while the grant is
	// written, so a membership removed at the same time waits and then deletes
	// the grant too (RemoveMembership deletes after its own delete).
	lock := ""
	if isPostgres(q) {
		lock = ` FOR SHARE OF m`
	}
	if g.SubjectKind == GrantToUser && held != "" && held != DefaultTenantID {
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM role_grants g JOIN roles r ON r.id = g.role_id
			WHERE g.subject_kind = 'user' AND g.subject_id = ?
			AND CASE WHEN g.tenant_id <> '' THEN g.tenant_id ELSE r.tenant_id END = ?`, g.SubjectID, held).Scan(&n); err != nil {
			return err
		}
		if n >= MaxDirectRoles {
			return ErrRoleLimit
		}
		res, err := q.Exec(ctx, `INSERT INTO role_grants(role_id, subject_kind, subject_id, tenant_id, created)
			SELECT ?, ?, m.user_id, ?, ? FROM tenant_members m WHERE m.tenant_id = ? AND m.user_id = ?`+lock,
			g.RoleID, g.SubjectKind, g.TenantID, ms(g.Created), held, g.SubjectID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotMember
		}
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO role_grants(role_id, subject_kind, subject_id, tenant_id, created) VALUES (?, ?, ?, ?, ?)`,
		g.RoleID, g.SubjectKind, g.SubjectID, g.TenantID, ms(g.Created))
	return err
}

// DeleteRoleGrant takes a grant back.
func DeleteRoleGrant(ctx context.Context, q Q, g RoleGrant) error {
	res, err := q.Exec(ctx, `DELETE FROM role_grants WHERE role_id = ? AND subject_kind = ? AND subject_id = ? AND tenant_id = ?`,
		g.RoleID, g.SubjectKind, g.SubjectID, g.TenantID)
	return oneRow(res, err)
}

// HeldRoles is every role a person holds: given to them, or to a group they
// are in. Each half reads role_grants by its index on the subject. A grant of
// a tenant's role in another tenant (which InsertRoleGrant refuses) is not read.
func HeldRoles(ctx context.Context, q Q, userID string) ([]HeldRole, error) {
	const cols = `r.scope, r.keys, CASE WHEN g.tenant_id <> '' THEN g.tenant_id ELSE r.tenant_id END`
	const own = ` AND (g.tenant_id = '' OR r.tenant_id = '' OR g.tenant_id = r.tenant_id)`
	rows, err := q.Query(ctx, `SELECT `+cols+` FROM role_grants g JOIN roles r ON r.id = g.role_id
		WHERE g.subject_kind = 'user' AND g.subject_id = ?`+own+`
		UNION ALL
		SELECT `+cols+` FROM role_grants g JOIN roles r ON r.id = g.role_id
		WHERE g.subject_kind = 'group' AND g.subject_id IN (SELECT group_id FROM group_members WHERE user_id = ?)`+own, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HeldRole
	for rows.Next() {
		var h HeldRole
		var keys string
		if err := rows.Scan(&h.Scope, &keys, &h.TenantID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(keys), &h.Keys); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// GroupsHoldingSiteRoles is which of the groups ids hold a role of the site
// (a grant of a role whose scope is site): a person put in one holds site
// keys (3.6 d3: a tenant's sign-in provider never syncs anyone into one).
func GroupsHoldingSiteRoles(ctx context.Context, q Q, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for i := 0; i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for j, id := range chunk {
			args[j] = id
		}
		l, err := strCol(ctx, q, `SELECT DISTINCT g.subject_id FROM role_grants g JOIN roles r ON r.id = g.role_id
			WHERE g.subject_kind = 'group' AND r.scope = 'site' AND g.subject_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, id := range l {
			out[id] = true
		}
	}
	return out, nil
}

// SubjectOf is what an account holds outside spaces: its role in each
// organisation it is in (one indexed read of its memberships) and the custom
// roles given to it or to its groups. The grants are read only while some
// custom role exists (CustomRoles, one atomic load), so a server without any
// pays nothing. A tenant's roles are left out while the tenant does not have
// the feature custom roles (SetRoleGate). It is the one place a person's
// subject is built: the session cache's, the acting tenant's and the account
// functions' alike. It is not called inside a transaction (it asks the gate,
// which reads the settings).
func (s *Store) SubjectOf(ctx context.Context, u User) (authz.Subject, error) {
	return s.subjectOf(ctx, s.Q(), u, true)
}

// subjectOf is SubjectOf on q. gated says whether the feature custom roles of
// the tenants is asked: a caller inside a transaction passes false (the
// settings are never read there) and so sees every stored role.
func (s *Store) subjectOf(ctx context.Context, q Q, u User, gated bool) (authz.Subject, error) {
	ms, err := ListMemberships(ctx, q, u.ID)
	if err != nil {
		return authz.Subject{}, err
	}
	sub := authz.SubjectOf(u.IsSiteAdmin(), MembershipsOf(u, ms))
	if !s.CustomRoles() {
		return sub, nil
	}
	held, err := HeldRoles(ctx, q, u.ID)
	if err != nil {
		return authz.Subject{}, err
	}
	gs := make([]authz.Grant, 0, len(held))
	for _, h := range held {
		var sc authz.Scope
		switch h.Scope {
		case RoleScopeSite:
			sc = authz.ScopeSite
		case RoleScopeTenant:
			sc = authz.ScopeTenant
		default:
			continue
		}
		if gated && h.TenantID != "" && !s.rolesOn(ctx, h.TenantID) {
			continue // the feature is off there: the role stays stored and gives nothing
		}
		keys, unknown := authz.SetOf(h.Keys)
		if len(unknown) > 0 {
			slog.Warn("a custom role names keys that do not exist; they grant nothing", "keys", unknown)
		}
		gs = append(gs, authz.Grant{Scope: sc, Keys: keys, Tenant: h.TenantID})
	}
	return sub.WithGrants(gs), nil
}

// actingKey carries the tenant a request acts in (WithActingTenant).
type actingKey struct{}

// WithActingTenant marks ctx with the tenant the request acts in (3.7: the
// current organisation, or the one a token or grant is bound to). The API sets
// it once, after it has checked that the person is in the tenant; PrimaryTenant
// then answers it, so that a new space, a new OAuth grant, the GitHub
// installations and MCP all follow the request instead of computing a tenant of
// their own.
func WithActingTenant(ctx context.Context, tenant string) context.Context {
	if tenant == "" {
		return ctx
	}
	return context.WithValue(ctx, actingKey{}, tenant)
}

// PrimaryTenant is the tenant a person acts in. When the request carries one
// (WithActingTenant) it is that one, provided the person is an active member of
// it (or it is the personal home) and holds the keys in need there; otherwise
// ErrNotFound, as for a tenant that does not exist. Without one it is the
// answer of authz.Subject.ActingTenant for the subject the session uses
// (custom roles included), the personal home when there is none to act in.
// need, when given, are keys they must hold there (a new space needs
// authz.TenantSpacesCreate). It exists for the paths that have a person's id
// and no principal (a new space, an OAuth grant, the GitHub installations,
// MCP).
func (s *Store) PrimaryTenant(ctx context.Context, user string, need ...authz.Key) (string, error) {
	u, err := GetUser(ctx, s.Q(), AllTenants(), user)
	if errors.Is(err, ErrNotFound) {
		return DefaultTenantID, nil
	} else if err != nil {
		return "", err
	}
	sub, err := s.SubjectOf(ctx, *u)
	if err != nil {
		return "", err
	}
	if t, _ := ctx.Value(actingKey{}).(string); t != "" {
		if t == DefaultTenantID {
			return t, nil
		}
		if !sub.Active(t) {
			return "", ErrNotFound
		}
		for _, k := range need {
			if !sub.Can(k, t) {
				return "", ErrNotFound
			}
		}
		return t, nil
	}
	return sub.ActingTenant(DefaultTenantID, need...), nil
}
