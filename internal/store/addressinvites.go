package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// The invitations of addresses to a space of the personal home: the rows of
// share_invites with page_id '' (Core's docs/api.md, "Inviting an address to a
// space"). Who holds the address is in none of the statements that write or list
// them for a space.

// inviteKeys is the placeholders and arguments of a list of at most 200 keys.
func inviteKeys(keys []string) (string, []any) {
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	return "(" + placeholders(len(keys)) + ")", args
}

// WaitingAddresses says which of the addresses (EmailKey) the space lists as
// waiting: one statement for 200.
func WaitingAddresses(ctx context.Context, q Q, spaceID string, keys []string, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	for chunk := range slices.Chunk(keys, 200) {
		in, args := inviteKeys(chunk)
		l, err := strCol(ctx, q, `SELECT i.email_key FROM share_invites i WHERE i.space_id = ? AND i.page_id = '' AND i.email_key IN `+in+` AND i.expires > ? AND `+inviterHolds,
			append(append([]any{spaceID}, args...), ms(now))...)
		if err != nil {
			return nil, err
		}
		for _, k := range l {
			out[k] = true
		}
	}
	return out, nil
}

// SpaceInviteCounts is how many invitations of a space wait, by username and by
// address, and how many of addresses have ended.
func SpaceInviteCounts(ctx context.Context, q Q, spaceID string, now time.Time) (waiting, ended int, err error) {
	err = q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM space_invites WHERE space_id = ?) + (SELECT COUNT(*) FROM share_invites WHERE space_id = ? AND page_id = '' AND expires > ?),
		(SELECT COUNT(*) FROM share_invites WHERE space_id = ? AND page_id = '' AND expires <= ?)`, spaceID, spaceID, ms(now), spaceID, ms(now)).Scan(&waiting, &ended)
	return waiting, ended, err
}

// RoomForInvites is how many of need new invitations the space takes, at most
// MaxSpaceInvites rows in all: the oldest that have ended make way. Call it under
// LockSpace, before writing them.
func RoomForInvites(ctx context.Context, q Q, spaceID string, need int, now time.Time) (int, error) {
	waiting, ended, err := SpaceInviteCounts(ctx, q, spaceID, now)
	if err != nil {
		return 0, err
	}
	free := MaxSpaceInvites - waiting - ended
	if over := min(need-free, ended); over > 0 {
		if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE id IN (SELECT id FROM share_invites WHERE space_id = ? AND page_id = '' AND expires <= ? ORDER BY expires, id LIMIT ?)`, spaceID, ms(now), over); err != nil {
			return 0, err
		}
		free += over
	}
	return max(0, min(need, free)), nil
}

// InviteAddresses invites addresses (at most 200, no key twice) to a space, in
// one statement whoever holds them. It answers the keys it wrote; the others were
// waiting already. An ended invitation of a key starts anew. Call it under
// LockSpace, after DropLapsedInvites and RoomForInvites.
func InviteAddresses(ctx context.Context, q Q, l []ShareInvite, spaceID string, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	if len(l) == 0 {
		return out, nil
	}
	keys := make([]string, len(l))
	for i, x := range l {
		keys[i] = x.EmailKey
	}
	in, args := inviteKeys(keys)
	if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE space_id = ? AND page_id = '' AND email_key IN `+in+` AND expires <= ?`, append(append([]any{spaceID}, args...), ms(now))...); err != nil {
		return nil, err
	}
	args = args[:0]
	for _, x := range l {
		args = append(args, x.ID, spaceID, x.Email, x.EmailKey, x.role(), x.By, x.Created, x.Expires)
	}
	written, err := strCol(ctx, q, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES `+
		strings.TrimSuffix(strings.Repeat(`(?, ?, '', ?, ?, ?, ?, ?, ?),`, len(l)), ",")+` ON CONFLICT (space_id, page_id, email_key) DO NOTHING RETURNING email_key`, args...)
	if err != nil {
		return nil, err
	}
	for _, k := range written {
		out[k] = true
	}
	return out, nil
}

func (i ShareInvite) role() string { return pageRole(i.Edit) }

// ListAddressInvites are the invitations of addresses a space lists, those that
// wait first, then the newest; without those that lapsed (inviterHolds).
func ListAddressInvites(ctx context.Context, q Q, spaceID string, now time.Time) ([]ShareInvite, error) {
	return shareInvites(ctx, q, `WHERE i.space_id = ? AND i.page_id = '' AND `+inviterHolds+` ORDER BY CASE WHEN i.expires > ? THEN 0 ELSE 1 END, i.created DESC, i.id DESC LIMIT ?`,
		spaceID, ms(now), MaxSpaceInvites)
}

// AddressInvite is one of them; ErrNotFound for one the space does not list.
func AddressInvite(ctx context.Context, q Q, spaceID, id string) (ShareInvite, error) {
	return oneInvite(shareInvites(ctx, q, `WHERE i.id = ? AND i.space_id = ? AND i.page_id = '' AND `+inviterHolds, id, spaceID))
}

// AddressHeld says whether the account holds the address (EmailKey) verified. It
// reads that account only: asking it of one's own says nothing of anybody else.
func AddressHeld(ctx context.Context, q Q, userID string, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	l, err := strCol(ctx, q, holdsKeys[1:len(holdsKeys)-1], userID)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		out[k] = slices.Contains(l, k)
	}
	return out, nil
}

