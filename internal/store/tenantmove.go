package store

// Moving a space to another organisation, or to a person's own spaces (the
// personal home), and the pieces of merging an organisation into another (5.14
// part 3, docs/api.md "Moving spaces and organisations"). The move of one space
// is one transaction: the space is in the tenant it was in or in the one it goes
// to, never in both or in none, and the audit row and the notices that tell of it
// are written by the caller in the same transaction (store.Tx, then
// notify.WithAudit with the same q).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"petalbook.app/server/internal/perm"
)

// The kinds of the jobs that move a space to another organisation and that merge
// an organisation into another.
const (
	JobTenantMove  = "tenant.move"
	JobTenantMerge = "tenant.merge"
)

var (
	// ErrMoveStale: the space is in neither of the tenants the move names (it was
	// moved somewhere else meanwhile).
	ErrMoveStale = errors.New("the space is not in the tenant the move started from")
	// ErrMoveOwnerRequired: no owner of the space would be left in the target, and
	// none was named.
	ErrMoveOwnerRequired = errors.New("the space would have no owner in the target: name one")
	// ErrMoveOwnerNotMember: the owner named is not a person of the target.
	ErrMoveOwnerNotMember = errors.New("the owner is not a member of the target")
	// ErrMovePersonal: a person's personal space belongs to them and stays in the
	// personal home.
	ErrMovePersonal = errors.New("a personal space cannot be moved")
)

// MovePerson is a person a move concerns.
type MovePerson struct {
	ID, Username, Name, Role string
}

// MoveGroup is a group grant a move drops.
type MoveGroup struct {
	ID, Name, Role string
}

// SpaceMovePreview is what moving a space to a tenant would do to its people.
// The lists are cut at MovePreviewLimit; the counts are whole.
type SpaceMovePreview struct {
	Space, Name string
	From        string
	Removed     []MovePerson
	RemovedN    int
	Groups      []MoveGroup
	GroupsN     int
	// OwnerRequired: no owner stays in the target, so the move needs one named.
	OwnerRequired bool
	// Kept are the people who stay (their lists are read again after the move).
	KeptN int
}

// MovePreviewLimit is how many people and groups a preview lists.
const MovePreviewLimit = 200

var safeTenantID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// inTarget is the condition that the person of the users row u is a person of
// the tenant (membership, or the home's people for the default tenant).
func inTarget(u, tenant string) (string, error) {
	if !safeTenantID.MatchString(tenant) {
		return "", fmt.Errorf("store: not a tenant id: %q", tenant)
	}
	return inTenantSQL(u, "'"+tenant+"'"), nil
}

// staysIn is the condition that the person of the users row u keeps their place
// in a space moved into the tenant. For a move, that they are a person of it
// (inTarget). For a merge, that they have a membership of it in any state: the
// merge carried them in, a suspended member as suspended (the suspension already
// keeps them from signing in), and they keep their spaces as they would have in
// the source.
func staysIn(u, tenant string, merge bool) (string, error) {
	if !merge {
		return inTarget(u, tenant)
	}
	if !safeTenantID.MatchString(tenant) {
		return "", fmt.Errorf("store: not a tenant id: %q", tenant)
	}
	return `EXISTS (SELECT 1 FROM tenant_members tm WHERE tm.tenant_id = '` + tenant + `' AND tm.user_id = ` + u + `.id)`, nil
}

