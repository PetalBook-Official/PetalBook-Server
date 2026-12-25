package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"petalbook.app/server/internal/authz"
)

// Memberships (3.7): who is in which organisation, with what role. The default
// tenant is the personal home of everyone and has rows only for a role that is
// not the implicit one (HomeRoleIsImplicit). AddMembership is
// the one way a person comes into an organisation; the quota of people and the
// cap of emergency accounts are kept in the transaction that adds them.

// The ways a person came into an organisation.
const (
	ViaInvite  = "invite"
	ViaOpen    = "open"
	ViaDomain  = "domain"
	ViaRequest = "request"
	ViaSSO     = "sso"
	ViaCreated = "created"
	ViaAdmin   = "admin"
	// ViaSCIM: the organisation's identity provider provisioned them (5.10).
	ViaSCIM = "scim"
)

// The states of a membership.
const (
	MemberActive    = "active"
	MemberSuspended = "suspended"
)

// MaxEmergency is how many emergency accounts a tenant has at most.
const MaxEmergency = 2

var (
	// ErrDefaultTenantMembership: the personal home has no memberships.
	ErrDefaultTenantMembership = errors.New("the default tenant has no memberships")
	// ErrInvalidMembership: a role, a way in or a state that does not exist, or an
	// emergency account that is not an active administrator.
	ErrInvalidMembership = errors.New("invalid membership")
	// ErrEmergencyLimit: the tenant has its two emergency accounts.
	ErrEmergencyLimit = errors.New("a tenant has at most two emergency accounts")
	// ErrHeirRequired: the person is the only owner of a space of the tenant,
	// which would be left with none: it passes to someone first (3.7 PR 8 makes
	// the transfer and the plan of leaving).
	ErrHeirRequired = errors.New("the person is the only owner of a space")
	// ErrNotMember: the person is not in the tenant.
	ErrNotMember = errors.New("not a member of the tenant")
)

var (
	memberRoles = map[string]bool{"admin": true, "member": true, "viewer": true}
	memberVias  = map[string]bool{ViaInvite: true, ViaOpen: true, ViaDomain: true, ViaRequest: true, ViaSSO: true, ViaCreated: true, ViaAdmin: true, ViaSCIM: true}
)

// Membership is one person's place in one organisation.
type Membership struct {
	TenantID   string
	UserID     string
	Role       string
	RoleSource string
	Via        string
	State      string
	Emergency  bool
	Joined     time.Time
	NameKey    string
}

const memberCols = `tenant_id, user_id, role, role_source, via, state, emergency, joined, name_key`

func scanMembership(sc interface{ Scan(...any) error }) (Membership, error) {
	var m Membership
	var em, joined int64
	if err := sc.Scan(&m.TenantID, &m.UserID, &m.Role, &m.RoleSource, &m.Via, &m.State, &em, &joined, &m.NameKey); err != nil {
		return m, err
	}
	m.Emergency, m.Joined = em != 0, fromMS(joined)
	return m, nil
}

// NewMembership is what AddMembership adds. PeopleCap is the tenant's
// quota.people in force (nil for none), read before the transaction: the
// settings are never read inside one.
type NewMembership struct {
	Tenant, User, Role, Via string
	// RoleSource is who gave the role ("" a person).
	RoleSource string
	Now        time.Time
	PeopleCap  *int64
	// Automatic is a way in that is not the person's own act (a domain's
	// automatic join at sign-in, an organisation's single sign-on linking by the
	// address): it never puts back a person who left (ErrJoinDeclined) and
	// leaves join_declined as it is.
	Automatic bool
}

// LockTenant is lockTenantRow for a count of something of a tenant that is
// then added to in the same transaction (its groups, its domains): two such
// changes at once are judged one after the other. ErrNotFound when the tenant
// is gone.
func LockTenant(ctx context.Context, q Q, tenant string) error {
	return lockTenantRow(ctx, q, tenant)
}

