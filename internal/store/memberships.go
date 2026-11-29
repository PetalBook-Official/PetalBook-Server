package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Memberships (3.7): who is in which organisation, with what role. The default
// tenant is the personal home of everyone and has no rows. AddMembership is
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
	// ErrNotMember: the person is not in the tenant.
	ErrNotMember = errors.New("not a member of the tenant")
)

var (
	memberRoles = map[string]bool{"admin": true, "member": true, "viewer": true}
	memberVias  = map[string]bool{ViaInvite: true, ViaOpen: true, ViaDomain: true, ViaRequest: true, ViaSSO: true, ViaCreated: true, ViaAdmin: true}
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

// AddMembership puts a person in an organisation, and says whether it did
// (false: they were in it already, which is no error and changes nothing). It
// refuses the personal home (ErrDefaultTenantMembership), a role or way in that
// does not exist (ErrInvalidMembership), an account or tenant that does not
// exist (ErrNotFound), and a tenant whose active people are the cap's number
// (ErrPeopleLimit).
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
		if err := lockTenantRow(ctx, q, m.Tenant); err != nil {
			return err
		}
		var in int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, m.Tenant, m.User).Scan(&in); err != nil {
			return err
		} else if in > 0 {
			return nil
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
		return nil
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

// MemberQuery picks a page of a tenant's people: Sort (MembersByJoined by
// default), the cursor After the previous page, Limit (50 by default, 200 at
// most), and optionally only one Role or State.
type MemberQuery struct {
	Sort        string
	After       *MemberCursor
	Limit       int
	Role, State string
}

// ListTenantMembers returns one page of the live people of a tenant by keyset over
// the index of its sort, and the cursor of the next page (nil at the end).
func ListTenantMembers(ctx context.Context, q Q, tenant string, f MemberQuery) ([]Membership, *MemberCursor, error) {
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
	args = append(args, limit+1)
	rows, err := q.Query(ctx, `SELECT t.tenant_id, t.user_id, t.role, t.role_source, t.via, t.state, t.emergency, t.joined, t.name_key
		FROM tenant_members t JOIN users u ON u.id = t.user_id AND u.deleted_at IS NULL
		WHERE `+strings.Join(where, ` AND `)+` ORDER BY `+key+`, t.user_id LIMIT ?`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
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

// SetMembershipState suspends a membership or lifts the suspension.
func SetMembershipState(ctx context.Context, q Q, tenant, user, state string) error {
	if state != MemberActive && state != MemberSuspended {
		return fmt.Errorf("%w: no state %q", ErrInvalidMembership, state)
	}
	res, err := q.Exec(ctx, `UPDATE tenant_members SET state = ? WHERE tenant_id = ? AND user_id = ?`, state, tenant, user)
	return oneRow(res, err)
}

// SetEmergency makes an administrator one of the tenant's emergency accounts
// or takes that back. Only an active administrator can be one
// (ErrInvalidMembership), and a tenant has two at most (ErrEmergencyLimit),
// counted in the transaction after the tenant's lock.
func SetEmergency(ctx context.Context, q Q, tenant, user string, on bool) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		m, err := GetMembership(ctx, q, tenant, user)
		if err != nil {
			return err
		}
		if m.Emergency == on {
			return nil
		}
		if on {
			if m.Role != "admin" || m.State != MemberActive {
				return fmt.Errorf("%w: an emergency account is an active administrator", ErrInvalidMembership)
			}
			var n int
			if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND emergency = 1`, tenant).Scan(&n); err != nil {
				return err
			}
			if n >= MaxEmergency {
				return ErrEmergencyLimit
			}
		}
		// Only an active administrator is turned on; the statement itself says
		// so, whatever was read above.
		res, err := q.Exec(ctx, `UPDATE tenant_members SET emergency = ? WHERE tenant_id = ? AND user_id = ?`+
			map[bool]string{true: ` AND role = 'admin' AND state = 'active'`, false: ``}[on], b2i(on), tenant, user)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: an emergency account is an active administrator", ErrInvalidMembership)
		}
		return nil
	})
}

// RemoveMembership takes a person out of a tenant, with the custom roles they
// held there. ErrNotFound when they were not in it.
func RemoveMembership(ctx context.Context, q Q, tenant, user string) error {
	return atomically(ctx, q, func(q Q) error {
		res, err := q.Exec(ctx, `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, tenant, user)
		if err := oneRow(res, err); err != nil {
			return err
		}
		// Their custom roles of the tenant: held in it, by a role of it, or in
		// one of its spaces.
		_, err = q.Exec(ctx, `DELETE FROM role_grants WHERE subject_kind = 'user' AND subject_id = ? AND (tenant_id = ?
			OR tenant_id = '' AND (role_id IN (SELECT id FROM roles WHERE tenant_id = ?)
				OR space_id <> '' AND space_id IN (SELECT id FROM spaces WHERE tenant_id = ?)))`, user, tenant, tenant, tenant)
		return err
	})
}

// MembershipMismatches lists the accounts that live in a tenant other than the
// default and have no active membership there with their role, its source and name key:
// the account's own columns and the membership are written together (until the
// reads move to the memberships), and any left apart is a bug.
func MembershipMismatches(ctx context.Context, q Q) ([]string, error) {
	return strCol(ctx, q, `SELECT u.id FROM users u WHERE u.tenant_id <> ? AND NOT EXISTS (
		SELECT 1 FROM tenant_members m WHERE m.tenant_id = u.tenant_id AND m.user_id = u.id AND m.state = 'active'
		AND m.role = u.role AND m.role_source = u.role_source AND m.name_key = u.name_key) ORDER BY u.id`, DefaultTenantID)
}

// syncMemberRole writes an account's role and its source to its membership in
// the tenant the account is in (a person of the default tenant has none).
func syncMemberRole(ctx context.Context, q Q, user, role, source string) error {
	_, err := q.Exec(ctx, `UPDATE tenant_members SET role = ?, role_source = ?, emergency = CASE WHEN ? = 'admin' THEN emergency ELSE 0 END
		WHERE user_id = ? AND tenant_id = (SELECT tenant_id FROM users WHERE id = ?)`, role, source, role, user, user)
	return err
}
