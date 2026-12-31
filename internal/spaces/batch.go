package spaces

import (
	"context"
	"errors"
	"fmt"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/settings"
	"strings"

	"petalbook.app/server/internal/store"
)

// Batches of people by file (docs/api.md, "Adding people in batches"): a row
// names a person by username or address, in the tenant of what they are added
// to. A batch is checked row by row first (dryRun) and applied by the same
// call without it; every row gets its own result, a refused row never stops
// the others.

// MaxBatchRows is the most rows a batch holds.
const MaxBatchRows = 1000

// batchChunk is how many rows one transaction takes: the unit of the cost.
const batchChunk = 200

// What a row's result says. Only BatchOK rows change anything.
const (
	BatchOK          = "ok"
	BatchNotFound    = "not_found"
	BatchOtherTenant = "other_tenant"
	BatchAlready     = "already_member"
	BatchInvalid     = "invalid"
	BatchDuplicate   = "duplicate"
	BatchForbidden   = "forbidden"
	// BatchDisabled: a disabled account of the tenant, which nobody may add and
	// whose address is never invited (it still holds it).
	BatchDisabled = "disabled"
	// The rows of a space of the personal home (inviteBatch).
	BatchInvited        = "invited"
	BatchAlreadyInvited = "already_invited"
	BatchBlocked        = "blocked_person"
	BatchFailed         = "failed"
)

// hideOutside is what a batch that is not the tenant administrator's tells of a
// row: a person of another tenant, and a disabled one of the tenant, are
// "not_found", as the single add tells them, so that a space owner cannot
// learn which usernames and addresses the site has.
func hideOutside(status string) string {
	if status == BatchOtherTenant || status == BatchDisabled {
		return BatchNotFound
	}
	return status
}

// BatchRow is one line of a batch: who (a username or an address) and in which role.
type BatchRow struct {
	Key  string
	Role string
	// Address is Key read as an email address, the zero value for one that is
	// none or that this server does not take (a space batch only).
	Address Address
}

// BatchResult is what became of one row (Row counts from 1).
type BatchResult struct {
	Row      int
	Key      string
	Role     string
	Status   string
	UserID   string
	Username string
	Name     string
	// Detail says why a row failed, and Code is the error code of that, in the
	// batch of a space of the personal home.
	Detail, Code string
}

// Resolved is a row's key looked up: Hit is set for a person of the tenant;
// Status is BatchOK for one, otherwise why not.
type Resolved struct {
	Hit    *store.PersonHit
	Status string
	named  string // the id of whoever has the username, in any state; "" for an address
}

// personKey is what a row asked: a username or the key of an address.
type personKey struct{ Username, Email string }

// ResolveKeys looks the keys up (a key with an @ is an address, any other a
// username, which may be written with one @ before it) among the people of tenant: one statement per 200 keys of each
// kind. A person of another tenant is "other_tenant", a disabled one of the
// tenant "disabled" (nobody can be added who cannot sign in; hideOutside makes
// both "not_found" for a space or group batch), a key that is
// neither a username nor an address is "invalid". A key that repeats an
// earlier one that named the same person is "duplicate". An address finds
// only the person who holds it (store.PersonHit.Held): what the row gives must
// not go to somebody who only typed the address, and nobody is told who did.
func ResolveKeys(ctx context.Context, q store.Q, tenant string, keys []string) ([]Resolved, error) {
	return ResolveShownKeys(ctx, q, tenant, keys, nil)
}

// ResolveShownKeys is ResolveKeys for a caller who is shown only some addresses
// of the tenant's people: shown says whether the address (its key) is one of
// them, given the person's primary one ("" when it is another). An address that
// is not is "not_found", as one nobody has: no row tells whose it is. nil shows all.
func ResolveShownKeys(ctx context.Context, q store.Q, tenant string, keys []string, shown func(primary, email string) bool) ([]Resolved, error) {
	out, _, err := lookUp(ctx, q, tenant, keys, shown)
	if err != nil {
		return nil, err
	}
	markDuplicates(out)
	return out, nil
}