// IsTenantPerson says whether a person is one of the tenant's: an active member,
// or, for the personal home, one of its people.
func IsTenantPerson(ctx context.Context, q Q, tenant, user string) (bool, error) {
	cond, err := inTarget("u", tenant)
	if err != nil {
		return false, err
	}
	var n int
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM users u WHERE u.id = ? AND u.deleted_at IS NULL AND `+cond, user).Scan(&n)
	return n > 0, err
}

// PreviewSpaceMove lists whom a move of the space into the tenant would take out
// of it and which group grants it would drop, and whether it needs an owner
// named. It writes nothing. keepGroups says the move is a merge's: the groups
// moved too, so their grants stay, and the people the merge carried into the
// target stay whatever the state of their membership (staysIn).
func PreviewSpaceMove(ctx context.Context, q Q, spaceID, to, owner string, keepGroups bool) (SpaceMovePreview, error) {
	var p SpaceMovePreview
	var personal sql.NullString
	err := q.QueryRow(ctx, `SELECT id, name, tenant_id, personal_of FROM spaces WHERE id = ?`, spaceID).Scan(&p.Space, &p.Name, &p.From, &personal)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	if personal.Valid {
		return p, ErrMovePersonal
	}
	cond, err := staysIn("u", to, keepGroups)
	if err != nil {
		return p, err
	}
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name, m.role, CASE WHEN `+cond+` AND u.deleted_at IS NULL THEN 1 ELSE 0 END
		FROM space_members m JOIN users u ON u.id = m.user_id WHERE m.space_id = ? ORDER BY m.created, u.id`, spaceID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	owners := 0
	for rows.Next() {
		var mp MovePerson
		var stays int
		if err := rows.Scan(&mp.ID, &mp.Username, &mp.Name, &mp.Role, &stays); err != nil {
			return p, err
		}
		if stays == 1 {
			p.KeptN++
			if mp.Role == "owner" {
				owners++
			}
			continue
		}
		p.RemovedN++
		if len(p.Removed) < MovePreviewLimit {
			p.Removed = append(p.Removed, mp)
		}
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	rows.Close()
	if !keepGroups {
		g, err := q.Query(ctx, `SELECT g.id, g.name, sg.role FROM space_groups sg JOIN groups g ON g.id = sg.group_id WHERE sg.space_id = ? ORDER BY g.name_key, g.id`, spaceID)
		if err != nil {
			return p, err
		}
		defer g.Close()
		for g.Next() {
			var mg MoveGroup
			if err := g.Scan(&mg.ID, &mg.Name, &mg.Role); err != nil {
				return p, err
			}
			p.GroupsN++
			if len(p.Groups) < MovePreviewLimit {
				p.Groups = append(p.Groups, mg)
			}
		}
		g.Close()
		if err := g.Err(); err != nil {
			return p, err
		}
	}
	p.OwnerRequired = owners == 0 && owner == ""
	if keepGroups && owners == 0 {
		// A merge keeps the groups: a group that owns the space is an owner too.
		var n int
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_groups WHERE space_id = ? AND role = 'owner'`, spaceID).Scan(&n); err != nil {
			return p, err
		}
		p.OwnerRequired = n == 0 && owner == ""
	}
	return p, nil
}

// ManagesAfterMove says whether the person would manage the space once it is in the tenant:
// the owner a move names, or a person of the target who has a role of their own that does.
// The grants of groups end with a move. A merge takes the people and the groups along.
func ManagesAfterMove(ctx context.Context, q Q, spaceID, to, user, owner string, merge bool) (bool, error) {
	if merge {
		ps, disabled, err := MemberStanding(ctx, q, spaceID, user)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return err == nil && !disabled && ps.Has(perm.Manage), err
	}
	if user == "" {
		return false, nil
	}
	if ok, err := IsTenantPerson(ctx, q, to, user); err != nil || !ok {
		return false, err
	}
	if user == owner {
		return true, nil
	}
	// A role of the old tenant's own becomes viewer, and an owner who is a viewer of the target
	// an editor.
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members m WHERE m.space_id = ? AND m.user_id = ? AND m.role = 'owner'
		AND NOT EXISTS (SELECT 1 FROM tenant_members tm WHERE tm.tenant_id = ? AND tm.user_id = m.user_id AND tm.role = 'viewer')`, spaceID, user, to).Scan(&n)
	return n > 0, err
}

// SpaceMove is a move of a space from one tenant to another.
type SpaceMove struct {
	Space, From, To string
	// Owner, when set, becomes an owner of the space (a person of the target).
	Owner string
	// KeepGroups: the move is a merge's. The groups moved with the spaces, so
	// their grants stay where the group is now in the target, and the people the
	// merge carried in stay, a suspended member too (staysIn).
	KeepGroups bool
	// Job, when set, is the job that moves the space: the move records that its
	// follow-up steps are still to do (tenant_move_after) in its transaction.
	Job string
	Now time.Time
}

// SpaceMoved is what a move did.
type SpaceMoved struct {
	Name string
	// Already: the space was in the target already (a move taken up again).
	Already bool
	// Removed are the people who lost their place in the space, Groups the group
	// grants dropped, Owners the people who owned the space before the move
	// (who stay unless they are in Removed), Kept the others who stay.
	Removed []MovePerson
	Groups  []MoveGroup
	Owners  []string
	Kept    []string
}

// MoveSpaceTenant moves the space in one transaction, which the caller holds
// (q is the transaction): the space's row and what is counted of it, its people
// who are not people of the target are taken out (with their pins, favourites,
// drafts and the credentials that named the space), the group grants are
// dropped (unless KeepGroups), a space role of the old tenant's own becomes
// viewer, an owner who is a viewer of the target becomes an editor, and Owner
// is made an owner. A space already in the target is left as it is (Already).
// ErrMoveStale when it is in neither.
func MoveSpaceTenant(ctx context.Context, q Q, mv SpaceMove) (SpaceMoved, error) {
	var out SpaceMoved
	err := atomically(ctx, q, func(q Q) error {
		out = SpaceMoved{}
		if err := LockSpace(ctx, q, mv.Space); err != nil {
			return err
		}
		var tenant string
		var personal sql.NullString
		if err := q.QueryRow(ctx, `SELECT tenant_id, name, personal_of FROM spaces WHERE id = ?`, mv.Space).Scan(&tenant, &out.Name, &personal); err != nil {
			return err
		}
		if tenant == mv.To {
			out.Already = true
			return nil
		}
		if tenant != mv.From {
			return ErrMoveStale
		}
		if personal.Valid {
			return ErrMovePersonal
		}
		if mv.Owner != "" {
			ok, err := IsTenantPerson(ctx, q, mv.To, mv.Owner)
			if err != nil {
				return err
			}
			if !ok {
				return ErrMoveOwnerNotMember
			}
		}
		pv, err := PreviewSpaceMove(ctx, q, mv.Space, mv.To, mv.Owner, mv.KeepGroups)
		if err != nil {
			return err
		}
		if pv.OwnerRequired {
			return ErrMoveOwnerRequired
		}
		// Who the space is counted for and where, before.
		if err := noteTouched(ctx, q, mv.Space); err != nil {
			return err
		}
		before, err := readSpaceUsage(ctx, q, mv.Space)
		if err != nil {
			return err
		}
		if err := addUsage(ctx, q, before.deltas(-1)...); err != nil {
			return err
		}
		// The people: those outside the target lose their place (the lists are
		// the whole, not the preview's cut).
		cond, err := staysIn("u", mv.To, mv.KeepGroups)
		if err != nil {
			return err
		}
		stay, err := strCol(ctx, q, `SELECT m.user_id FROM space_members m JOIN users u ON u.id = m.user_id WHERE m.space_id = ? AND u.deleted_at IS NULL AND `+cond+` ORDER BY m.user_id`, mv.Space)
		if err != nil {
			return err
		}
		out.Kept = stay
		if err := keepReportOwners(ctx, q, mv.Space); err != nil {
			return err
		}
		all, err := ListMembers(ctx, q, mv.Space)
		if err != nil {
			return err
		}
		for _, m := range all {
			if m.Role == "owner" {
				out.Owners = append(out.Owners, m.UserID)
			}
			if !slices.Contains(stay, m.UserID) {
				out.Removed = append(out.Removed, MovePerson{ID: m.UserID, Username: m.Username, Name: m.Name, Role: m.Role})
			}
		}
		for _, r := range out.Removed {
			for _, stmt := range []string{
				`DELETE FROM space_members WHERE space_id = ? AND user_id = ?`,
				`DELETE FROM space_prefs WHERE space_id = ? AND user_id = ?`,
				`DELETE FROM favorites WHERE space_id = ? AND user_id = ?`,
				`DELETE FROM drafts WHERE space_id = ? AND user_id = ?`,
			} {
				if _, err := q.Exec(ctx, stmt, mv.Space, r.ID); err != nil {
					return err
				}
			}
			if _, err := q.Exec(ctx, `DELETE FROM api_token_spaces WHERE space_id = ? AND token_id IN (SELECT id FROM api_tokens WHERE user_id = ?)`, mv.Space, r.ID); err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `DELETE FROM oauth_grant_spaces WHERE space_id = ? AND grant_id IN (SELECT id FROM oauth_grants WHERE user_id = ?)`, mv.Space, r.ID); err != nil {
				return err
			}
		}
		// The groups: their grants go, or stay with groups that are the target's.
		gs, err := q.Query(ctx, `SELECT g.id, g.name, sg.role, g.tenant_id FROM space_groups sg JOIN groups g ON g.id = sg.group_id WHERE sg.space_id = ?`, mv.Space)
		if err != nil {
			return err
		}
		var drop []string
		for gs.Next() {
			var g MoveGroup
			var gt string
			if err := gs.Scan(&g.ID, &g.Name, &g.Role, &gt); err != nil {
				gs.Close()
				return err
			}
			if mv.KeepGroups && gt == mv.To {
				continue
			}
			out.Groups = append(out.Groups, g)
			drop = append(drop, g.ID)
		}
		gs.Close()
		if err := gs.Err(); err != nil {
			return err
		}
		for _, id := range drop {
			if _, err := q.Exec(ctx, `DELETE FROM space_groups WHERE space_id = ? AND group_id = ?`, mv.Space, id); err != nil {
				return err
			}
		}
		// The space itself.
		if _, err := q.Exec(ctx, `UPDATE spaces SET tenant_id = ?, open_to = '', open_role = '' WHERE id = ?`, mv.To, mv.Space); err != nil {
			return err
		}
		// Sharing does not move with the space: nobody keeps it in their list by having added it.
		if _, err := q.Exec(ctx, `UPDATE space_prefs SET added_at = NULL WHERE space_id = ? AND added_at IS NOT NULL`, mv.Space); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM space_prefs WHERE space_id = ? AND pinned_at IS NULL AND visited_at IS NULL AND added_at IS NULL`, mv.Space); err != nil {
			return err
		}
		// Nor does what its pages were open to: the people there have not chosen it.
		if err := clearSpaceSharing(ctx, q, mv.Space, mv.To); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE space_measure SET tenant_id = ? WHERE space_id = ?`, mv.To, mv.Space); err != nil {
			return err
		}
		if err := offlineMoved(ctx, q, mv.Space, mv.To); err != nil {
			return err
		}
		// A credential of a person bound to another tenant no longer reaches it.
		if _, err := q.Exec(ctx, `DELETE FROM api_token_spaces WHERE space_id = ? AND token_id IN (SELECT id FROM api_tokens WHERE tenant_id <> ?)`, mv.Space, mv.To); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM oauth_grant_spaces WHERE space_id = ? AND grant_id IN (SELECT id FROM oauth_grants WHERE tenant_id <> ?)`, mv.Space, mv.To); err != nil {
			return err
		}
		// A role of the old tenant's own means nothing in the new one.
		if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'viewer' WHERE space_id = ? AND role NOT IN ('owner', 'editor', 'viewer')`, mv.Space); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE space_groups SET role = 'viewer' WHERE space_id = ? AND role NOT IN ('owner', 'editor', 'viewer')`, mv.Space); err != nil {
			return err
		}
		// A viewer of the target is no owner of a space there.
		if mv.To != DefaultTenantID {
			if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'editor' WHERE space_id = ? AND role = 'owner'
				AND EXISTS (SELECT 1 FROM tenant_members tm WHERE tm.tenant_id = ? AND tm.user_id = space_members.user_id AND tm.role = 'viewer')`, mv.Space, mv.To); err != nil {
				return err
			}
		}
		if mv.Owner != "" {
			// Not through AddMember or SetMemberRole as an owner: they settle whom the space is counted for, which is
			// done once below, with the rows the space left taken out and the ones it joins put in.
			if err := refuseViewerOwner(ctx, q, mv.Space, mv.Owner); err != nil {
				return err
			}
			if _, err := MemberRole(ctx, q, mv.Space, mv.Owner); errors.Is(err, ErrNotFound) {
				if err := AddMember(ctx, q, mv.Space, mv.Owner, "editor", mv.Now); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
			if _, err := q.Exec(ctx, `UPDATE space_members SET role = 'owner' WHERE space_id = ? AND user_id = ?`, mv.Space, mv.Owner); err != nil {
				return err
			}
		}
		first, err := firstOwnerOf(ctx, q, mv.Space)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE spaces SET usage_user = ? WHERE id = ?`, first, mv.Space); err != nil {
			return err
		}
		if err := settleDerived(ctx, q, mv.Space); err != nil {
			return err
		}
		after, err := readSpaceUsage(ctx, q, mv.Space)
		if err != nil {
			return err
		}
		if err := addUsage(ctx, q, after.deltas(1)...); err != nil {
			return err
		}
		if mv.Job != "" {
			if _, err := q.Exec(ctx, `INSERT INTO tenant_move_after(space_id, source, job_id, created) VALUES (?, ?, ?, ?)
				ON CONFLICT (space_id) DO UPDATE SET source = excluded.source, job_id = excluded.job_id, created = excluded.created`, mv.Space, mv.From, mv.Job, ms(mv.Now)); err != nil {
				return err
			}
		}
		return noteTouched(ctx, q, mv.Space)
	})
	return out, err
}

// AfterMovesOf lists up to limit spaces that left the tenant and whose
// follow-up steps are not all done (tenant_move_after), in id order after the id.
func AfterMovesOf(ctx context.Context, q Q, source, after string, limit int) ([]string, error) {
	return strCol(ctx, q, `SELECT space_id FROM tenant_move_after WHERE source = ? AND space_id > ? ORDER BY space_id LIMIT `+fmt.Sprint(limit), source, after)
}

// AfterMoveOf is the tenant a space left when its follow-up steps are still to
// do (ok false when there are none).
func AfterMoveOf(ctx context.Context, q Q, space string) (source string, ok bool, err error) {
	err = q.QueryRow(ctx, `SELECT source FROM tenant_move_after WHERE space_id = ?`, space).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return source, err == nil, err
}

// AfterMoveDone says a moved space's follow-up steps are done.
func AfterMoveDone(ctx context.Context, q Q, space string) error {
	_, err := q.Exec(ctx, `DELETE FROM tenant_move_after WHERE space_id = ?`, space)
	return err
}

// LockTenants takes the rows of the tenants for the rest of the transaction q,
// in id order (so two transactions that lock the same two take turns and never
// wait for each other), or reports ErrNotFound for one that does not exist. The
// requests and the jobs of the moves between tenants take them around what they
// check of each other, so that what one decides the other sees.
func LockTenants(ctx context.Context, q Q, ids ...string) error {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		if err := lockRow(ctx, q, "tenants", id); err != nil {
			return err
		}
	}
	return nil
}

// TenantDisabledRow says whether the tenant is switched off, from its row (not
// the cache, which another process may not have read again yet).
func TenantDisabledRow(ctx context.Context, q Q, id string) (bool, error) {
	var d int
	err := q.QueryRow(ctx, `SELECT disabled FROM tenants WHERE id = ?`, id).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return d != 0, err
}

// TenantSpaceIDs lists up to limit ids of the spaces of a tenant after the id
// (the ones a merge moves, in id order), personal spaces left out.
func TenantSpaceIDs(ctx context.Context, q Q, tenant, after string, limit int) ([]string, error) {
	return strCol(ctx, q, `SELECT id FROM spaces WHERE tenant_id = ? AND personal_of IS NULL AND id > ? ORDER BY id LIMIT `+fmt.Sprint(limit), tenant, after)
}

// MergeCounts is what a merge of a tenant into another would do.
type MergeCounts struct {
	Members, Both, Raised     int
	Groups, Renamed           int
	Spaces                    int
	Bytes, Pages              int64
	Invites, Requests         int
	Admins                    int
	SourceName, SourceSlug    string
	TargetName, TargetSlug    string
	SourceDisabled, TargetOff bool
}

var roleRank = map[string]int{"viewer": 1, "member": 2, "admin": 3}

// MemberRank orders the roles of a membership: viewer < member < admin (an
// unknown role is below them all).
func MemberRank(role string) int { return roleRank[role] }

// MembersToMerge lists up to limit memberships of the source after the user
// (in id order).
func MembersToMerge(ctx context.Context, q Q, source, after string, limit int) ([]Membership, error) {
	rows, err := q.Query(ctx, `SELECT `+memberCols+` FROM tenant_members WHERE tenant_id = ? AND user_id > ? ORDER BY user_id LIMIT `+fmt.Sprint(limit), source, after)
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

// CopyMembership puts a member of the source into the target with the higher of
// their two roles (they are put in if they are not there; an emergency mark does
// not carry over). It changes nothing in the source and may be repeated. It
// returns whether the person was added, and the role they have in the target.
func CopyMembership(ctx context.Context, q Q, m Membership, target string, now time.Time) (added bool, role string, err error) {
	role = m.Role
	err = atomically(ctx, q, func(q Q) error {
		cur, gerr := GetMembership(ctx, q, target, m.UserID)
		switch {
		case errors.Is(gerr, ErrNotFound):
			added, err = AddMembership(ctx, q, NewMembership{Tenant: target, User: m.UserID, Role: m.Role, Via: ViaAdmin, RoleSource: m.RoleSource, Now: now})
			if err != nil {
				return err
			}
			if added && m.State == MemberSuspended {
				return SetMembershipState(ctx, q, target, m.UserID, MemberSuspended)
			}
			return nil
		case gerr != nil:
			return gerr
		}
		role = cur.Role
		if MemberRank(m.Role) > MemberRank(cur.Role) {
			role = m.Role
			return SetMembershipRole(ctx, q, target, m.UserID, m.Role, "")
		}
		return nil
	})
	return added, role, err
}

// ClearEmergency takes the emergency mark off every membership of the tenant
// (an organisation being merged away has none to keep).
func ClearEmergency(ctx context.Context, q Q, tenant string) error {
	_, err := q.Exec(ctx, `UPDATE tenant_members SET emergency = 0 WHERE tenant_id = ? AND emergency <> 0`, tenant)
	return err
}

// MoveGroups moves the groups of the source into the target, one transaction a
// group; a name the target has already gets the suffix (" (source slug)", then
// a number). It returns how many it moved and the renames made, {id, from, to}.
type GroupRename struct{ ID, From, To string }

// MoveGroupsOf moves up to limit of the source's groups; it returns what it
// moved and whether there are more.
func MoveGroupsOf(ctx context.Context, q Q, source, target, suffix string, limit int, now time.Time) (moved int, renamed []GroupRename, more bool, err error) {
	ids, err := strCol(ctx, q, `SELECT id FROM groups WHERE tenant_id = ? ORDER BY id LIMIT `+fmt.Sprint(limit+1), source)
	if err != nil {
		return 0, nil, false, err
	}
	if len(ids) > limit {
		ids, more = ids[:limit], true
	}
	for _, id := range ids {
		err := atomically(ctx, q, func(q Q) error {
			var name, key string
			if err := q.QueryRow(ctx, `SELECT name, name_key FROM groups WHERE id = ? AND tenant_id = ?`, id, source).Scan(&name, &key); errors.Is(err, sql.ErrNoRows) {
				return nil
			} else if err != nil {
				return err
			}
			to := name
			for i := 0; ; i++ {
				var n int
				if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM groups WHERE tenant_id = ? AND name_key = ?`, target, FoldName(to)).Scan(&n); err != nil {
					return err
				}
				if n == 0 {
					break
				}
				to = name + " (" + suffix + ")"
				if i > 0 {
					to = fmt.Sprintf("%s (%s %d)", name, suffix, i+1)
				}
			}
			if _, err := q.Exec(ctx, `UPDATE groups SET tenant_id = ?, name = ?, name_key = ?, updated = ? WHERE id = ?`, target, to, FoldName(to), ms(now), id); err != nil {
				return err
			}
			// The custom roles the group held in the source mean nothing in the target.
			if _, err := q.Exec(ctx, `DELETE FROM role_grants WHERE subject_kind = 'group' AND subject_id = ?`, id); err != nil {
				return err
			}
			moved++
			if to != name {
				renamed = append(renamed, GroupRename{ID: id, From: name, To: to})
			}
			return nil
		})
		if err != nil {
			return moved, renamed, more, err
		}
	}
	return moved, renamed, more, nil
}