// LockPeople locks the rows of several people, in the order of their ids so
// that two transactions never wait for each other, for a count of what each
// holds that is then added to (the groups a person is in). A person who does
// not exist is skipped. Take it after any group's lock (LockGroup), as
// AddLocalMembers does.
func LockPeople(ctx context.Context, q Q, ids []string) error {
	sorted := slices.Sorted(slices.Values(ids))
	for i, id := range sorted {
		if i > 0 && sorted[i-1] == id {
			continue
		}
		if err := lockRow(ctx, q, "users", id); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

// lockTenantRow takes the lock that serialises what is counted in a tenant
// (its people, its emergency accounts) until the transaction ends: a write to
// the tenant's usage row, which is made if it is missing. READ COMMITTED
// included, the statements that count after it see what the transactions
// before it committed.
func lockTenantRow(ctx context.Context, q Q, tenant string) error {
	var one int
	if err := q.QueryRow(ctx, `SELECT 1 FROM tenants WHERE id = ?`, tenant).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO usage(kind, id, tenant_id) VALUES ('tenant', ?, ?)
		ON CONFLICT (kind, id, tenant_id) DO UPDATE SET people = usage.people`, tenant, tenant)
	return err
}

// lockHomeFor takes the personal home's row before any other usage row of the
// transaction. The global order of the usage rows is: the personal home's, then an
// organisation's, then a person's (lessRow orders what one addUsage writes; a
// transaction that may touch both calls this first). Every change of a person's
// memberships takes it, whatever they hold: the counter it guards moves when
// their last active membership goes or their first comes, and a decision on
// whether it will cannot be made before the lock without a race.
func lockHomeFor(ctx context.Context, q Q, _ string) error {
	return lockTenantRow(ctx, q, DefaultTenantID)
}

// liveFlags says whether a person is live and, if so, what they are (connected,
// dormant); a person who was deleted is counted nowhere.
func liveFlags(ctx context.Context, q Q, user string) (live bool, conn, dorm int64, err error) {
	var n int
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM users WHERE id = ? AND deleted_at IS NULL`, user).Scan(&n); err != nil || n == 0 {
		return false, 0, 0, err
	}
	conn, dorm, err = personFlags(ctx, q, user)
	return true, conn, dorm, err
}

// joinedOrg counts a live person into an organisation: one more of its people,
// and, when they were in the personal home (no other active membership of an
// organisation), one fewer of the home's, which counts them as an organisation's
// from now (org_people).
func joinedOrg(ctx context.Context, q Q, tenant string, wasHome bool, conn, dorm int64) error {
	ds := []usageDelta{{kind: UsageTenant, id: tenant, tenant: tenant, people: 1, connected: conn, dormant: dorm}}
	if wasHome {
		ds = append(ds, usageDelta{kind: UsageTenant, id: DefaultTenantID, tenant: DefaultTenantID,
			people: -1, connected: -conn, dormant: -dorm, orgPeople: 1, orgDormant: dorm})
	}
	return addUsage(ctx, q, ds...)
}

// leftOrg is joinedOrg's opposite: a live person with an active membership is out
// of an organisation (the membership was removed or suspended), and, when it was
// their last, back in the personal home's people.
func leftOrg(ctx context.Context, q Q, tenant string, nowHome bool, conn, dorm int64) error {
	ds := []usageDelta{{kind: UsageTenant, id: tenant, tenant: tenant, people: -1, connected: -conn, dormant: -dorm}}
	if nowHome {
		ds = append(ds, usageDelta{kind: UsageTenant, id: DefaultTenantID, tenant: DefaultTenantID,
			people: 1, connected: conn, dormant: dorm, orgPeople: -1, orgDormant: -dorm})
	}
	return addUsage(ctx, q, ds...)
}

// ensureUserRow makes the person's row of usage in a tenant (what their spaces
// there use), with what is theirs on every row (created, last active,
// connected, dormant) copied from their row in the personal home.
func ensureUserRow(ctx context.Context, q Q, tenant, user string) error {
	_, err := q.Exec(ctx, `INSERT INTO usage(kind, id, tenant_id, connected, dormant, created, last_active)
		SELECT 'user', id, ?, connected, dormant, created, last_active FROM usage WHERE kind = 'user' AND id = ? AND tenant_id = ?
		ON CONFLICT (kind, id, tenant_id) DO NOTHING`, tenant, user, DefaultTenantID)
	return err
}

// AddMembership puts a person in an organisation, and says whether it did
// (false: they were in it already, which is no error and changes nothing). It
// refuses the personal home (ErrDefaultTenantMembership), a role or way in that
// does not exist (ErrInvalidMembership), an account or tenant that does not
// exist (ErrNotFound), a tenant whose active people are the cap's number
// (ErrPeopleLimit), and an automatic way in (NewMembership.Automatic) for a
// person who left the tenant (ErrJoinDeclined: only the person's own act puts
// them back).
//
// The audit row (member_added) and dropping the person's cached session are
// the caller's, after the commit and only when added is true: the store writes
// neither (the audit log and the session cache are not its). The account paths
// that call it from CreateUser already audit their own event (invite used, join,
// sign-up) and the account has no cache yet; a path that adds an existing person
// (PR 8) must do both. The count is taken after the tenant's lock, so adds that
// run at the same time are counted one after the other. A person who is in
// already is never refused for the cap.
func AddMembership(ctx context.Context, q Q, m NewMembership) (added bool, err error) {
	switch {
	case m.Tenant == "" || m.Tenant == DefaultTenantID:
		return false, ErrDefaultTenantMembership
	case !memberRoles[m.Role]:
		return false, fmt.Errorf("%w: no role %q", ErrInvalidMembership, m.Role)
	case !memberVias[m.Via]:
		return false, fmt.Errorf("%w: no way in %q", ErrInvalidMembership, m.Via)
	}
	err = atomically(ctx, q, func(q Q) error {
		if err := lockHomeFor(ctx, q, m.User); err != nil {
			return err
		}
		if err := lockTenantRow(ctx, q, m.Tenant); err != nil {
			return err
		}
		var in int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, m.Tenant, m.User).Scan(&in); err != nil {
			return err
		} else if in > 0 {
			return nil
		}
		// An automatic way in never crosses a person's leaving: the row is read
		// after the locks their leaving takes as well.
		if m.Automatic {
			var declined int
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM join_declined WHERE user_id = ? AND tenant_id = ?`, m.User, m.Tenant).Scan(&declined); err != nil {
				return err
			} else if declined > 0 {
				return ErrJoinDeclined
			}
		}
		if m.PeopleCap != nil {
			var n int64
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members t JOIN users u ON u.id = t.user_id
				WHERE t.tenant_id = ? AND t.state = 'active' AND u.deleted_at IS NULL`, m.Tenant).Scan(&n); err != nil {
				return err
			}
			if n >= *m.PeopleCap {
				return ErrPeopleLimit
			}
		}
		res, err := q.Exec(ctx, `INSERT INTO tenant_members(`+memberCols+`)
			SELECT ?, u.id, ?, ?, ?, 'active', 0, ?, u.name_key FROM users u WHERE u.id = ?`,
			m.Tenant, m.Role, m.RoleSource, m.Via, ms(m.Now), m.User)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotFound
		}
		added = true
		// Joining by the person's own act (an invitation, a request) ends what
		// their leaving said to the automatic ways in (an automatic way in has
		// found no row, above).
		if _, err := q.Exec(ctx, `DELETE FROM join_declined WHERE user_id = ? AND tenant_id = ?`, m.User, m.Tenant); err != nil {
			return err
		}
		if err := foundAgain(ctx, q, m.Tenant, m.User); err != nil {
			return err
		}
		// One more person of the tenant (its row is locked above), with what
		// they are (connected, dormant); a person of the home who is in no other
		// organisation leaves the home's people.
		if err := ensureUserRow(ctx, q, m.Tenant, m.User); err != nil {
			return err
		}
		live, conn, dorm, err := liveFlags(ctx, q, m.User)
		if err != nil || !live {
			return err
		}
		var others int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ? AND tenant_id <> ? AND tenant_id <> ? AND state = 'active'`, m.User, DefaultTenantID, m.Tenant).Scan(&others); err != nil {
			return err
		}
		return joinedOrg(ctx, q, m.Tenant, others == 0, conn, dorm)
	})
	if err != nil {
		return false, err
	}
	return added, nil
}

// GetMembership returns a person's place in a tenant, or ErrNotFound.
func GetMembership(ctx context.Context, q Q, tenant, user string) (Membership, error) {
	m, err := scanMembership(q.QueryRow(ctx, `SELECT `+memberCols+` FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, tenant, user))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// ListMemberships is every place a person has, by tenant id: one read of the
