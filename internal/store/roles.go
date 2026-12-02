package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
)

// Custom roles (3.6, reserved: no endpoint makes them yet). A role is a named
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

// CappedRole is the space role (owner, editor or viewer) a person of the
// account role userRole holds in a space of their organisation, given the role
// they were given: the given role's permissions under the account's ceiling,
// named as the built-in space role that holds exactly them ("" for none).
func CappedRole(userRole, role string) string {
	ps, ok := perm.ForRole(role)
	if !ok {
		return role
	}
	return perm.RoleFor(ps & authz.SpaceCeiling(userRole))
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
	// TenantID is where the role is held, "" across the site; SpaceID, when
	// set, a space (the space level's, reserved).
	TenantID, SpaceID string
	Created           time.Time
}

// HeldRole is one role a person holds, directly or through a group, as the
// session cache builds their permissions from it.
type HeldRole struct {
	Scope string
	Keys  []string
	// TenantID is where it is held: the grant's tenant, or else the role's.
	TenantID string
	SpaceID  string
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

func keysJSON(keys []string) (string, error) {
	if keys == nil {
		keys = []string{}
	}
	b, err := json.Marshal(keys)
	return string(b), err
}

// InsertRole adds a role; a name taken in its tenant is a unique violation.
// CustomRoles is true from before the row is written, so no reader of a
// grant ever misses it (in a transaction that rolls back, it stays true
// until the next start, which costs only the look for grants).
func (s *Store) InsertRole(ctx context.Context, q Q, r Role) error {
	names, err := roleKeys(r.Scope, r.TenantID, r.Keys)
	if err != nil {
		return err
	}
	keys, err := keysJSON(names)
	if err != nil {
		return err
	}
	s.customRoles.Store(true)
	_, err = q.Exec(ctx, `INSERT INTO roles(id, tenant_id, scope, name, keys, ceiling, created, updated) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.TenantID, r.Scope, r.Name, keys, r.Ceiling, ms(r.Created), ms(r.Updated))
	return err
}

// UpdateRole changes a role's name and keys, which are checked as InsertRole does.
func UpdateRole(ctx context.Context, q Q, id, name string, keys []string, now time.Time) error {
	var scope, tenant string
	if err := q.QueryRow(ctx, `SELECT scope, tenant_id FROM roles WHERE id = ?`, id).Scan(&scope, &tenant); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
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
	res, err := q.Exec(ctx, `UPDATE roles SET name = ?, keys = ?, updated = ? WHERE id = ?`, name, k, ms(now), id)
	return oneRow(res, err)
}

// DeleteRole deletes a role and its grants.
func DeleteRole(ctx context.Context, q Q, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM roles WHERE id = ?`, id)
	return oneRow(res, err)
}

const roleCols = `id, tenant_id, scope, name, keys, ceiling, created, updated`

func scanRole(sc interface{ Scan(...any) error }) (*Role, error) {
	var r Role
	var keys string
	var cr, up int64
	if err := sc.Scan(&r.ID, &r.TenantID, &r.Scope, &r.Name, &keys, &r.Ceiling, &cr, &up); err != nil {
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
	rows, err := q.Query(ctx, `SELECT `+roleCols+` FROM roles WHERE tenant_id = ? ORDER BY name, id`, tenantID)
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

// InsertRoleGrant gives a role; the same grant twice is a unique violation. A
// tenant's role is held in that tenant only (ErrInvalidRole for another).
func InsertRoleGrant(ctx context.Context, q Q, g RoleGrant) error {
	var tenant string
	if err := q.QueryRow(ctx, `SELECT tenant_id FROM roles WHERE id = ?`, g.RoleID).Scan(&tenant); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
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
	if held == "" && g.SpaceID != "" {
		// A grant in a space is held in the space's tenant.
		if err := q.QueryRow(ctx, `SELECT tenant_id FROM spaces WHERE id = ?`, g.SpaceID).Scan(&held); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	// On PostgreSQL the membership row is share-locked while the grant is
	// written, so a membership removed at the same time waits and then deletes
	// the grant too (RemoveMembership deletes after its own delete).
	lock := ""
	if isPostgres(q) {
		lock = ` FOR SHARE OF m`
	}
	if g.SubjectKind == GrantToUser && held != "" && held != DefaultTenantID {
		res, err := q.Exec(ctx, `INSERT INTO role_grants(role_id, subject_kind, subject_id, tenant_id, space_id, created)
			SELECT ?, ?, m.user_id, ?, ?, ? FROM tenant_members m WHERE m.tenant_id = ? AND m.user_id = ?`+lock,
			g.RoleID, g.SubjectKind, g.TenantID, g.SpaceID, ms(g.Created), held, g.SubjectID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotMember
		}
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO role_grants(role_id, subject_kind, subject_id, tenant_id, space_id, created) VALUES (?, ?, ?, ?, ?, ?)`,
		g.RoleID, g.SubjectKind, g.SubjectID, g.TenantID, g.SpaceID, ms(g.Created))
	return err
}

// DeleteRoleGrant takes a grant back.
func DeleteRoleGrant(ctx context.Context, q Q, g RoleGrant) error {
	res, err := q.Exec(ctx, `DELETE FROM role_grants WHERE role_id = ? AND subject_kind = ? AND subject_id = ? AND tenant_id = ? AND space_id = ?`,
		g.RoleID, g.SubjectKind, g.SubjectID, g.TenantID, g.SpaceID)
	return oneRow(res, err)
}

// HeldRoles is every role a person holds: given to them, or to a group they
// are in. Each half reads role_grants by its index on the subject. A grant of
// a tenant's role in another tenant (which InsertRoleGrant refuses) is not read.
func HeldRoles(ctx context.Context, q Q, userID string) ([]HeldRole, error) {
	const cols = `r.scope, r.keys, CASE WHEN g.tenant_id <> '' THEN g.tenant_id ELSE r.tenant_id END, g.space_id`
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
		if err := rows.Scan(&h.Scope, &keys, &h.TenantID, &h.SpaceID); err != nil {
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
// pays nothing. It is the one place a person's subject is built: the session
// cache's, the acting tenant's and the account functions' alike.
func (s *Store) SubjectOf(ctx context.Context, u User) (authz.Subject, error) {
	ms, err := ListMemberships(ctx, s.Q(), u.ID)
	if err != nil {
		return authz.Subject{}, err
	}
	sub := authz.SubjectOf(u.IsSiteAdmin(), MembershipsOf(u, ms))
	if !s.CustomRoles() {
		return sub, nil
	}
	held, err := HeldRoles(ctx, s.Q(), u.ID)
	if err != nil {
		return authz.Subject{}, err
	}
	gs := make([]authz.Grant, 0, len(held))
	for _, h := range held {
		if h.SpaceID != "" {
			continue // the space level's (reserved)
		}
		var sc authz.Scope
		switch h.Scope {
		case RoleScopeSite:
			sc = authz.ScopeSite
		case RoleScopeTenant:
			sc = authz.ScopeTenant
		default:
			continue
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
