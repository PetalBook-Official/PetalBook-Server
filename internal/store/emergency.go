package store

import (
	"context"
	"errors"
	"fmt"
	"petalbook.app/server/internal/authz"
)

// Emergency accounts (3.7, docs/api.md "Emergency accounts"). A tenant names
// one or two of its active administrators (tenant_members.emergency) whose
// password and passkey are the way back in while its single sign-on is
// required and fails. Every rule below is checked in the transaction that
// writes, after the tenant's row is locked (lockTenantRow), so that two
// changes that each leave the other's account in place cannot both succeed.
var (
	// ErrLastEmergency: the change would leave a tenant whose signin.ssoOnly is
	// on with no emergency account.
	ErrLastEmergency = errors.New("store: a tenant that requires single sign-on keeps an emergency account")
	// ErrEmergencyRequired: turning signin.ssoOnly on needs an emergency account.
	ErrEmergencyRequired = errors.New("store: single sign-on only needs an emergency account")
	// ErrEmergencyNotReady: an emergency account has a password and a passkey.
	ErrEmergencyNotReady = errors.New("store: an emergency account has a password and a passkey")
)

// ssoOnlyKey is the key of the setting (settings.SigninSSOOnly; the store does
// not import the settings).
const ssoOnlyKey = "signin.ssoOnly"

// SSOOnlyStored says whether the tenant has signin.ssoOnly set to true by any
// layer that can put it in effect for the tenant: its own layer, a rule the
// site holds for it (manual, dated or billing's), or a rule of its plan,
// whether or not it is in effect at this moment. It reads the stored rows,
// never the settings' computation (which a store transaction does not read): a
// rule that is only not in effect yet, or no single sign-on meets, still holds
// an emergency account in place, the stricter reading. The caller holds the
// tenant's lock (a plan's rule is not written under it: a site
// administrator's change of a plan is warned of, never refused, see
// SSOOnlyWithoutEmergency).
func SSOOnlyStored(ctx context.Context, q Q, tenant string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM layered_settings WHERE key = ? AND value = 'true'
		AND (layer_id = ? AND layer IN (?, ?) OR layer = ? AND layer_id IN (SELECT plan_id FROM tenants WHERE id = ? AND plan_id IS NOT NULL))`,
		ssoOnlyKey, tenant, LayeredTenant, LayeredSite, LayeredPlan, tenant).Scan(&n)
	return n > 0, err
}

// UncoveredTenant is an organisation whose ssoOnly is stored with no ready
// emergency account (SSOOnlyUncovered).
type UncoveredTenant struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// SSOOnlyUncovered lists, by slug and at most limit of them, the organisations
// of the plan (plan) or the one organisation (tenant) whose signin.ssoOnly is
// stored on by any layer (as SSOOnlyStored reads it) and that have no ready
// emergency account (an active administrator, enabled, with a password and a
// passkey that presents), and how many there are in all. It is what a site
// administrator's change of a plan, a plan given to a tenant or billing's rules
// warn of: those changes are not refused. One query.
func SSOOnlyUncovered(ctx context.Context, q Q, plan, tenant string, limit int) ([]UncoveredTenant, int, error) {
	scope, arg := `t.plan_id = ?`, plan
	if plan == "" {
		scope, arg = `t.id = ?`, tenant
	}
	rows, err := q.Query(ctx, `SELECT t.id, t.slug, t.name, COUNT(*) OVER () FROM tenants t
		WHERE `+scope+` AND t.id <> ?
		AND EXISTS (SELECT 1 FROM layered_settings l WHERE l.key = ? AND l.value = 'true'
			AND (l.layer_id = t.id AND l.layer IN (?, ?) OR l.layer = ? AND l.layer_id = t.plan_id))
		AND NOT EXISTS (SELECT 1 FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
			WHERE m.tenant_id = t.id AND m.emergency = 1 AND m.role = 'admin' AND m.state = 'active'
			AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = u.id)
			AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = u.id AND k.unpresented = 0))
		ORDER BY t.slug LIMIT ?`, arg, DefaultTenantID, ssoOnlyKey, LayeredTenant, LayeredSite, LayeredPlan, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out, n := []UncoveredTenant{}, 0
	for rows.Next() {
		var u UncoveredTenant
		if err := rows.Scan(&u.ID, &u.Slug, &u.Name, &n); err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, n, rows.Err()
}

// LastReadyEmergencyOf lists the organisations, by slug, of which the person is
// the only ready emergency account (an active administrator, enabled, with a
// password and a passkey that presents) while their signin.ssoOnly is stored on
// by any layer: those left without a usable one if the person stops being ready.
// One query over the person's memberships.
func LastReadyEmergencyOf(ctx context.Context, q Q, user string) ([]UncoveredTenant, error) {
	return readyEmergencyOf(ctx, q, user, true)
}

// ReadyEmergencyOf is LastReadyEmergencyOf with the other ready emergency
// accounts left out of the question: every organisation of which the person is
// a ready emergency account while its signin.ssoOnly is stored on. A change that
// may end the person's readiness reads it before, and asks each of them again
// after (ReadyEmergencyCount): whether another was ready is only known then.
func ReadyEmergencyOf(ctx context.Context, q Q, user string) ([]UncoveredTenant, error) {
	return readyEmergencyOf(ctx, q, user, false)
}

// readyEmergencyOf is the query of both. It takes no Scope: one person by id,
// given, read for that person's own account (their page, a change to it) or by
// its site administrator.
func readyEmergencyOf(ctx context.Context, q Q, user string, last bool) ([]UncoveredTenant, error) {
	others := ``
	if last {
		others = `AND NOT EXISTS (SELECT 1 FROM tenant_members o JOIN users ou ON ou.id = o.user_id AND ou.deleted_at IS NULL AND ou.disabled = 0
			WHERE o.tenant_id = t.id AND o.user_id <> m.user_id AND o.emergency = 1 AND o.role = 'admin' AND o.state = 'active'
			AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = ou.id)
			AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = ou.id AND k.unpresented = 0))`
	}
	rows, err := q.Query(ctx, `SELECT t.id, t.slug, t.name FROM tenant_members m JOIN tenants t ON t.id = m.tenant_id
		JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.user_id = ? AND m.emergency = 1 AND m.role = 'admin' AND m.state = 'active'
		AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = u.id)
		AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = u.id AND k.unpresented = 0)
		AND EXISTS (SELECT 1 FROM layered_settings l WHERE l.key = ? AND l.value = 'true'
			AND (l.layer_id = t.id AND l.layer IN (?, ?) OR l.layer = ? AND l.layer_id = t.plan_id))
		`+others+`
		ORDER BY t.slug`, user, ssoOnlyKey, LayeredTenant, LayeredSite, LayeredPlan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UncoveredTenant{}
	for rows.Next() {
		var u UncoveredTenant
		if err := rows.Scan(&u.ID, &u.Slug, &u.Name); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// otherEmergency counts the tenant's emergency accounts other than except that
// can be used: an active administrator whose account is live and enabled.
func otherEmergency(ctx context.Context, q Q, tenant, except string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.tenant_id = ? AND m.emergency = 1 AND m.role = 'admin' AND m.state = 'active' AND m.user_id <> ?`, tenant, except).Scan(&n)
	return n, err
}