// SettleSpaceInvites ends the invitations of a person to a space, who has come
// into it or declined: the one by username goes, and the address one they accepted
// (accepted is its id, "" for none). The other addresses of theirs are not shown
// to them any more and go on waiting for who invited: a row that vanished would
// say whose the address is.
func SettleSpaceInvites(ctx context.Context, q Q, spaceID, userID, accepted string) error {
	if _, err := DropSpaceInvite(ctx, q, spaceID, userID); err != nil {
		return err
	}
	if accepted != "" {
		if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE id = ? AND space_id = ? AND page_id = ''`, accepted, spaceID); err != nil {
			return err
		}
	}
	return hideInvites(ctx, q, spaceID, "", userID)
}

// hideInvites hides the invitations to the page ("" for the space itself) of every
// address the person holds from them, and from nobody else. Whoever is taken out of
// a space or off a page, or leaves, passes here as well: what was sent to an address
// of theirs while they were in must not bring them back.
func hideInvites(ctx context.Context, q Q, spaceID, pageID, userID string) error {
	_, err := q.Exec(ctx, `UPDATE share_invites SET declined = 1 WHERE space_id = ? AND page_id = ? AND declined = 0 AND email_key IN `+holdsKeys, spaceID, pageID, userID)
	return err
}

// acceptableFrom are the rows of an address invitation that its person, the users
// row u, can accept now; invitationHolds and one argument for the time come with it.
const acceptableFrom = `share_invites i JOIN spaces s ON s.id = i.space_id
	JOIN user_emails e ON e.email_key = i.email_key AND e.email_key <> '' AND e.verified = 1 AND e.verified_by <> '` + VerifiedByTenantAdmin + `'
	JOIN users u ON u.id = e.user_id AND u.deleted_at IS NULL
	LEFT JOIN users b ON b.id = i.invited_by AND b.deleted_at IS NULL
	WHERE i.page_id = '' AND i.declined = 0 AND i.expires > ?
	AND NOT EXISTS (SELECT 1 FROM space_members x WHERE x.space_id = i.space_id AND x.user_id = u.id)`

func addressInvitations(ctx context.Context, q Q, where string, args ...any) ([]SpaceInvite, error) {
	rows, err := q.Query(ctx, `SELECT i.space_id, s.name, u.id, u.username, u.name, b.id, b.username, b.name, i.role, i.created, i.id, i.email FROM `+acceptableFrom+
		` AND `+invitationHolds+` AND `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceInvite
	for rows.Next() {
		var i SpaceInvite
		if err := rows.Scan(&i.SpaceID, &i.SpaceName, &i.User.ID, &i.User.Username, &i.User.Name, &i.By.ID, &i.By.Username, &i.By.Name, &i.Role, &i.Created, &i.ID, &i.Email); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// WaitingSpaceInvites are the invitations to spaces that wait for an address
// (EmailKey) and that whoever holds it could accept now, the last first.
func WaitingSpaceInvites(ctx context.Context, q Q, key string, now time.Time, limit int) ([]SpaceInvite, error) {
	return addressInvitations(ctx, q, `i.email_key = ? ORDER BY i.created DESC, i.id DESC LIMIT ?`, ms(now), key, limit)
}

// WaitingPageInvites are those to pages, for the person who holds the address: not
// declined, of nobody they blocked, and to no page they are on by name.
func WaitingPageInvites(ctx context.Context, q Q, userID, key string, now time.Time, limit int) ([]ShareInvite, error) {
	return shareInvites(ctx, q, `WHERE i.email_key = ? AND i.page_id <> '' AND i.expires > ? AND i.declined = 0 AND `+notSilenced("i")+`
		AND NOT EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = i.space_id AND n.page_id = i.page_id AND n.user_id = ?)
		ORDER BY i.created DESC, i.id DESC LIMIT ?`, key, ms(now), userID, userID, userID, limit)
}

// InviteMailHelps says whether the mail of an invitation is to be sent: it still
// waits and was not declined, and its address is not that of an account that is
// deleted (nobody can register with it), nor held by one that is disabled, that has
// the space or the page already, or that blocked who invited or who sends it now
// (by). It is asked after everything that is counted was counted.
func InviteMailHelps(ctx context.Context, q Q, id, by string, now time.Time) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM share_invites i WHERE i.id = ? AND i.expires > ? AND i.declined = 0
		AND NOT EXISTS (SELECT 1 FROM user_emails e JOIN users u ON u.id = e.user_id WHERE e.email_key = i.email_key AND e.email_key <> '' AND (u.deleted_at IS NOT NULL
			OR e.verified = 1 AND e.verified_by <> '`+VerifiedByTenantAdmin+`' AND (u.disabled = 1
				OR EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = u.id AND (b.blocked = i.invited_by OR b.blocked = ?))
				OR i.page_id = '' AND EXISTS (SELECT 1 FROM space_members x WHERE x.space_id = i.space_id AND x.user_id = u.id)
				OR i.page_id <> '' AND EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = i.space_id AND n.page_id = i.page_id AND n.user_id = u.id))))`,
		id, ms(now), by).Scan(&n)
	return n == 1, err
}

// AddressInvitee is who may be told of an invitation: the person who holds the
// address and could accept it now; ErrNotFound for everybody else, and for an
// invitation that is gone.
func AddressInvitee(ctx context.Context, q Q, id string, now time.Time) (string, error) {
	l, err := addressInvitations(ctx, q, `i.id = ? LIMIT 1`, ms(now), id)
	if err != nil || len(l) == 0 {
		if err == nil {
			err = ErrNotFound
		}
		return "", err
	}
	return l[0].User.ID, nil
}