// EndTenantArrivals ends what could still bring someone into the tenant: its
// invitations are deleted (the used ones are only history, and an organization with any is not empty) and its waiting requests to join cancelled. It
// returns how many of each there were, and may be repeated.
func EndTenantArrivals(ctx context.Context, q Q, tenant string, now time.Time) (invites, requests int, err error) {
	err = atomically(ctx, q, func(q Q) error {
		if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM invites WHERE tenant_id = ? AND used = 0`, tenant).Scan(&invites); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM invites WHERE tenant_id = ?`, tenant); err != nil {
			return err
		}
		res, err := q.Exec(ctx, `UPDATE join_requests SET state = 'cancelled', password_hash = '', decided_at = ? WHERE tenant_id = ? AND state = 'pending'`, ms(now), tenant)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		requests = int(n)
		return nil
	})
	return
}

// SetTenantDisabled switches a tenant off or on.
func (s *Store) SetTenantDisabled(ctx context.Context, id string, disabled bool, now time.Time) error {
	res, err := s.Q().Exec(ctx, `UPDATE tenants SET disabled = ?, updated = ? WHERE id = ?`, b2i(disabled), ms(now), id)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return s.loadTenantState(ctx)
}

// MergedMemberGone takes one person out of the merged tenant after their place
// is in the target (CopyMembership) and their spaces are: what RemoveMembershipFull
// does, but for the copies that devices keep: nobody took the person's access away. It
// reports the credentials it ended.
func MergedMemberGone(ctx context.Context, q Q, source, target, user string, now time.Time) (Removed, error) {
	return removeMembership(ctx, q, source, user, target, false, now)
}