// markDuplicates makes a row that names the person of an earlier one "duplicate". A
// row that is to say nothing of its person is taken out before (resolveRows).
func markDuplicates(out []Resolved) {
	seen := map[string]bool{}
	for i, r := range out {
		switch {
		case r.Status != BatchOK:
		case seen[r.Hit.ID]:
			out[i] = Resolved{Status: BatchDuplicate}
		default:
			seen[r.Hit.ID] = true
		}
	}
}

// lookUp is ResolveKeys before duplicates are looked for, with what each row asked
// (the zero value for an invalid one). shown is ResolveShownKeys's.
func lookUp(ctx context.Context, q store.Q, tenant string, keys []string, shown func(primary, email string) bool) ([]Resolved, []personKey, error) {
	out := make([]Resolved, len(keys))
	var names, emails []string
	asked := make([]personKey, len(keys))
	for i, k := range keys {
		k = strings.TrimSpace(k)
		switch {
		case k == "" || len(k) > 254:
			out[i].Status = BatchInvalid
		case strings.Contains(strings.TrimPrefix(k, "@"), "@"):
			key, ok := store.EmailKey(k)
			if !ok {
				out[i].Status = BatchInvalid
				continue
			}
			asked[i] = personKey{Email: key}
			emails = append(emails, key)
		default:
			asked[i] = personKey{Username: asciiLower(strings.TrimPrefix(k, "@"))}
			names = append(names, asked[i].Username)
		}
	}
	byName, byMail, err := store.FindPeople(ctx, q, tenant, names, emails)
	if err != nil {
		return nil, nil, err
	}
	for i := range keys {
		if out[i].Status != "" {
			continue
		}
		var h store.PersonHit
		var ok bool
		if asked[i].Email != "" {
			h, ok = byMail[asked[i].Email]
			ok = ok && h.Held
			if ok && shown != nil {
				primary := ""
				if h.Primary {
					primary = asked[i].Email
				}
				ok = shown(primary, asked[i].Email)
			}
		} else {
			h, ok = byName[asked[i].Username]
			out[i].named = h.ID
		}
		switch {
		case !ok:
			out[i].Status = BatchNotFound
		case !h.InTenant():
			out[i].Status = BatchOtherTenant
		case h.Disabled:
			out[i].Status = BatchDisabled
		default:
			out[i].Hit, out[i].Status = &h, BatchOK
		}
	}
	return out, asked, nil
}

