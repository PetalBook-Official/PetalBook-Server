package store

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/core/client/userstate"
)

// DefaultTenantID is the tenant made with the database (and the one rows of
// single-user mode belong to).
const DefaultTenantID = userstate.DefaultTenantID

// DefaultTenantSlug is the slug of the default tenant.
const DefaultTenantSlug = "default"

// Scope is whose rows a query may see: one tenant's, or, for a site
// administrator or a background job, every tenant's. Every method that reads
// or lists users, spaces, groups, invites or audit rows by anything a client
// sends takes one, so a method that forgets it does not compile; the few that
// look across tenants on purpose are on the allowlist of scope_test.go, each
// with its reason. The zero Scope sees nothing, so a forgotten value fails
// closed.
type Scope struct {
	tenant string
	all    bool
	// noPersonal leaves personal spaces out of what the scope sees of spaces and
	// of the recycle bin (AdminScopeOf: a tenant administrator's).
	noPersonal bool
	// siteJobs: the scope is a site administrator's cut to one tenant
	// (Narrow), so it still sees the tenant's jobs that only site
	// administrators see (Job.SiteOnly).
	siteJobs bool
}

// InTenant is the scope of one tenant.
func InTenant(id string) Scope { return Scope{tenant: id} }

// AllTenants is the scope of every tenant: the server's own.
func AllTenants() Scope { return Scope{all: true} }

// All reports whether the scope covers every tenant.
func (sc Scope) All() bool { return sc.all }

// Tenant is the tenant of a one-tenant scope ("" for AllTenants).
func (sc Scope) Tenant() string { return sc.tenant }

// Covers reports whether a row of tenant is in the scope: any for AllTenants,
// else the scope's own tenant.
func (sc Scope) Covers(tenant string) bool { return sc.all || sc.tenant == tenant }

// Narrow is sc, cut to tenant id when id is not empty and sc allows it: a
// site administrator's ?tenant= filter. A one-tenant scope stays as it is.
func (sc Scope) Narrow(id string) Scope {
	if sc.all && id != "" {
		return Scope{tenant: id, noPersonal: sc.noPersonal, siteJobs: true}
	}
	return sc
}

// WithoutPersonal is sc leaving personal spaces out of what it sees of spaces,
// as a tenant administrator's scope does: for a caller across the site who does
// not hold site.spaces.personal.meta.
func (sc Scope) WithoutPersonal() Scope {
	sc.noPersonal = true
	return sc
}

// cond is the condition on the column col, with its argument.
func (sc Scope) cond(col string) (string, []any) {
	switch {
	case sc.all:
		return "1 = 1", nil
	case sc.tenant == "":
		return "1 = 0", nil
	}
	return col + " = ?", []any{sc.tenant}
}

// person is the condition that the person in column col (a users id) is in the
// scope: has a membership in its tenant (a suspended one is still the
// tenant's people, whom its administrators see to lift it). The default
// tenant, the personal home, holds the accounts of no organisation. It is the one definition of whose
// accounts a scope sees; the lists of people, their counts, their search and
// what hangs under a person (tokens, grants, usage rows) all read it.
func (sc Scope) person(col string) (string, []any) {
	switch {
	case sc.all:
		return "1 = 1", nil
	case sc.tenant == "":
		return "1 = 0", nil
	case sc.tenant == DefaultTenantID:
		// The personal home reaches the accounts that belong to no organisation: whoever is in one is seen through it
		// (only a caller across the site, the all scope, sees every account).
		return "NOT EXISTS (SELECT 1 FROM tenant_members sm WHERE sm.user_id = " + col + " AND sm.tenant_id <> ?)", []any{DefaultTenantID}
	}
	// The list is driven by the tenant's memberships (an index search on the
	// tenant, then the people by key), never by a walk of the site's people
	// with a probe for each: a small organisation in a large site costs its own
	// size.
	return col + " IN (SELECT user_id FROM tenant_members WHERE tenant_id = ?)", []any{sc.tenant}
}

// listRows is the condition on the tenant column col of the usage rows of
// people (one for each tenant a person is in) for a list that shows a person
// once: a tenant's own rows, and, across the site, the personal home's, which
// every person has (an organisation's rows are listed by narrowing to it).
func (sc Scope) listRows(col string) (string, []any) {
	if sc.all {
		return col + " = ?", []any{DefaultTenantID}
	}
	return sc.cond(col)
}