// index on the person.
func ListMemberships(ctx context.Context, q Q, user string) ([]Membership, error) {
	rows, err := q.Query(ctx, `SELECT `+memberCols+` FROM tenant_members WHERE user_id = ? ORDER BY tenant_id`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// The sorts of ListTenantMembers.
const (
	MembersByJoined = "joined"
	MembersByName   = "name"
)

// MemberCursor is where a page of ListTenantMembers ended: the last row's sort key
// (NameKey or Joined, by the sort) and id.
type MemberCursor struct {
	NameKey string
	Joined  time.Time
	UserID  string
}

// MemberCursorString writes a cursor for the URL of the next page.
func MemberCursorString(sort string, c MemberCursor) string {
	key := strconv.FormatInt(ms(c.Joined), 10)
	if sort == MembersByName {
		key = c.NameKey
	}
	return base64.RawURLEncoding.EncodeToString([]byte(key + "\x00" + c.UserID))
}

// ParseMemberCursor reads what MemberCursorString wrote, for the same sort.
func ParseMemberCursor(sort, s string) (*MemberCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, ErrBadCursor
	}
	key, id, ok := strings.Cut(string(raw), "\x00")
	if !ok || id == "" || !utf8.Valid(raw) || strings.Contains(id, "\x00") {
		return nil, ErrBadCursor
	}
	c := &MemberCursor{UserID: id}
	if sort == MembersByName {
		c.NameKey = key
		return c, nil
	}
	n, err := strconv.ParseInt(key, 10, 64)
	if err != nil {
		return nil, ErrBadCursor
	}
	c.Joined = fromMS(n)
	return c, nil
}

// IsMemberRole reports whether a word is a role a membership may have.
func IsMemberRole(role string) bool { return memberRoles[role] }

// MemberQuery picks a page of a tenant's people: Sort (MembersByJoined by
// default), the cursor After the previous page, Limit (50 by default, 200 at
// most), and optionally only one Role, State or way in (Via), or those whose
// username or name hold Query.
type MemberQuery struct {
	Sort        string
	After       *MemberCursor
	Limit       int
	Role, State string
	Via, Query  string
}

// MemberRow is a membership with the account's name and address, as a members
// list shows it: nothing else of the account.
type MemberRow struct {
	Membership
	Username, Name, Email string
	Disabled              bool
	// Ready: an administrator who has a password and a passkey that presents, so can
	// be an emergency account (EmergencyReady); false for everyone else.
	Ready bool
}

// ListTenantMembers returns one page of the live people of a tenant by keyset over
// the index of its sort, and the cursor of the next page (nil at the end).
func ListTenantMembers(ctx context.Context, q Q, tenant string, f MemberQuery) ([]Membership, *MemberCursor, error) {
	rows, next, err := ListTenantMemberRows(ctx, q, tenant, f)
	out := make([]Membership, len(rows))
	for i, r := range rows {
		out[i] = r.Membership
	}
	return out, next, err
}

// ListTenantMemberRows is ListTenantMembers with the account's name and address.
func ListTenantMemberRows(ctx context.Context, q Q, tenant string, f MemberQuery) ([]MemberRow, *MemberCursor, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	where := []string{`t.tenant_id = ?`}
	args := []any{tenant}
	key := `t.joined`
	switch f.Sort {
	case "", MembersByJoined:
		if f.After != nil {
			where = append(where, `(t.joined > ? OR t.joined = ? AND t.user_id > ?)`)
			args = append(args, ms(f.After.Joined), ms(f.After.Joined), f.After.UserID)
		}
	case MembersByName:
		key = `t.name_key`
		if f.After != nil {
			where = append(where, `(t.name_key > ? OR t.name_key = ? AND t.user_id > ?)`)
			args = append(args, f.After.NameKey, f.After.NameKey, f.After.UserID)
		}
	default:
		return nil, nil, fmt.Errorf("%w: no sort %q", ErrInvalidMembership, f.Sort)
	}
	if f.Role != "" {
		where, args = append(where, `t.role = ?`), append(args, f.Role)
	}
	if f.State != "" {
		where, args = append(where, `t.state = ?`), append(args, f.State)
	}
	if f.Via != "" {
		where, args = append(where, `t.via = ?`), append(args, f.Via)
	}
	if f.Query != "" {
		c, a := personMatches("u.", f.Query)
		where, args = append(where, c), append(args, a...)
	}
	args = append(args, limit+1)
	rows, err := q.Query(ctx, `SELECT t.tenant_id, t.user_id, t.role, t.role_source, t.via, t.state, t.emergency, t.joined, t.name_key, u.username, u.name, u.email, u.disabled
		FROM tenant_members t JOIN users u ON u.id = t.user_id AND u.deleted_at IS NULL
		WHERE `+strings.Join(where, ` AND `)+` ORDER BY `+key+`, t.user_id LIMIT ?`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []MemberRow
	for rows.Next() {
		var m MemberRow
		var em, joined, disabled int64
		if err := rows.Scan(&m.TenantID, &m.UserID, &m.Role, &m.RoleSource, &m.Via, &m.State, &em, &joined, &m.NameKey, &m.Username, &m.Name, &m.Email, &disabled); err != nil {
			return nil, nil, err
		}
		m.Emergency, m.Joined, m.Disabled = em != 0, fromMS(joined), disabled != 0
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := markEmergencyReady(ctx, q, out[:min(len(out), limit)]); err != nil {
		return nil, nil, err
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	out = out[:limit]
	last := out[limit-1]
	return out, &MemberCursor{NameKey: last.NameKey, Joined: last.Joined, UserID: last.UserID}, nil
}

// SetMembershipRole changes a person's role in a tenant and who gave it. A person
// who is no administrator any more is no emergency account. ErrNotFound when
// they are not in the tenant.
func SetMembershipRole(ctx context.Context, q Q, tenant, user, role, source string) error {
	if !memberRoles[role] {
		return fmt.Errorf("%w: no role %q", ErrInvalidMembership, role)
	}
	res, err := q.Exec(ctx, `UPDATE tenant_members SET role = ?, role_source = ?, emergency = CASE WHEN ? = 'admin' THEN emergency ELSE 0 END
		WHERE tenant_id = ? AND user_id = ?`, role, source, role, tenant, user)
	return oneRow(res, err)
}

// SetMembershipState suspends a membership or lifts the suspension. A
// suspension drops what the person's sessions proved to the tenant.
func SetMembershipState(ctx context.Context, q Q, tenant, user, state string) error {
	if state != MemberActive && state != MemberSuspended {
		return fmt.Errorf("%w: no state %q", ErrInvalidMembership, state)
	}
	return atomically(ctx, q, func(q Q) error {
		if tenant == DefaultTenantID {
			res, err := q.Exec(ctx, `UPDATE tenant_members SET state = ? WHERE tenant_id = ? AND user_id = ?`, state, tenant, user)
			return oneRow(res, err)
		}
		if err := lockHomeFor(ctx, q, user); err != nil {
			return err
		}
		var old string
		if err := q.QueryRow(ctx, `SELECT state FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, tenant, user).Scan(&old); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if old == state {
			return nil
		}
		// A person's other active memberships say where a change of this one
		// leaves them: the home when they have none.
		var others int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE user_id = ? AND tenant_id <> ? AND tenant_id <> ? AND state = 'active'`, user, DefaultTenantID, tenant).Scan(&others); err != nil {
			return err
		}
		// A suspended administrator is no emergency account: the flag goes with the
		// suspension, in the same statement.
		res, err := q.Exec(ctx, `UPDATE tenant_members SET state = ?, emergency = CASE WHEN ? = 'active' THEN emergency ELSE 0 END
			WHERE tenant_id = ? AND user_id = ?`, state, state, tenant, user)
		if err := oneRow(res, err); err != nil {
			return err
		}
		// A suspension SCIM made is SCIM's to lift; once the membership is active
		// again, a later suspension is whoever makes it.
		if state == MemberActive {
			if _, err := q.Exec(ctx, `UPDATE scim_users SET suspended = 0 WHERE tenant_id = ? AND user_id = ? AND suspended = 1`, tenant, user); err != nil {
				return err
			}
		}
		// What their sessions proved to the tenant goes with a suspension, as
		// with a removal: once reinstated, a session verifies again.
		if state == MemberSuspended {
			if err := dropProofs(ctx, q, user, tenant); err != nil {
				return err
			}
		}
		live, conn, dorm, err := liveFlags(ctx, q, user)
		if err != nil || !live {
			return err
		}
		if state == MemberActive {
			return joinedOrg(ctx, q, tenant, others == 0, conn, dorm)
		}
		return leftOrg(ctx, q, tenant, others == 0, conn, dorm)
	})
}

// RemoveMembership takes a person out of a tenant, with what they held there:
// their places in its spaces and groups (their own personal space stays theirs)
// and the custom roles they held. ErrNotFound when they were not in it, and
// ErrHeirRequired, with nothing changed, when they are the only owner of one of
// its spaces (direct, with no other owner and no group owning it): a space is
// never left without an owner. Handing the space on, and the plan that asks
// for it, are PR 8's. The caller drops the person's cached session and space
// list after the commit (auth.Service.RemoveMember does).
func RemoveMembership(ctx context.Context, q Q, tenant, user string) error {
	return RemoveMembershipKeeping(ctx, q, tenant, user, false)
}

// ErrLastAdmin refuses a change that would leave a tenant with no active
// administrator.
var ErrLastAdmin = errors.New("store: a tenant keeps at least one active administrator")

// keepAnAdmin is the last-administrator check (the administrators that count are enabled accounts) of a change that takes the
// person's administration of the tenant away. It runs in the transaction of
// the change, after the tenant's lock (lockTenantRow), so that two changes
// that each leave the other administrator in place cannot both succeed: the
// second counts what the first committed.
func keepAnAdmin(ctx context.Context, q Q, tenant, user string) error {
	if err := lockTenantRow(ctx, q, tenant); err != nil {
		return err
	}
	var others int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.tenant_id = ? AND m.role = 'admin' AND m.state = 'active' AND m.user_id <> ?`, tenant, user).Scan(&others); err != nil {
		return err
	}
	if others == 0 {
		return ErrLastAdmin
	}
	return nil
}

// MembershipChange is a change of one membership: a role (a role a person
// gave: its source is cleared), a state, or both.
type MembershipChange struct {
	Role  *string
	State *string
	// KeepAdmin refuses (ErrLastAdmin) a change that would leave the tenant
	// with no active administrator, counted in the same transaction as the
	// write under the tenant's lock.
	KeepAdmin bool
	// By is the caller, when the change is theirs to make: it is ErrOutranked
	// unless they hold every key the person holds in the tenant, and, for a
	// role, every key of the role being given (docs/design/custom-roles.md,
	// 2.4). Checked in the same transaction, after the tenant's lock. Nil for a
	// change nobody asked for.
	By *authz.Subject
}

// ChangeMembership makes a MembershipChange atomically.
func ChangeMembership(ctx context.Context, q Q, tenant, user string, ch MembershipChange) error {
	if tenant == DefaultTenantID {
		return ErrDefaultTenantMembership
	}
	return atomically(ctx, q, func(q Q) error {
		if err := lockHomeFor(ctx, q, user); err != nil {
			return err
		}
		// The tenant's lock is taken for every change: the last administrator and the last
		// emergency account are counted after it.
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		m, err := GetMembership(ctx, q, tenant, user)
		if err != nil {
			return err
		}
		if ch.By != nil {
			if ch.Role != nil && !ch.By.CoversRole(tenant, *ch.Role) {
				return ErrOutranked
			}
			if err := CoverMember(ctx, q, *ch.By, tenant, user); err != nil {
				return err
			}
		}
		newRole, newState := m.Role, m.State
		if ch.Role != nil {
			newRole = *ch.Role
		}
		if ch.State != nil {
			newState = *ch.State
		}
		if m.Emergency && (!IsAdminRole(newRole) || newState != MemberActive) {
			if err := keepEmergency(ctx, q, tenant, m); err != nil {
				return err
			}
		}
		if ch.KeepAdmin && IsAdminRole(m.Role) && m.State == MemberActive && (!IsAdminRole(newRole) || newState != MemberActive) {
			if err := keepAnAdmin(ctx, q, tenant, user); err != nil {
				return err
			}
		}
		if ch.Role != nil {
			if err := SetMembershipRole(ctx, q, tenant, user, *ch.Role, ""); err != nil {
				return err
			}
		}
		if ch.State != nil && *ch.State != m.State {
			if err := SetMembershipState(ctx, q, tenant, user, *ch.State); err != nil {
				return err
			}
		}
		return nil
	})
}

// RemoveMembershipKeeping is RemoveMembership, refusing with ErrLastAdmin
// (when keepAdmin) to take the tenant's last active administrator out.
func RemoveMembershipKeeping(ctx context.Context, q Q, tenant, user string, keepAdmin bool) error {
	_, err := RemoveMembershipFull(ctx, q, tenant, user, keepAdmin, time.Now())
	return err
}

// Removed is what taking a person out of a tenant ended besides their
// places: the tokens (revoked) and the OAuth grants (deleted) bound to the
// tenant, by id, for the caller to tell the caches that hold them.
type Removed struct {
	Tokens, Grants []string
	// Devices are the sign-ins of apps that were for the organisation only.
	Devices []AppDevice
}

// soleOwnedSQL selects, for the person ? (twice) and the tenant ?, the ids of
// the tenant's shared spaces the person owns and nobody else does: owners are
// counted through groups (a person of a group that owns the space is an owner
// of it), and another owner is a live, enabled person other than them. It
// starts from the person's own rows (their spaces and their groups), so it
// costs what they hold, not the size of the tenant.
const soleOwnedSQL = `SELECT c.space_id FROM (
		SELECT m.space_id FROM space_members m WHERE m.user_id = ? AND m.role = 'owner'
		UNION
		SELECT g.space_id FROM group_members gm JOIN space_groups g ON g.group_id = gm.group_id AND g.role = 'owner' WHERE gm.user_id = ?
	) c JOIN spaces s ON s.id = c.space_id AND s.tenant_id = ? AND s.personal_of IS NULL
	WHERE NOT EXISTS (SELECT 1 FROM space_members o JOIN users ou ON ou.id = o.user_id AND ou.deleted_at IS NULL AND ou.disabled = 0
			WHERE o.space_id = c.space_id AND o.role = 'owner' AND o.user_id <> ?)
	AND NOT EXISTS (SELECT 1 FROM space_groups sg JOIN group_members og ON og.group_id = sg.group_id JOIN users gu ON gu.id = og.user_id AND gu.deleted_at IS NULL AND gu.disabled = 0
			WHERE sg.space_id = c.space_id AND sg.role = 'owner' AND og.user_id <> ?)
	ORDER BY c.space_id`

// SoleOwnedSpaces lists the shared spaces of the tenant that the person owns
// alone (see soleOwnedSQL).
func SoleOwnedSpaces(ctx context.Context, q Q, tenant, user string) ([]string, error) {
	return strCol(ctx, q, soleOwnedSQL, user, user, tenant, user, user)
}

// RemoveMembershipFull is RemoveMembershipKeeping that says what it ended
// (Removed). In one transaction it takes, in this order: the lock of every
// space the person owns alone (LockSpace, in id order, before any usage row:
// the order the space paths take), the personal home's usage row, the tenant's
// when keepAdmin. The sole-owner check is made under those locks, so a
// concurrent change of a space's owners (which holds the same lock) cannot slip
// through: a space that turns out to be theirs alone and was not locked yet
// refuses the removal as well (ErrHeirRequired: asked again, it is locked).
func RemoveMembershipFull(ctx context.Context, q Q, tenant, user string, keepAdmin bool, now time.Time, by ...authz.Subject) (Removed, error) {
	return removeMembership(ctx, q, tenant, user, "", keepAdmin, now, by...)
}

// removeMembership is RemoveMembershipFull, and with into (the organization the
// tenant is merged into) MergedMemberGone.
func removeMembership(ctx context.Context, q Q, tenant, user, into string, keepAdmin bool, now time.Time, by ...authz.Subject) (Removed, error) {
	var out Removed
	if tenant == DefaultTenantID {
		return out, ErrDefaultTenantMembership
	}
	err := atomically(ctx, q, func(q Q) error {
		out = Removed{}
		locked := map[string]bool{}
		// The spaces they own, alone or with others, are locked first (in id
		// order): another owner leaving or being made at the same time holds the
		// same lock, so the check below sees what it did and it sees ours.
		shared, err := strCol(ctx, q, `SELECT c.space_id FROM (
				SELECT m.space_id FROM space_members m WHERE m.user_id = ? AND m.role = 'owner'
				UNION
				SELECT g.space_id FROM group_members gm JOIN space_groups g ON g.group_id = gm.group_id AND g.role = 'owner' WHERE gm.user_id = ?
			) c JOIN spaces s ON s.id = c.space_id AND s.tenant_id = ? AND s.personal_of IS NULL ORDER BY c.space_id`, user, user, tenant)
		if err != nil {
			return err
		}
		for _, id := range shared {
			if locked[id] {
				continue
			}
			if err := LockSpace(ctx, q, id); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			locked[id] = true
		}
		if err := lockHomeFor(ctx, q, user); err != nil {
			return err
		}
		// The tenant's lock is taken whoever acts: the last administrator and the
		// last emergency account are counted after it.
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		m, err := GetMembership(ctx, q, tenant, user)
		if err != nil {
			return err
		}
		// An administrator who is outranked by the person does not remove them (2.4).
		if len(by) > 0 {
			if err := CoverMember(ctx, q, by[0], tenant, user); err != nil {
				return err
			}
		}
		if err := keepEmergency(ctx, q, tenant, m); err != nil {
			return err
		}
		if keepAdmin && IsAdminRole(m.Role) && m.State == MemberActive {
			if err := keepAnAdmin(ctx, q, tenant, user); err != nil {
				return err
			}
		}
		sole, err := SoleOwnedSpaces(ctx, q, tenant, user)
		if err != nil {
			return err
		}
		if len(sole) > 0 {
			return ErrHeirRequired
		}
		res, err := q.Exec(ctx, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, tenant, user)
		if err := oneRow(res, err); err != nil {
			return err
		}
		// A person who was deleted is no longer counted in the tenant (their
		// deletion took them out of it), and a suspended member never was; a
		// person whose last active membership this was is back among the home's
		// people.
		if live, conn, dorm, err := liveFlags(ctx, q, user); err != nil {
			return err
		} else if live && m.State == MemberActive {
			c, err := countedIn(ctx, q, user)
			if err != nil {
				return err
			}
			if err := leftOrg(ctx, q, tenant, c.home, conn, dorm); err != nil {
				return err
			}
		}
		// Their row of usage in the tenant goes when no space is counted on it (a
		// space they shared the ownership of is moved by the recount).
		if _, err := q.Exec(ctx, `DELETE FROM usage WHERE kind = 'user' AND id = ? AND tenant_id = ? AND spaces = 0`, user, tenant); err != nil {
			return err
		}
		if _, err = q.Exec(ctx, `DELETE FROM space_members WHERE user_id = ? AND space_id IN (SELECT id FROM spaces WHERE tenant_id = ? AND personal_of IS NULL)`, user, tenant); err != nil {
			return err
		}
		if _, err = q.Exec(ctx, `DELETE FROM group_members WHERE user_id = ? AND group_id IN (SELECT id FROM groups WHERE tenant_id = ?)`, user, tenant); err != nil {
			return err
		}
		// Their name comes off its pages, and what they opened by a link stops working with the place; a link they still have opens it again, as for any outsider.
		if err := dropSharesIn(ctx, q, tenant, user); err != nil {
			return err
		}
		if err := dropOpenedIn(ctx, q, tenant, user); err != nil {
			return err
		}
		// What their sessions proved to the tenant: a membership made again
		// starts with no proof.
		if err := dropProofs(ctx, q, user, tenant); err != nil {
			return err
		}
		// What an identity provider's client kept of them (its externalId) goes with the place.
		if _, err := q.Exec(ctx, `DELETE FROM scim_users WHERE tenant_id = ? AND user_id = ?`, tenant, user); err != nil {
			return err
		}
		// A domain's automatic join does not put them back at their next sign-in.
		if _, err := q.Exec(ctx, `INSERT INTO join_declined(user_id, tenant_id, at) VALUES (?, ?, ?) ON CONFLICT (user_id, tenant_id) DO NOTHING`, user, tenant, ms(now)); err != nil {
			return err
		}
		// Their tokens and OAuth grants bound to the tenant end with it, with the
		// spaces the person's other credentials still name there.
		if out.Tokens, err = strCol(ctx, q, `SELECT id FROM api_tokens WHERE user_id = ? AND tenant_id = ? AND revoked = 0`, user, tenant); err != nil {
			return err
		}
		if out.Grants, err = strCol(ctx, q, `SELECT id FROM oauth_grants WHERE user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
			return err
		}
		// What becomes of the copies devices keep of its spaces: they are released, but
		// for somebody a merge took to another organization with the spaces.
		reason, copies := CredLeft, CopiesRelease
		if into != "" {
			reason = CredMerged
			if _, err := GetMembership(ctx, q, into, user); err == nil {
				copies = CopiesKeep
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
		} else if err := setLost(ctx, q, tenant, user, now); err != nil {
			return err
		}
		if err := endTokens(ctx, q, now, reason, copies, `user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
			return err
		}
		if err := raiseEnds(ctx, q, now, reason, copies, `user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
			return err
		}
		if len(out.Grants) > 0 {
			if _, err := q.Exec(ctx, `DELETE FROM oauth_grants WHERE user_id = ? AND tenant_id = ?`, user, tenant); err != nil {
				return err
			}
		}
		if _, err := q.Exec(ctx, `DELETE FROM api_token_spaces WHERE token_id IN (SELECT id FROM api_tokens WHERE user_id = ?)
			AND EXISTS (SELECT 1 FROM spaces s WHERE s.id = api_token_spaces.space_id AND s.tenant_id = ?)`, user, tenant); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM oauth_grant_spaces WHERE grant_id IN (SELECT id FROM oauth_grants WHERE user_id = ?)
			AND EXISTS (SELECT 1 FROM spaces s WHERE s.id = oauth_grant_spaces.space_id AND s.tenant_id = ?)`, user, tenant); err != nil {
			return err
		}
		// Their custom roles of the tenant: held in it, or by a role of it. (A space role is held through the
		// space_members row, deleted above.)
		_, err = q.Exec(ctx, `DELETE FROM role_grants WHERE subject_kind = 'user' AND subject_id = ? AND (tenant_id = ?
			OR tenant_id = '' AND role_id IN (SELECT id FROM roles WHERE tenant_id = ?))`, user, tenant, tenant)
		return err
	})
	return out, err
}

// MembershipMismatches lists the memberships whose name key differs from their
// account's: the name key is the one thing the account and the membership both
// hold. Any left apart is a bug.
func MembershipMismatches(ctx context.Context, q Q) ([]string, error) {
	return strCol(ctx, q, `SELECT m.user_id FROM tenant_members m JOIN users u ON u.id = m.user_id
		WHERE m.name_key <> u.name_key ORDER BY m.user_id`)
}

// LinksWithoutMembership lists the links of people to a tenant's spaces and
// groups, and the custom roles they hold there, whose person has no membership
// in that tenant: every space_members, group_members and role_grants row has
// one, unless the tenant is the default, whose people are all in it, or the
// person administers the server (a takeover makes one a member of a space of
// any tenant). Each row is "table person tenant". Any is a bug.
func LinksWithoutMembership(ctx context.Context, q Q) ([]string, error) {
	return strCol(ctx, q, `SELECT 'space_members ' || x.user_id || ' ' || x.tenant_id FROM (
			SELECT m.user_id, s.tenant_id FROM space_members m JOIN spaces s ON s.id = m.space_id
			UNION SELECT m.user_id, g.tenant_id FROM group_members m JOIN groups g ON g.id = m.group_id
		) x WHERE x.tenant_id <> ? AND NOT EXISTS (SELECT 1 FROM tenant_members t WHERE t.tenant_id = x.tenant_id AND t.user_id = x.user_id)
		AND NOT EXISTS (SELECT 1 FROM users a WHERE a.id = x.user_id AND `+siteAdminSQL("a")+`)
		UNION ALL
		SELECT 'role_grants ' || g.subject_id || ' ' || g.tenant_id FROM role_grants g
		WHERE g.subject_kind = 'user' AND g.tenant_id <> '' AND g.tenant_id <> ?
		AND NOT EXISTS (SELECT 1 FROM tenant_members t WHERE t.tenant_id = g.tenant_id AND t.user_id = g.subject_id)
		ORDER BY 1`, DefaultTenantID, DefaultTenantID)
}

// HomeRoleIsImplicit reports whether a role is the one a person has in the
// tenant without a row: only in the default tenant, where everyone is a member
// and an administrator of the server an administrator. Any other role there
// (a viewer, an administrator who is not one of the server) has a row, and so
// does every role of any other tenant.
func HomeRoleIsImplicit(tenant, role string, siteAdmin bool) bool {
	if tenant != DefaultTenantID {
		return false
	}
	if siteAdmin {
		return role == "admin"
	}
	return role == "member"
}

// homePersonSQL is the condition that the account of the users row u (its
// alias) belongs to the personal home as an account's tenant did before 3.7: it
// is in no organisation (of any state: a suspended membership is still the
// organisation's person), or it administers the server. The home is where
// everyone's account lives, but it admits to its own spaces and groups only
// these people; a person of an organisation is reached through it.
func homePersonSQL(u string) string {
	return `(` + siteAdminSQL(u) + ` OR NOT EXISTS (SELECT 1 FROM tenant_members hm WHERE hm.user_id = ` + u + `.id AND hm.tenant_id <> '` + DefaultTenantID + `'))`
}

// inTenantSQL is the condition that the person of the users row u (its alias)
// is in the tenant of the column tenantCol, for the statements that link a
// person to a tenant's group (a link is made only by joining on it, so nothing
// the caller checked can be got round): an active membership there, or, in the
// default tenant, being a person of the personal home (homePersonSQL).
func inTenantSQL(u, tenantCol string) string {
	return `((` + tenantCol + ` = '` + DefaultTenantID + `' AND ` + homePersonSQL(u) + `)
		OR EXISTS (SELECT 1 FROM tenant_members tm WHERE tm.tenant_id = ` + tenantCol + ` AND tm.user_id = ` + u + `.id AND tm.state = 'active'))`
}

// inSpaceTenantSQL is inTenantSQL for a person linked to the space of the row s
// (its alias): the same, except that a personal space, which lives in the
// default tenant, is shared only with people who share an active organisation
// with its owner (docs/api.md, "Data isolation, updated"), or, when neither is
// in one, with another person of the home. The owner and the server's
// administrators are exempt.
func inSpaceTenantSQL(u, s string) string {
	owner := s + `.personal_of`
	return `((` + s + `.personal_of IS NULL AND ` + inTenantSQL(u, s+`.tenant_id`) + `)
		OR (` + s + `.tenant_id <> '` + DefaultTenantID + `' AND ` + inTenantSQL(u, s+`.tenant_id`) + `)
		OR (` + s + `.personal_of IS NOT NULL AND ` + s + `.tenant_id = '` + DefaultTenantID + `' AND (` + u + `.id = ` + owner + ` OR ` + siteAdminSQL(u) + `
			OR EXISTS (SELECT 1 FROM tenant_members ua JOIN tenant_members oa ON oa.tenant_id = ua.tenant_id
				WHERE ua.user_id = ` + u + `.id AND oa.user_id = ` + owner + ` AND ua.state = 'active' AND oa.state = 'active' AND ua.tenant_id <> '` + DefaultTenantID + `')
			OR (` + homePersonSQL(u) + ` AND NOT EXISTS (SELECT 1 FROM tenant_members om WHERE om.user_id = ` + owner + ` AND om.tenant_id <> '` + DefaultTenantID + `')))))`
}

// CountHomePeople is how many people the personal home has: the live accounts
// in no organisation (no active membership of one). The home's cap, quota.people,
// bounds these only; an organisation is bounded by its own. It is the home's
// counter (the default tenant's people, kept by the statements that make, delete,
// restore and purge an account and by those that add, remove and suspend a
// membership, and corrected by the recount), one row read: it holds under the
// row's lock for the transaction that made an account.
func CountHomePeople(ctx context.Context, q Q) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT people FROM usage WHERE kind = 'tenant' AND id = ? AND tenant_id = ?`, DefaultTenantID, DefaultTenantID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// ActiveMember reports whether a live person is in a tenant: an active
// membership there, or the default tenant, which everyone is in.
func ActiveMember(ctx context.Context, q Q, tenant, user string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND `+inTenantSQL("u", "CAST(? AS TEXT)"), user, tenant, tenant).Scan(&n)
	return n > 0, err
}

// MembershipsOf is the memberships of a person as authz.SubjectOf takes them:
// the rows ms (ListMemberships), and the personal home's, from the role the
// account was read with, when no row says it: the default tenant has none for a
// person who is a member there (or an administrator of the server). ms may be
// nil for a caller that did not read them: the home's is then all there is.
func MembershipsOf(u User, ms []Membership) []authz.Membership {
	out := make([]authz.Membership, 0, len(ms)+1)
	home := false
	for _, m := range ms {
		out = append(out, authz.Membership{Tenant: m.TenantID, Role: m.Role, State: m.State, Emergency: m.Emergency, Joined: m.Joined})
		home = home || m.TenantID == DefaultTenantID
	}
	if !home && u.Role != "" {
		out = append(out, authz.Membership{Tenant: DefaultTenantID, Role: u.Role, State: authz.MemberActive})
	}
	return out
}