// AddMembersBatch adds the people the rows name to the space. With dry it
// only checks: the results are the ones the same call would give, and
// nothing is written. It costs one lookup per 200 rows for the people, one
// for who is a member already, and one insert by key per added person, in
// one transaction per 200 rows (under the space lock like a single add).
// Another tenant's person and a disabled one are "not_found" (hideOutside).
// In a space of the personal home a member invites (inviteBatch): budget pays
// for the new people, and invited are the invitations of addresses it wrote. In an
// organisation's space an address finds the colleague who is shown with it.
func (m *Manager) AddMembersBatch(ctx context.Context, h *Handle, actorID string, rows []BatchRow, dry bool, budget Budget) (results []BatchResult, invited []store.ShareInvite, err error) {
	if err := m.needMembers(h); err != nil {
		return nil, nil, err
	}
	if h.Info.Personal {
		return nil, nil, ErrPersonal
	}
	if len(rows) < 1 || len(rows) > MaxBatchRows {
		return nil, nil, fmt.Errorf("%w: a batch holds 1 to %d rows", ErrInvalid, MaxBatchRows)
	}
	tenants, err := store.SpaceTenants(ctx, m.opt.Store.Q(), []string{h.Info.ID})
	if err != nil {
		return nil, nil, err
	}
	tenant, ok := tenants[h.Info.ID]
	if !ok {
		return nil, nil, ErrNotFound
	}
	if invites(h) {
		return m.inviteBatch(ctx, h, actorID, rows, dry, budget)
	}
	res, err := m.resolveRows(ctx, tenant, rows)
	if err != nil {
		return nil, nil, err
	}
	out := make([]BatchResult, len(rows))
	var todo []int
	for i, r := range rows {
		out[i] = BatchResult{Row: i + 1, Key: strings.TrimSpace(r.Key), Role: r.Role, Status: hideOutside(res[i].Status)}
		if hit := res[i].Hit; hit != nil {
			out[i].UserID, out[i].Username, out[i].Name = hit.ID, hit.Username, hit.Name
			switch {
			case checkRole(r.Role) != nil:
				out[i].Status = BatchInvalid
			case viaAdminOwnership(h, hit.ID == actorID, r.Role) != nil:
				out[i].Status = BatchForbidden
			default:
				todo = append(todo, i)
			}
		}
	}
	for start := 0; start < len(todo); start += batchChunk {
		chunk := todo[start:min(start+batchChunk, len(todo))]
		ids := make([]string, len(chunk))
		for j, i := range chunk {
			ids[j] = out[i].UserID
		}
		var added []string
		var before, after store.Touched
		apply := func(q store.Q) error {
			if !dry {
				if err := store.LockSpace(ctx, q, h.Info.ID); err != nil {
					return err
				}
			}
			in, err := store.SpaceMembersAmong(ctx, q, h.Info.ID, ids)
			if err != nil {
				return err
			}
			if !dry {
				if before, err = store.SpaceCountedFor(ctx, q, h.Info.ID); err != nil {
					return err
				}
			}
			now := m.opt.Now()
			// What each role of the rows is worth, asked once for each in this transaction (a role the
			// organisation does not have is invalid, one the caller does not hold forbidden).
			verdict := map[string]string{}
			for _, i := range chunk {
				if in[out[i].UserID] {
					out[i].Status = BatchAlready
					continue
				}
				v, seen := verdict[out[i].Role]
				if !seen {
					switch err := m.checkRoles(ctx, q, h, actorID, []string{out[i].Role}, nil); {
					case err == nil:
					case errors.Is(err, ErrInvalid):
						v = BatchInvalid
					case errors.Is(err, store.ErrOutranked), errors.Is(err, ErrTakeover):
						// (A role that manages the space, asked by an administrator outside it: that row is
						// refused, as a row naming the owner role is, and the others go on.)
						v = BatchForbidden
					default:
						return err
					}
					verdict[out[i].Role] = v
				}
				if v != "" {
					out[i].Status = v
					continue
				}
				if dry {
					continue
				}
				switch err := store.AddMember(ctx, q, h.Info.ID, out[i].UserID, out[i].Role, now); {
				case err == nil:
					added = append(added, out[i].UserID)
				case errors.Is(err, store.ErrNotFound):
					out[i].Status = BatchNotFound
				default:
					return err
				}
			}
			if dry {
				return nil
			}
			after, err = store.SpaceCountedFor(ctx, q, h.Info.ID)
			return err
		}
		if dry {
			err = apply(m.opt.Store.Q())
		} else {
			err = m.opt.Store.Tx(ctx, apply)
		}
		if err != nil {
			return nil, nil, err
		}
		if len(added) > 0 {
			m.MembershipChanged(added...)
			m.usageMoved(ctx, before, after)
		}
	}
	return out, nil, nil
}