// keepEmergency refuses (ErrLastEmergency) taking an emergency account out of
// use (unmarking, demoting, suspending, removing it) when the tenant's
// signin.ssoOnly is stored and no other emergency account would be left. The
// tenant's lock is held, and m is the membership as it is now.
func keepEmergency(ctx context.Context, q Q, tenant string, m Membership) error {
	if !m.Emergency {
		return nil
	}
	on, err := SSOOnlyStored(ctx, q, tenant)
	if err != nil || !on {
		return err
	}
	if n, err := otherEmergency(ctx, q, tenant, m.UserID); err != nil {
		return err
	} else if n == 0 {
		return ErrLastEmergency
	}
	return nil
}

// IsLastEmergency says whether taking the member out of use would leave the
// tenant, whose ssoOnly is stored, with no emergency account: the plan of a
// removal asks it without a lock (the change itself checks again under it).
func IsLastEmergency(ctx context.Context, q Q, tenant string, m Membership) (bool, error) {
	if !m.Emergency {
		return false, nil
	}
	on, err := SSOOnlyStored(ctx, q, tenant)
	if err != nil || !on {
		return false, err
	}
	n, err := otherEmergency(ctx, q, tenant, m.UserID)
	return n == 0, err
}

// KeepEmergencyOf is keepEmergency for a change made in the transaction q of
// someone else's writing (a role the identity provider takes back): it takes
// the tenant's lock first and reads the membership.
func KeepEmergencyOf(ctx context.Context, q Q, tenant, user string) error {
	if err := lockTenantRow(ctx, q, tenant); err != nil {
		return err
	}
	m, err := GetMembership(ctx, q, tenant, user)
	if errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return keepEmergency(ctx, q, tenant, m)
}

// RequireEmergency is the check of turning signin.ssoOnly on for the tenant:
// at least one usable emergency account (ErrEmergencyRequired). It takes the
// tenant's lock, and is called inside the transaction that writes the setting.
func RequireEmergency(ctx context.Context, q Q, tenant string) error {
	if err := lockTenantRow(ctx, q, tenant); err != nil {
		return err
	}
	if n, err := otherEmergency(ctx, q, tenant, ""); err != nil {
		return err
	} else if n == 0 {
		return ErrEmergencyRequired
	}
	return nil
}