// NotCarried is what a merge does not bring over from the organisation: its
// own settings (the keys it set), its sign-in providers, its email domains and
// its hosts (the names of both). Lists are cut at MovePreviewLimit.
type NotCarried struct {
	Settings  []string
	Providers []NamedRow
	Domains   []string
	Hosts     []string
	Roles     int
	Targets   int
}

// NamedRow is an id with a name.
type NamedRow struct{ ID, Name string }

// TenantNotCarried lists what a merge of the tenant leaves behind (see NotCarried).
func TenantNotCarried(ctx context.Context, q Q, tenant string) (NotCarried, error) {
	var out NotCarried
	var err error
	lim := fmt.Sprint(MovePreviewLimit)
	if out.Settings, err = strCol(ctx, q, `SELECT DISTINCT key FROM layered_settings WHERE layer = 'tenant' AND layer_id = ? ORDER BY key LIMIT `+lim, tenant); err != nil {
		return out, err
	}
	rows, err := q.Query(ctx, `SELECT id, name FROM providers WHERE owner = ? ORDER BY name, id LIMIT `+lim, tenant)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r NamedRow
		if err := rows.Scan(&r.ID, &r.Name); err != nil {
			rows.Close()
			return out, err
		}
		out.Providers = append(out.Providers, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	if out.Domains, err = strCol(ctx, q, `SELECT domain FROM tenant_domains WHERE tenant_id = ? ORDER BY domain LIMIT `+lim, tenant); err != nil {
		return out, err
	}
	if out.Hosts, err = strCol(ctx, q, `SELECT host FROM tenant_hosts WHERE tenant_id = ? ORDER BY host LIMIT `+lim, tenant); err != nil {
		return out, err
	}
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM roles WHERE tenant_id = ?`, tenant).Scan(&out.Roles); err != nil {
		return out, err
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM storage_targets WHERE owner = ?`, tenant).Scan(&out.Targets)
	return out, err
}