// activePerson is person for a picker (who may be offered to be added to a
// space or a group): a suspended member of the tenant is left out.
func (sc Scope) activePerson(col string) (string, []any) {
	if sc.all || sc.tenant == "" || sc.tenant == DefaultTenantID {
		return sc.person(col)
	}
	return col + " IN (SELECT user_id FROM tenant_members WHERE tenant_id = ? AND state = 'active')", []any{sc.tenant}
}

// ofUser is person, for the tables that hang under a user (tokens, grants).
func (sc Scope) ofUser(col string) (string, []any) { return sc.person(col) }

// AdminScopeOf is ScopeOf for what an administrator reaches of spaces through
// the administration: a tenant administrator's scope leaves personal spaces
// out, live or in the recycle bin, so that every query of a space by id or by
// list answers for a personal one as for a space that does not exist
// (docs/api.md, "Viewing a space": a personal space is never reachable by a
// tenant administrator). Deleting a person, which takes their personal space
// with them, uses ScopeOf. Restoring one uses this scope too: the person's item
// is not a personal space, and their personal space comes back with them by
// the item it was recycled with, not through the scope.
func AdminScopeOf(u User) Scope {
	sc := ScopeOf(u)
	if !sc.all {
		sc.noPersonal = true
	}
	return sc
}

// spaceCond is cond on a row of a space (tenantCol), with the condition that it
// is not a personal one (notPersonal) for a scope that leaves those out.
func (sc Scope) spaceCond(tenantCol, notPersonal string) (string, []any) {
	cond, args := sc.cond(tenantCol)
	if sc.noPersonal {
		cond += " AND " + notPersonal
	}
	return cond, args
}

// ScopeOf is the scope an administrator acts in: every tenant for a site
// administrator, the personal home (the default tenant) for any other user.
// What an organisation's administrator acts in is the organisation the request
// names, never the account's.
func ScopeOf(u User) Scope {
	if u.IsSiteAdmin() {
		return AllTenants()
	}
	return InTenant(DefaultTenantID)
}

// ScopeIn is the scope an administrator acts in when the request acts in
// tenant: every tenant for a site administrator, that tenant for any other.
func ScopeIn(u User, tenant string) Scope {
	if u.IsSiteAdmin() {
		return AllTenants()
	}
	return InTenant(tenant)
}

// AdminScopeIn is ScopeIn for what an administrator reaches of spaces
// (AdminScopeOf).
func AdminScopeIn(u User, tenant string) Scope {
	sc := ScopeIn(u, tenant)
	if !sc.all {
		sc.noPersonal = true
	}
	return sc
}

// Tenant is a tenant of the server.
type Tenant struct {
	ID       string
	Slug     string
	Name     string
	Disabled bool
	Created  time.Time
	Updated  time.Time
	// Origin is how the tenant came to be: OriginDefault (made with the
	// database), OriginAdmin (a site administrator made it; the zero value is
	// this) or OriginSelf (a person registered it). CreatedBy is that person's
	// id ("" for the others); it is not a foreign key and outlives them.
	Origin    string
	CreatedBy string
	// LogoVersion is the count of changes of the logo, as User.AvatarVersion.
	LogoVersion int64
}

// HasLogo says whether the tenant has a logo.
func (t Tenant) HasLogo() bool { return t.LogoVersion > 0 }

// The origins of a tenant.
const (
	OriginDefault = "default"
	OriginAdmin   = "admin"
	OriginSelf    = "self"
)

// IsDefault reports whether this is the default tenant.
func (t Tenant) IsDefault() bool { return t.ID == DefaultTenantID }

// TenantSlugRE is what a tenant's slug is: 2 to 32 characters of a-z, 0-9 and
// -, starting with a letter or a digit. A site administrator's and a person's
// organisation follow the same rule.
var TenantSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)

// reservedSlugs are addresses no tenant may take, whoever makes it: names that
// would pass for the site's own (admin, support, official), and the first
// segment of a route of the web app or the API.
var reservedSlugs = map[string]bool{
	"admin": true, "administrator": true, "api": true, "www": true, "app": true, "mail": true, "support": true,
	"help": true, "security": true, "status": true, "billing": true, "root": true, "system": true,
	"petalbook": true, "official": true, "staff": true, "team": true, "login": true, "signin": true,
	"register": true, "settings": true, "setup": true, "invite": true, "forgot": true, "oauth": true,
	"mcp": true, "notifications": true, "verify-email": true, "reset-password": true,
}

