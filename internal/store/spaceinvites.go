package store

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// The invitations to spaces of the personal home (Core's docs/api.md, "Blocking,
// and invitations to a space"; schema.sql: space_invites), and how a person stands
// to who would invite them.

// MaxSpaceInvites is how many invitations one space has at most, by username and
// by address together.
const MaxSpaceInvites = 1000

// Standing is a person as somebody who names them finds them: an enabled account
// with, for a space, what it is to it, and the blocks between the two.
type Standing struct {
	PersonRef
	// Member and Invited are of the space asked about.
	Member, Invited bool
	// Mine: the one who asks blocked them. Theirs: they blocked the one who asks.
	Mine, Theirs bool
	// Known: a direct member of a space of the personal home the one who asks is a
	// direct member of, or the one who asks.
	Known bool
	// Gone: no account that is found by its name (disabled, or not of the personal
	// home), and here only because the one who asks blocked them (Mine; nothing else
	// is said). Whoever makes an answer of Theirs makes the same one of Gone.
	Gone bool
}

// standingSelect reads the rows of the users row u; the condition that they are found
// by their name (foundSQL) comes after it.
var standingSelect = `SELECT u.id, u.username, u.name,
	CASE WHEN EXISTS (SELECT 1 FROM space_members x WHERE x.space_id = ? AND x.user_id = u.id) THEN 1 ELSE 0 END,
	CASE WHEN EXISTS (SELECT 1 FROM space_invites i WHERE i.space_id = ? AND i.user_id = u.id AND ` + inviterHolds + `) THEN 1 ELSE 0 END,
	CASE WHEN EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = ? AND b.blocked = u.id) THEN 1 ELSE 0 END,
	CASE WHEN EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = u.id AND b.blocked = ?) THEN 1 ELSE 0 END,
	CASE WHEN u.id = ? OR EXISTS (SELECT 1 FROM space_members k JOIN spaces s ON s.id = k.space_id AND s.tenant_id = '` + DefaultTenantID + `' AND s.personal_of IS NULL
		JOIN space_members o ON o.space_id = k.space_id AND o.user_id = u.id WHERE k.user_id = ?) THEN 1 ELSE 0 END, `

// foundSQL is the condition that a whole username finds the users row u, who is not
// deleted: people of the personal home, or of anywhere.
func foundSQL(anywhere bool) string {
	if anywhere {
		return `u.disabled = 0`
	}
	return `u.disabled = 0 AND ` + homePersonSQL("u")
}