// ReleaseTenantNames lets go of the organisation's email domains and hosts, so
// that the organisation it was merged into can claim and verify them (a host or
// a verified domain is held by one tenant).
func ReleaseTenantNames(ctx context.Context, q Q, tenant string) error {
	for _, st := range []string{`DELETE FROM tenant_hosts WHERE tenant_id = ?`, `DELETE FROM tenant_domains WHERE tenant_id = ?`} {
		if _, err := q.Exec(ctx, st, tenant); err != nil {
			return err
		}
	}
	return nil
}

// TenantCounted is what a tenant's shared spaces count toward the quotas of
// whoever takes them: the number of spaces, their bytes and pages. open is how
// many of them are open to the tenant by their stored choice (open_to).
func TenantCounted(ctx context.Context, q Q, tenant string) (spaces, bytes, pages, open int64, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(usage_bytes), 0), COALESCE(SUM(page_count), 0), COALESCE(SUM(CASE WHEN open_to <> '' THEN 1 ELSE 0 END), 0)
		FROM spaces WHERE tenant_id = ? AND personal_of IS NULL`, tenant).Scan(&spaces, &bytes, &pages, &open)
	return
}

// MergeMembers counts the source's memberships, how many of those people are in
// the target too, how many of those the source's role would raise, and the groups.
func MergeMembers(ctx context.Context, q Q, source, target string) (c MergeCounts, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN t.user_id IS NOT NULL THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN t.user_id IS NOT NULL AND ((s.role = 'admin' AND t.role <> 'admin') OR (s.role = 'member' AND t.role = 'viewer')) THEN 1 ELSE 0 END), 0)
		FROM tenant_members s LEFT JOIN tenant_members t ON t.tenant_id = ? AND t.user_id = s.user_id WHERE s.tenant_id = ?`, target, source).Scan(&c.Members, &c.Both, &c.Raised)
	if err != nil {
		return
	}
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM groups WHERE tenant_id = ?`, source).Scan(&c.Groups); err != nil {
		return
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM groups g WHERE g.tenant_id = ? AND EXISTS (SELECT 1 FROM groups t WHERE t.tenant_id = ? AND t.name_key = g.name_key)`, source, target).Scan(&c.Renamed)
	if err != nil {
		return
	}
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM invites WHERE tenant_id = ? AND used = 0`, source).Scan(&c.Invites); err != nil {
		return
	}
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM join_requests WHERE tenant_id = ? AND state = 'pending'`, source).Scan(&c.Requests)
	return
}

// MoveTenantNotifications gives the notices that were listed under the source
// (those about its spaces, which are the target's now) to the target.
func MoveTenantNotifications(ctx context.Context, q Q, source, target string) error {
	_, err := q.Exec(ctx, `UPDATE notifications SET tenant_id = ? WHERE tenant_id = ?`, target, source)
	return err
}