// SlugReserved says whether a slug may not be a tenant's.
func SlugReserved(slug string) bool { return reservedSlugs[slug] }

// TenantSlugClash says whether err is the unique violation of the tenants'
// slug (tenants_slug_key on PostgreSQL, "tenants.slug" on SQLite), not of
// another unique column.
func TenantSlugClash(err error) bool {
	on, ok := UniqueOn(err)
	return ok && (on == "tenants_slug_key" || on == "tenants.slug")
}

// CleanTenantName trims a tenant's name and checks it: 1 to 80 characters, no
// control characters.
func CleanTenantName(in string) (string, bool) {
	n := strings.TrimSpace(in)
	if n == "" || utf8.RuneCountInString(n) > 80 || strings.ContainsFunc(n, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	return n, true
}

// MaxTenants is how many tenants a server may have.
const MaxTenants = 1000

// ErrTenantNotEmpty is the refusal of deleting a tenant that still has rows.
type ErrTenantNotEmpty struct{ Users, Spaces, Groups, Invites, Recycle int }

func (*ErrTenantNotEmpty) Error() string { return "the tenant is not empty" }

// ErrTenantTargetInUse is the refusal of deleting a tenant one of whose storage
// targets a remote still names (remotes.target_id): the remote has to be
// moved or disconnected first.
var ErrTenantTargetInUse = errors.New("a remote still uses one of the tenant's storage targets")

// ErrTenantLimit is the refusal of the 1,001st tenant.
var ErrTenantLimit = errors.New("too many tenants")

const tenantCols = `id, slug, name, disabled, created, updated, origin, created_by`

// tenantSelect is what scanTenant reads: tenantCols, which an INSERT writes, and the logo's version.
const tenantSelect = tenantCols + `, logo_version`

func scanTenant(sc interface{ Scan(...any) error }) (*Tenant, error) {
	var t Tenant
	var disabled, created, updated int64
	if err := sc.Scan(&t.ID, &t.Slug, &t.Name, &disabled, &created, &updated, &t.Origin, &t.CreatedBy, &t.LogoVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t.Disabled, t.Created, t.Updated = disabled != 0, fromMS(created), fromMS(updated)
	return &t, nil
}

// GetTenant returns a tenant by id, or ErrNotFound. A tenants row is not a
// tenant's data: callers decide who may see which tenant.
func GetTenant(ctx context.Context, q Q, id string) (*Tenant, error) {
	return scanTenant(q.QueryRow(ctx, `SELECT `+tenantSelect+` FROM tenants WHERE id = ?`, id))
}

// GetTenantBySlug returns a tenant by slug, or ErrNotFound.
func GetTenantBySlug(ctx context.Context, q Q, slug string) (*Tenant, error) {
	return scanTenant(q.QueryRow(ctx, `SELECT `+tenantSelect+` FROM tenants WHERE slug = ?`, slug))
}

// CountTenants counts the tenants.
func CountTenants(ctx context.Context, q Q) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM tenants`).Scan(&n)
	return
}

// ListTenants returns one page (of the tenants of one origin when origin is not empty): the default tenant first, then by name (bytewise
// on the folded name) and id. The cursor is the position "after" the last item,
// given as the id of that tenant; an unknown id starts at the beginning. One
// query per page.
func ListTenants(ctx context.Context, q Q, d Dialect, query, origin, after string, limit int) (out []Tenant, next string, err error) {
	if limit <= 0 {
		limit = 50
	}
	var where []string
	var args []any
	if query != "" {
		pat := "%" + likeEscape(FoldName(query)) + "%"
		where = append(where, `(name_key LIKE ? ESCAPE '\' OR slug LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat)
	}
	if origin != "" {
		where = append(where, `origin = ?`)
		args = append(args, origin)
	}
	if after != "" {
		// The sort key is (default first, name key, id); it is the same row's
		// key, looked up in the same statement.
		where = append(where, `(CASE WHEN id = '`+DefaultTenantID+`' THEN 0 ELSE 1 END, name_key, id) > (SELECT CASE WHEN a.id = '`+DefaultTenantID+`' THEN 0 ELSE 1 END, a.name_key, a.id FROM tenants a WHERE a.id = ?)`)
		args = append(args, after)
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, limit+1)
	rows, err := q.Query(ctx, `SELECT `+tenantSelect+` FROM tenants`+cond+` ORDER BY CASE WHEN id = '`+DefaultTenantID+`' THEN 0 ELSE 1 END, name_key, id LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *t)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	return out, next, nil
}

// TenantCounts is what a tenant holds.
type TenantCounts struct {
	Users, Spaces, Groups, Invites int

	// Recycle is the items of the recycle bin held for the tenant: it cannot be
	// deleted while one is there, so a restore always finds its tenant.
	Recycle int
}

// CountTenantRows counts the users, spaces, groups and invites of a tenant.
func CountTenantRows(ctx context.Context, q Q, id string) (c TenantCounts, err error) {
	err = q.QueryRow(ctx, `SELECT
		(SELECT CASE WHEN ? = '0000000000' THEN (SELECT COUNT(*) FROM users WHERE deleted_at IS NULL)
			ELSE (SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL WHERE m.tenant_id = ?) END),
		(SELECT COUNT(*) FROM spaces WHERE tenant_id = ?),
		(SELECT COUNT(*) FROM groups WHERE tenant_id = ?),
		(SELECT COUNT(*) FROM invites WHERE tenant_id = ?),
		(SELECT COUNT(*) FROM recycle_items WHERE tenant_id = ?)`, id, id, id, id, id, id).Scan(&c.Users, &c.Spaces, &c.Groups, &c.Invites, &c.Recycle)
	return
}

// TenantRef is a tenant as another object names it.
// PlanID is the id of the tenant's plan, "" for none.
type TenantRef struct {
	ID, Slug, Name, PlanID string
	// LogoVersion is the tenant's logo version (Tenant.LogoVersion).
	LogoVersion int64
}

// tenantState is what the request path needs of the tenants: which are
// disabled, and how each is named. It is one small map (at most MaxTenants
// entries), replaced whole when a tenant changes.
type tenantState struct {
	refs     map[string]TenantRef
	bySlug   map[string]string
	disabled map[string]bool
}

func (s *Store) loadTenantState(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, slug, name, disabled, COALESCE(plan_id, ''), logo_version FROM tenants`)
	if err != nil {
		return err
	}
	defer rows.Close()
	st := &tenantState{refs: map[string]TenantRef{}, bySlug: map[string]string{}, disabled: map[string]bool{}}
	for rows.Next() {
		var r TenantRef
		var dis int64
		if err := rows.Scan(&r.ID, &r.Slug, &r.Name, &dis, &r.PlanID, &r.LogoVersion); err != nil {
			return err
		}
		st.refs[r.ID], st.bySlug[r.Slug] = r, r.ID
		if dis != 0 {
			st.disabled[r.ID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.tenantState.Store(st)
	return nil
}

// TenantDisabled reports whether a tenant is disabled: one atomic load and,
// when some tenant is disabled, one lookup in a map of those. This is the whole
// cost of tenants on a request.
func (s *Store) TenantDisabled(id string) bool {
	st := s.tenantState.Load()
	if st == nil || len(st.disabled) == 0 {
		return false
	}
	return st.disabled[id]
}

// AnyTenantDisabled says whether some tenant is disabled: one atomic load.
func (s *Store) AnyTenantDisabled() bool {
	st := s.tenantState.Load()
	return st != nil && len(st.disabled) > 0
}

// TenantRefOf names a tenant from memory; ok is false for one that does not exist.
func (s *Store) TenantRefOf(id string) (TenantRef, bool) {
	st := s.tenantState.Load()
	if st == nil {
		return TenantRef{}, false
	}
	r, ok := st.refs[id]
	return r, ok
}

// TenantIDBySlug finds a tenant's id by its slug, from memory.
func (s *Store) TenantIDBySlug(slug string) (string, bool) {
	st := s.tenantState.Load()
	if st == nil {
		return "", false
	}
	id, ok := st.bySlug[slug]
	return id, ok
}

// TenantIDs lists every tenant's id, from memory.
func (s *Store) TenantIDs() []string {
	st := s.tenantState.Load()
	if st == nil {
		return nil
	}
	out := make([]string, 0, len(st.refs))
	for id := range st.refs {
		out = append(out, id)
	}
	return out
}

// TenantCount is how many tenants there are, from memory.
func (s *Store) TenantCount() int {
	if st := s.tenantState.Load(); st != nil {
		return len(st.refs)
	}
	return 0
}

// TenantStateReload re-reads which tenants are disabled; the methods that
// change a tenant call it, and a second server process would call it on a timer.
func (s *Store) TenantStateReload(ctx context.Context) error { return s.loadTenantState(ctx) }

// InsertTenant adds a tenant in a transaction, refusing the 1,001st
// (ErrTenantLimit); a taken slug is a unique violation. The caller calls
// TenantStateReload after the commit. Tenants are made one at a time: the
// personal home's row is held (lockHomeFor, the first of the usage rows) from
// before the count to the commit, so neither the server's cap nor a count the
// caller makes after the insert (a person's own organisations) is passed by
// two made at once.
func InsertTenant(ctx context.Context, q Q, t Tenant) error {
	if err := lockHomeFor(ctx, q, t.CreatedBy); err != nil {
		return err
	}
	n, err := CountTenants(ctx, q)
	if err != nil {
		return err
	}
	if n >= MaxTenants {
		return ErrTenantLimit
	}
	if t.Origin == "" {
		t.Origin = OriginAdmin
	}
	_, err = q.Exec(ctx, `INSERT INTO tenants(`+tenantCols+`, name_key) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Slug, t.Name, b2i(t.Disabled), ms(t.Created), ms(t.Updated), t.Origin, t.CreatedBy, FoldName(t.Name))
	return err
}

// CountTenantsCreatedBy is how many organisations a person registered themselves that still exist (the
// partial index on created_by).
func CountTenantsCreatedBy(ctx context.Context, q Q, userID string) (n int, err error) {
	if userID == "" {
		return 0, nil
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM tenants WHERE created_by = ? AND origin = 'self'`, userID).Scan(&n)
	return
}

// CountSelfTenantsSince is how many organisations people made themselves since
// a moment (the hour's cap of orgCreation.perHour).
func CountSelfTenantsSince(ctx context.Context, q Q, since time.Time) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM tenants WHERE origin = 'self' AND created >= ?`, ms(since)).Scan(&n)
	return
}

// CreateTenant adds a tenant, refusing the 1,001st (ErrTenantLimit). A taken
// slug is a unique violation.
func (s *Store) CreateTenant(ctx context.Context, t Tenant) error {
	return s.CreateTenantWith(ctx, t, nil)
}

// CreateTenantWith is CreateTenant that also runs with in the same transaction
// (what a new tenant starts with: its rules).
func (s *Store) CreateTenantWith(ctx context.Context, t Tenant, with func(q Q) error) error {
	if err := s.Tx(ctx, func(q Q) error {
		if err := InsertTenant(ctx, q, t); err != nil {
			return err
		}
		if with != nil {
			return with(q)
		}
		return nil
	}); err != nil {
		return err
	}
	return s.loadTenantState(ctx)
}

// UpdateTenant writes a tenant's name, slug, and disabled state (the totals are the limits sheet's).
func (s *Store) UpdateTenant(ctx context.Context, t Tenant) error {
	res, err := s.Q().Exec(ctx, `UPDATE tenants SET slug = ?, name = ?, name_key = ?, disabled = ?, updated = ? WHERE id = ?`,
		t.Slug, t.Name, FoldName(t.Name), b2i(t.Disabled), ms(t.Updated), t.ID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return s.loadTenantState(ctx)
}

// DeleteTenant deletes an empty tenant (its settings go with it), or fails with
// *ErrTenantNotEmpty: one with users, spaces, groups, invites or items in the
// recycle bin. The counts and the delete are one transaction.
//
// What is left of the tenant that the tenants foreign keys would otherwise
// refuse: pending registrations, its share of the GitHub App's installations
// and its usage row are deleted; a sign-in provider that put new accounts here
// puts them in the default tenant; the tombstones of purged people (kept only
// so the audit log can name them), the jobs (bulk actions and exports) move to
// the default tenant, as site administrators' own (site_only), where they
// expire and are pruned as any other. The audit log keeps its rows:
// its tenant_id is not a foreign key.
func (s *Store) DeleteTenant(ctx context.Context, id string) error {
	err := s.Tx(ctx, func(q Q) error { return deleteTenantRows(ctx, q, id) })
	if err != nil {
		return err
	}
	return s.loadTenantState(ctx)
}

// PurgeMergedTenant deletes the item of an organisation that was merged away and
// the organisation with it, in one transaction: ErrTenantNotEmpty (nothing
// changed) while anything else of it is left, other items of the recycle bin
// included.
func (s *Store) PurgeMergedTenant(ctx context.Context, item, tenant string) error {
	err := s.Tx(ctx, func(q Q) error {
		if err := DeleteRecycleItem(ctx, q, item); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return deleteTenantRows(ctx, q, tenant)
	})
	if err != nil {
		return err
	}
	return s.loadTenantState(ctx)
}

// deleteTenantRows is DeleteTenant's work, in the transaction q is.
func deleteTenantRows(ctx context.Context, q Q, id string) error {
	c, err := CountTenantRows(ctx, q, id)
	if err != nil {
		return err
	}
	if c.Users+c.Spaces+c.Groups+c.Invites+c.Recycle > 0 {
		return &ErrTenantNotEmpty{c.Users, c.Spaces, c.Groups, c.Invites, c.Recycle}
	}
	if _, err := q.Exec(ctx, `DELETE FROM layered_settings WHERE layer IN ('tenant', 'site') AND layer_id = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM secrets WHERE scope = 'tenant' AND tenant_id = ?`, id); err != nil {
		return err
	}
	if _, err := BumpSettingsRev(ctx, q); err != nil {
		return err
	}
	// Providers shared with it are not any more, and the GitHub
	// installations it connected are no one's.
	if _, err := q.Exec(ctx, `DELETE FROM provider_shares WHERE tenant_id = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM provider_installations WHERE owner_tenant = ?`, id); err != nil {
		return err
	}
	// Its own storage targets (no foreign key on the owner; their sharing goes
	// with them), unless a remote still names one.
	var used int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM remotes WHERE target_id IN (SELECT id FROM storage_targets WHERE owner = ?) LIMIT 1) r`, id).Scan(&used); err != nil {
		return err
	}
	if used > 0 {
		return ErrTenantTargetInUse
	}
	if _, err := q.Exec(ctx, `DELETE FROM storage_targets WHERE owner = ?`, id); err != nil {
		return err
	}
	// No announcement is for it any more (one for chosen organisations never widens to everyone).
	if _, err := q.Exec(ctx, `DELETE FROM announcement_targets WHERE kind = 'tenant' AND target_id = ?`, id); err != nil {
		return err
	}
	// Its custom roles, and the grants of any role held in it, go with it.
	if _, err := q.Exec(ctx, `DELETE FROM role_grants WHERE tenant_id = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM roles WHERE tenant_id = ?`, id); err != nil {
		return err
	}
	// Pending registrations are deleted with it, and what people agreed to of its terms.
	if _, err := q.Exec(ctx, `DELETE FROM registrations WHERE tenant_id = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM terms_acceptances WHERE layer = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM terms_notices WHERE layer = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `DELETE FROM access_requests WHERE tenant_id = ?`, id); err != nil {
		return err
	}
	// The providers the tenant owns go (their linked accounts with them); one that
	// put new accounts here goes back to the default tenant.
	if err := deleteProviderRows(ctx, q, `owner = ?`, id); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE providers SET jit_tenant = ? WHERE jit_tenant = ?`, DefaultTenantID, id); err != nil {
		return err
	}
	for _, st := range []string{
		`UPDATE jobs SET tenant_id = '` + DefaultTenantID + `', site_only = 1 WHERE tenant_id = ?`,
		`DELETE FROM notifications WHERE tenant_id = ?`,
		`DELETE FROM guest_log WHERE tenant_id = ?`,
		FeedbackDeleteTenantSQL,
		ReportDeleteTenantSQL,
		`DELETE FROM usage WHERE tenant_id = ?`,
		`DELETE FROM storage_deadlines WHERE subject_kind = 'tenant' AND subject_id = ?`,
	} {
		if _, err := q.Exec(ctx, st, id); err != nil {
			return err
		}
	}
	// The notices waiting to be sent by its sender or charged to it.
	if _, err := q.Exec(ctx, `DELETE FROM mail_outbox WHERE route = ? OR owner = ?`, id, id); err != nil {
		return err
	}
	// Its tokens go with it: what the refusal of each says is kept.
	if err := endTokens(ctx, q, time.Now(), CredTenantDeleted, CopiesRelease, `tenant_id = ? AND revoked = 0`, id); err != nil {
		return err
	}
	if err := keepEnds(ctx, q, time.Now(), `tenant_id = ?`, id); err != nil {
		return err
	}
	res, err := q.Exec(ctx, `DELETE FROM tenants WHERE id = ?`, id)
	return oneRow(res, err)
}

func tenantOrDefault(id string) string {
	if id == "" {
		return DefaultTenantID
	}
	return id
}

// FeedbackDeleteTenantSQL deletes an organisation's feedback (its one argument is the organisation's id).
const FeedbackDeleteTenantSQL = `DELETE FROM feedback WHERE to_kind = 'organisation' AND tenant_id = ?`

// defaultAdminIDsSQL is who may administer the default tenant, from the two
// partial indexes that hold them (the server's administrators, and the active
// administrators with a row there): a million personal accounts are not scanned.
// Its one argument is the default tenant's id.
const defaultAdminIDsSQL = `SELECT id FROM users WHERE site_admin = 1 AND deleted_at IS NULL
	UNION SELECT user_id FROM tenant_members WHERE tenant_id = ? AND role = 'admin' AND state = 'active'`

// TenantAdmin is an administrator of a tenant as its overview lists them.
type TenantAdmin struct {
	ID, Username, Name string
	SiteAdmin          bool
	Disabled           bool
}

// tenantAdminsFrom is the FROM and WHERE of the active administrators of a
// one-tenant scope (reading u, the account), their order of service and the
// arguments. The memberships' administrators; the default tenant's are its
// site administrators, and those who have a row there. Only active
// administrators count: a suspended one administers nothing.
func tenantAdminsFrom(sc Scope) (from, order string, args []any) {
	from, order, args = `tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL WHERE m.tenant_id = ? AND m.role = 'admin' AND m.state = 'active'`, `m.joined, m.user_id`, []any{sc.tenant}
	if sc.tenant == DefaultTenantID {
		from, order, args = `users u WHERE u.id IN (`+defaultAdminIDsSQL+`) AND u.deleted_at IS NULL AND `+userRoleSQL("u")+` = 'admin'`, `u.created, u.id`, []any{DefaultTenantID}
	}
	return from, order, args
}

// EnabledTenantAdminIDs are the ids of up to limit enabled administrators of a
// one-tenant scope other than except, the longest-serving first: the cut is
// made by the query, so disabled ones never take a place.
func EnabledTenantAdminIDs(ctx context.Context, q Q, sc Scope, except string, limit int) ([]string, error) {
	if sc.all {
		return nil, errors.New("store: EnabledTenantAdminIDs needs a one-tenant scope")
	}
	from, order, args := tenantAdminsFrom(sc)
	return strCol(ctx, q, `SELECT u.id FROM `+from+` AND u.disabled = 0 AND u.id <> ? ORDER BY `+order+` LIMIT ?`, append(args, except, limit)...)
}

// TenantAdmins returns the administrators of the scope's tenant, the oldest
// first, at most limit of them, and how many there are. Both read the partial
// partial index of the memberships' administrators, so a tenant of millions of people costs no more than one
// of ten. A scope of every tenant is refused: the list is one tenant's.
func TenantAdmins(ctx context.Context, q Q, sc Scope, limit int) (out []TenantAdmin, total int, err error) {
	if sc.all {
		return nil, 0, errors.New("store: TenantAdmins needs a one-tenant scope")
	}
	from, order, args := tenantAdminsFrom(sc)
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM `+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name, u.site_admin, u.disabled FROM `+from+` ORDER BY `+order+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var a TenantAdmin
		var site, dis int64
		if err = rows.Scan(&a.ID, &a.Username, &a.Name, &site, &dis); err != nil {
			return nil, 0, err
		}
		a.SiteAdmin, a.Disabled = site != 0, dis != 0
		out = append(out, a)
	}
	return out, total, rows.Err()
}