func standings(ctx context.Context, q Q, spaceID, me, found, from string, args ...any) ([]Standing, error) {
	rows, err := q.Query(ctx, standingSelect+`CASE WHEN `+found+` THEN 0 ELSE 1 END FROM `+from, append([]any{spaceID, spaceID, me, me, me, me}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Standing
	for rows.Next() {
		var s Standing
		var f [6]int64
		if err := rows.Scan(&s.ID, &s.Username, &s.Name, &f[0], &f[1], &f[2], &f[3], &f[4], &f[5]); err != nil {
			return nil, err
		}
		s.Member, s.Invited, s.Mine, s.Theirs, s.Known = f[0] != 0, f[1] != 0, f[2] != 0, f[3] != 0, f[4] != 0
		if f[5] != 0 {
			if !s.Mine {
				continue
			}
			s = Standing{PersonRef: s.PersonRef, Mine: true, Gone: true}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func oneStanding(l []Standing, err error) (Standing, bool, error) {
	if err != nil || len(l) == 0 {
		return Standing{}, false, err
	}
	return l[0], true, nil
}

// StandingByUsername is the person with exactly this username (lower case) as me
// finds them, in one statement whoever has it; ok is false for nobody and for a
// disabled account, unless me blocked them (Gone). Only the people of the personal
// home are found, unless anywhere.
func StandingByUsername(ctx context.Context, q Q, spaceID, me, username string, anywhere bool) (s Standing, ok bool, err error) {
	return oneStanding(standings(ctx, q, spaceID, me, foundSQL(anywhere), `users u WHERE u.username = ? AND u.deleted_at IS NULL`, username))
}

// Standings are these people of the personal home as me finds them, by id, and
// whom me blocked whatever became of them (Gone): one statement for 200 of them, and one also for none.
func Standings(ctx context.Context, q Q, spaceID, me string, ids []string) (map[string]Standing, error) {
	out := map[string]Standing{}
	for i := 0; i == 0 || i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		args := []any{}
		for _, id := range chunk {
			args = append(args, id)
		}
		if len(args) == 0 {
			args = append(args, "")
		}
		l, err := standings(ctx, q, spaceID, me, foundSQL(false), `users u WHERE u.id IN (`+placeholders(len(args))+`) AND u.deleted_at IS NULL`, args...)
		if err != nil {
			return nil, err
		}
		for _, s := range l {
			out[s.ID] = s
		}
	}
	return out, nil
}

// inviterHolds is the condition that who sent the invitation of the row i could send
// it now: they own the space, themselves or through a group (the spaces of the
// personal home have the built-in roles only, and of these the owner's alone manages
// members), and are no viewer, who owns nothing (authz.SpaceCeiling). An invitation
// that lost this has lapsed: it is not listed, not accepted and in nobody's way.
const inviterHolds = `(EXISTS (SELECT 1 FROM space_members im WHERE im.space_id = i.space_id AND im.user_id = i.invited_by AND im.role = 'owner')
		OR EXISTS (SELECT 1 FROM space_groups ig JOIN group_members gm ON gm.group_id = ig.group_id AND gm.user_id = i.invited_by WHERE ig.space_id = i.space_id AND ig.role = 'owner'))
	AND NOT EXISTS (SELECT 1 FROM tenant_members iv WHERE iv.tenant_id = '` + DefaultTenantID + `' AND iv.user_id = i.invited_by AND iv.role = 'viewer')`

// DropLapsedInvites removes the invitations of a space that lapsed (inviterHolds), so
// that a role given back brings none of them back. It reads the rows of one space, at
// most MaxSpaceInvites. Call it under LockSpace.
func DropLapsedInvites(ctx context.Context, q Q, spaceID string) error {
	if _, err := q.Exec(ctx, `DELETE FROM space_invites WHERE space_id = ? AND user_id IN (SELECT i.user_id FROM space_invites i WHERE i.space_id = ? AND NOT (`+inviterHolds+`))`, spaceID, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM share_invites WHERE space_id = ? AND page_id = '' AND id IN (SELECT i.id FROM share_invites i WHERE i.space_id = ? AND i.page_id = '' AND NOT (`+inviterHolds+`))`, spaceID, spaceID)
	return err
}

// InviteToSpace invites a person to a space of the personal home. The statement
// itself asks that they are one the space may take, no member, not invited, and
// that they have not blocked by; ok is false, and nothing written, otherwise. Call
// it under LockSpace, after DropLapsedInvites, and, for a block made at the same moment, LockPeopleShared.
func InviteToSpace(ctx context.Context, q Q, spaceID, userID, role, by string, now time.Time) (ok bool, err error) {
	res, err := q.Exec(ctx, `INSERT INTO space_invites(space_id, user_id, role, invited_by, created)
		SELECT s.id, u.id, ?, ?, ? FROM spaces s JOIN users u ON `+inSpaceTenantSQL("u", "s")+`
		WHERE s.id = ? AND s.tenant_id = '`+DefaultTenantID+`' AND s.personal_of IS NULL AND u.id = ? AND u.deleted_at IS NULL AND u.disabled = 0
			AND NOT EXISTS (SELECT 1 FROM space_members x WHERE x.space_id = s.id AND x.user_id = u.id)
			AND NOT EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = u.id AND b.blocked = ?)
		ON CONFLICT (space_id, user_id) DO NOTHING`, role, by, ms(now), spaceID, userID, by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SpaceInvite is an open invitation to a space. By is empty when the inviter's
// account is gone.
type SpaceInvite struct {
	SpaceID, SpaceName string
	User, By           PersonRef
	Role               string
	Created            int64
	// ID and Email are of an invitation of an address, "" for one by username.
	ID, Email string
}

const spaceInviteFrom = `SELECT i.space_id, s.name, u.id, u.username, u.name, COALESCE(b.id, ''), COALESCE(b.username, ''), COALESCE(b.name, ''), i.role, i.created
	FROM space_invites i JOIN spaces s ON s.id = i.space_id JOIN users u ON u.id = i.user_id AND u.deleted_at IS NULL LEFT JOIN users b ON b.id = i.invited_by AND b.deleted_at IS NULL WHERE `

func spaceInvites(ctx context.Context, q Q, where string, args ...any) ([]SpaceInvite, error) {
	rows, err := q.Query(ctx, spaceInviteFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceInvite
	for rows.Next() {
		var i SpaceInvite
		if err := rows.Scan(&i.SpaceID, &i.SpaceName, &i.User.ID, &i.User.Username, &i.User.Name, &i.By.ID, &i.By.Username, &i.By.Name, &i.Role, &i.Created); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// ListInvitesOfSpace are the open invitations of a space, the last first: of the
// people it may take now, without those that lapsed.
func ListInvitesOfSpace(ctx context.Context, q Q, spaceID string) ([]SpaceInvite, error) {
	return spaceInvites(ctx, q, `i.space_id = ? AND `+inviterHolds+` AND `+inSpaceTenantSQL("u", "s")+` ORDER BY i.created DESC, i.user_id DESC LIMIT ?`, spaceID, MaxSpaceInvites)
}

// invitationHolds is what makes an invitation one its person (the users row u) can
// accept now: the space is on and still takes them, and who invited them can sign
// in, could still invite them (inviterHolds) and is not blocked by them.
var invitationHolds = `s.disabled = 0 AND s.tenant_id = '` + DefaultTenantID + `' AND s.personal_of IS NULL AND u.disabled = 0 AND b.id IS NOT NULL AND b.disabled = 0
	AND ` + inviterHolds + ` AND ` + inSpaceTenantSQL("u", "s") + ` AND NOT EXISTS (SELECT 1 FROM person_blocks pb WHERE pb.user_id = u.id AND pb.blocked = i.invited_by)`

// ListInvitesOfPerson are the invitations a person can accept now, the last first,
// at most limit, one for each space: by username, or else of an address they hold.
func ListInvitesOfPerson(ctx context.Context, q Q, userID string, limit int, now time.Time) ([]SpaceInvite, error) {
	out, err := spaceInvites(ctx, q, `i.user_id = ? AND `+invitationHolds+` ORDER BY i.created DESC, i.space_id DESC LIMIT ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	byAddress, err := addressInvitations(ctx, q, `u.id = ? ORDER BY i.created DESC, i.space_id DESC, i.id DESC LIMIT ?`, ms(now), userID, limit)
	if err != nil {
		return nil, err
	}
	there := map[string]bool{}
	for _, i := range out {
		there[i.SpaceID] = true
	}
	for _, i := range byAddress {
		if !there[i.SpaceID] {
			there[i.SpaceID] = true
			out = append(out, i)
		}
	}
	slices.SortStableFunc(out, func(a, b SpaceInvite) int {
		return cmp.Or(cmp.Compare(b.Created, a.Created), cmp.Compare(b.SpaceID, a.SpaceID))
	})
	return out[:min(len(out), limit)], nil
}

// SpaceInviteFor is the invitation to the space that the person's list gives, if
// there is one; ErrNotFound for every other.
func SpaceInviteFor(ctx context.Context, q Q, spaceID, userID string, now time.Time) (SpaceInvite, error) {
	l, err := spaceInvites(ctx, q, `i.space_id = ? AND i.user_id = ? AND `+invitationHolds, spaceID, userID)
	if err == nil && len(l) == 0 {
		l, err = addressInvitations(ctx, q, `u.id = ? AND i.space_id = ? ORDER BY i.created DESC, i.id DESC LIMIT 1`, ms(now), userID, spaceID)
	}
	if err != nil {
		return SpaceInvite{}, err
	}
	if len(l) == 0 {
		return SpaceInvite{}, ErrNotFound
	}
	return l[0], nil
}

// SpaceInviteRole is the role an invitation there is would give, "" for none.
func SpaceInviteRole(ctx context.Context, q Q, spaceID, userID string) (string, error) {
	l, err := strCol(ctx, q, `SELECT role FROM space_invites WHERE space_id = ? AND user_id = ?`, spaceID, userID)
	if err != nil || len(l) == 0 {
		return "", err
	}
	return l[0], nil
}

// DropSpaceInvite ends the invitation of a person to a space, whoever asks; false
// when there is none.
func DropSpaceInvite(ctx context.Context, q Q, spaceID, userID string) (bool, error) {
	res, err := q.Exec(ctx, `DELETE FROM space_invites WHERE space_id = ? AND user_id = ?`, spaceID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