// EmergencyReady says whether the person can use an emergency account now: an
// enabled account with a password and a passkey that presents (not one added
// without presenting another, decision 4 of 3.7 PR 6).
func EmergencyReady(ctx context.Context, q Q, user string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND u.disabled = 0
		AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = u.id)
		AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = u.id AND k.unpresented = 0)`, user).Scan(&n)
	return n == 1, err
}

// ReadyEmergencyCount is how many of the tenant's emergency accounts can be used
// now (EmergencyReady, as an active administrator).
func ReadyEmergencyCount(ctx context.Context, q Q, tenant string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members m JOIN users u ON u.id = m.user_id AND u.deleted_at IS NULL AND u.disabled = 0
		WHERE m.tenant_id = ? AND m.emergency = 1 AND m.role = 'admin' AND m.state = 'active'
		AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = u.id)
		AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = u.id AND k.unpresented = 0)`, tenant).Scan(&n)
	return n, err
}

// markEmergencyReady sets Ready on the administrators among the rows, in one
// query over their ids.
func markEmergencyReady(ctx context.Context, q Q, rows []MemberRow) error {
	var ids []any
	at := map[string][]int{}
	marks := ""
	for i, r := range rows {
		if r.Role != "admin" || r.State != MemberActive || r.Disabled {
			continue
		}
		ids = append(ids, r.UserID)
		at[r.UserID] = append(at[r.UserID], i)
		if marks != "" {
			marks += ", "
		}
		marks += "?"
	}
	if len(ids) == 0 {
		return nil
	}
	ready, err := q.Query(ctx, `SELECT u.id FROM users u WHERE u.id IN (`+marks+`) AND u.deleted_at IS NULL AND u.disabled = 0
		AND EXISTS (SELECT 1 FROM passwords p WHERE p.user_id = u.id)
		AND EXISTS (SELECT 1 FROM passkeys k WHERE k.user_id = u.id AND k.unpresented = 0)`, ids...)
	if err != nil {
		return err
	}
	defer ready.Close()
	for ready.Next() {
		var id string
		if err := ready.Scan(&id); err != nil {
			return err
		}
		for _, i := range at[id] {
			rows[i].Ready = true
		}
	}
	return ready.Err()
}

// EmergencyCount is how many emergency accounts the tenant has designated.
func EmergencyCount(ctx context.Context, q Q, tenant string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM tenant_members WHERE tenant_id = ? AND emergency = 1`, tenant).Scan(&n)
	return n, err
}

// SetEmergency makes an administrator one of the tenant's emergency accounts
// or takes that back. Only an active administrator can be one
// (ErrInvalidMembership), with a password and a passkey (ErrEmergencyNotReady),
// and a tenant has two at most (ErrEmergencyLimit); taking the last one back
// while the tenant's signin.ssoOnly is stored is ErrLastEmergency. All of it
// is counted in the transaction after the tenant's lock.
func SetEmergency(ctx context.Context, q Q, tenant, user string, on bool, by ...authz.Subject) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockTenantRow(ctx, q, tenant); err != nil {
			return err
		}
		m, err := GetMembership(ctx, q, tenant, user)
		if err != nil {
			return err
		}
		// An emergency account is an administrator's: not set or cleared by someone who holds less (2.4).
		if len(by) > 0 {
			if err := CoverMember(ctx, q, by[0], tenant, user); err != nil {
				return err
			}
		}
		if m.Emergency == on {
			return nil
		}
		if !on {
			if err := keepEmergency(ctx, q, tenant, m); err != nil {
				return err
			}
			_, err := q.Exec(ctx, `UPDATE tenant_members SET emergency = 0 WHERE tenant_id = ? AND user_id = ?`, tenant, user)
			return err
		}
		if m.Role != "admin" || m.State != MemberActive {
			return fmt.Errorf("%w: an emergency account is an active administrator", ErrInvalidMembership)
		}
		if ok, err := EmergencyReady(ctx, q, user); err != nil {
			return err
		} else if !ok {
			return ErrEmergencyNotReady
		}
		n, err := EmergencyCount(ctx, q, tenant)
		if err != nil {
			return err
		}
		if n >= MaxEmergency {
			return ErrEmergencyLimit
		}
		// Only an active administrator is turned on; the statement itself says
		// so, whatever was read above.
		res, err := q.Exec(ctx, `UPDATE tenant_members SET emergency = 1 WHERE tenant_id = ? AND user_id = ? AND role = 'admin' AND state = 'active'`, tenant, user)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: an emergency account is an active administrator", ErrInvalidMembership)
		}
		return nil
	})
}