// resolveRows is ResolveKeys for the rows of a space batch. In an organisation an
// address finds only the colleague who is shown with it, and nobody, without a
// lookup, while its people do not see each other's addresses. Such an address is
// taken out before duplicates are looked for: beside a username, "duplicate" would
// say whose it is.
func (m *Manager) resolveRows(ctx context.Context, tenant string, rows []BatchRow) ([]Resolved, error) {
	q := m.opt.Store.Q()
	keys := make([]string, len(rows))
	for i, r := range rows {
		keys[i] = r.Key
	}
	if tenant == store.DefaultTenantID {
		return ResolveKeys(ctx, q, tenant, keys)
	}
	rule, err := settings.Of(m.opt.Store).PageRule(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var at []int // the rows with an address
	for i, k := range keys {
		if strings.Contains(strings.TrimPrefix(strings.TrimSpace(k), "@"), "@") {
			at = append(at, i)
			if !rule.ShowEmails {
				keys[i] = ""
			}
		}
	}
	res, _, err := lookUp(ctx, q, tenant, keys, nil)
	if err != nil {
		return nil, err
	}
	if !rule.ShowEmails {
		for _, i := range at {
			res[i].Status = BatchNotFound
		}
		markDuplicates(res)
		return res, nil
	}
	ids := make([]string, len(at)) // "" for nobody, so that those are asked alike
	for j, i := range at {
		if res[i].Hit != nil {
			ids[j] = res[i].Hit.ID
		}
	}
	shown, err := store.ShownEmails(ctx, q, tenant, ids)
	if err != nil {
		return nil, err
	}
	for _, i := range at {
		if h := res[i].Hit; h != nil {
			typed, _ := store.EmailKey(rows[i].Key)
			if seen, ok := store.EmailKey(shown[h.ID]); !ok || seen != typed {
				res[i] = Resolved{Status: BatchNotFound}
			}
		}
	}
	markDuplicates(res)
	return res, nil
}

// AddGroupPeopleBatch adds the people the keys name to a local group, with
// the rules of AddGroupPeople (at most 500 per call, so a batch is two). The
// caller's own row is "forbidden": joining a group is a takeover of what it
// reaches when it gives more, which the single add asks a reason for.
// Another tenant's person and a disabled one are "not_found" (hideOutside).
// It returns the group's tenant for the audit row.
func (m *Manager) AddGroupPeopleBatch(ctx context.Context, sc store.Scope, id, actorID string, keys []string, dry bool, caller ...authz.Subject) ([]BatchResult, string, error) {
	if err := m.needAccounts(); err != nil {
		return nil, "", err
	}
	if len(keys) < 1 || len(keys) > MaxBatchRows {
		return nil, "", fmt.Errorf("%w: a batch holds 1 to %d rows", ErrInvalid, MaxBatchRows)
	}
	g, err := store.GetGroup(ctx, m.opt.Store.Q(), sc, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", ErrGroupNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if g.Source != store.GroupLocal {
		return nil, "", ErrGroupSynced
	}
	res, err := ResolveKeys(ctx, m.opt.Store.Q(), g.TenantID, keys)
	if err != nil {
		return nil, "", err
	}
	out := make([]BatchResult, len(keys))
	var ids []string
	for i, k := range keys {
		out[i] = BatchResult{Row: i + 1, Key: strings.TrimSpace(k), Status: hideOutside(res[i].Status)}
		if hit := res[i].Hit; hit != nil {
			out[i].UserID, out[i].Username, out[i].Name = hit.ID, hit.Username, hit.Name
			if hit.ID == actorID {
				out[i].Status = BatchForbidden
				continue
			}
			ids = append(ids, hit.ID)
		}
	}
	fresh := map[string]bool{}
	for start := 0; start < len(ids); start += MaxAddPeople {
		chunk := ids[start:min(start+MaxAddPeople, len(ids))]
		var added []string
		if dry {
			in, _, err := store.LocalMembers(ctx, m.opt.Store.Q(), id, chunk)
			if err != nil {
				return nil, "", err
			}
			for _, u := range chunk {
				if !in[u] {
					added = append(added, u)
				}
			}
		} else if _, _, added, _, err = m.AddGroupPeople(ctx, sc, id, chunk, GroupJoin{By: actorID, Caller: callerOf(caller)}); err != nil {
			return nil, "", err
		}
		for _, u := range added {
			fresh[u] = true
		}
	}
	for i := range out {
		if out[i].Status == BatchOK && !fresh[out[i].UserID] {
			out[i].Status = BatchAlready
		}
	}
	return out, g.TenantID, nil
}

// callerOf is the optional subject of an act as a pointer.
func callerOf(l []authz.Subject) *authz.Subject {
	if len(l) == 0 {
		return nil
	}
	return &l[0]
}
