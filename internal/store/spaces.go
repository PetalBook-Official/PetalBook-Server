package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"petalbook.app/core/client/userstate"
	"petalbook.app/server/internal/perm"
)

// SpaceInfo is a space as one member sees it.
type SpaceInfo struct {
	ID       string
	Name     string
	Role     string // the member's role in the space
	Personal bool
	// Inbox is the folder quick notes go to.
	Inbox   string
	Created time.Time
	// TenantID is the tenant the space belongs to.
	TenantID string
}

// DefaultInbox is the inbox folder of a space made without one.
const DefaultInbox = userstate.DefaultInbox

// InsertSpace adds a space row. personalOf is the user a personal space
// belongs to, or "". An empty inbox is DefaultInbox. attachments is where its
// attachments are kept (AttachmentsGit and the others).
func InsertSpace(ctx context.Context, q Q, tenantID, id, name, personalOf, inbox, attachments string, now time.Time) error {
	var owner any
	if personalOf != "" {
		owner = personalOf
	}
	if inbox == "" {
		inbox = DefaultInbox
	}
	if tenantID == "" {
		tenantID = DefaultTenantID
	}
	if _, err := q.Exec(ctx, `INSERT INTO spaces(id, name, name_key, personal_of, inbox, created, tenant_id, last_used, attachments) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, name, FoldName(name), owner, inbox, ms(now), tenantID, ms(now), attachments); err != nil {
		return err
	}
	if err := queueMeasure(ctx, q, id); err != nil {
		return err
	}
	return usageOfNewSpace(ctx, q, tenantID)
}

// StampFirstAttachment records when a space that is asked went from no
// attachments to some. A later time that is there already stays.
func StampFirstAttachment(ctx context.Context, q Q, spaceID string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE spaces SET assets_lost_at = ? WHERE id = ? AND assets_lost_at < ?`, ms(now), spaceID, ms(now))
	return err
}

// AddMember makes a user a member of a space. The statement joins the two rows
// on the same tenant, so a space and a user of different tenants are never
// linked, whatever the caller checked: it writes nothing and returns
// ErrNotFound, as it does for a space or a user that does not exist, and for a
// person who is disabled or deleted (so one being deleted, whom the deletion
// disabled first, is never added after the check of the caller).
func AddMember(ctx context.Context, q Q, spaceID, userID, role string, now time.Time) error {
	if role == "owner" {
		if err := refuseViewerOwner(ctx, q, spaceID, userID); err != nil {
			return err
		}
	}
	res, err := q.Exec(ctx, `INSERT INTO space_members(space_id, user_id, role, created)
		SELECT s.id, u.id, ?, ? FROM spaces s JOIN users u ON `+inSpaceTenantSQL("u", "s")+` WHERE s.id = ? AND u.id = ? AND u.deleted_at IS NULL AND u.disabled = 0`, role, ms(now), spaceID, userID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	if err := SettleSpaceInvites(ctx, q, spaceID, userID, ""); err != nil { // answered by being in it
		return err
	}
	if role != "owner" {
		return nil
	}
	return settleOwner(ctx, q, spaceID)
}

// ErrViewerOwner is a viewer made the owner of a space of their organisation:
// a viewer reads what is shared with them (authz.SpaceCeiling), and an owner
// they could not be. Their personal space is theirs and outside it.
var ErrViewerOwner = errors.New("a viewer cannot own a space")

// refuseViewerOwner is ErrViewerOwner when userID is a viewer and the space is
// not their personal one. It writes nothing; the callers that make an owner
// ask it in their own transaction.
func refuseViewerOwner(ctx context.Context, q Q, spaceID, userID string) error {
	// Locks are taken in one order everywhere: the space, then the group, then
	// the person. The space first (callers mostly hold it already), so that
	// adding an owner and a transfer, which both lock a person, never wait for
	// each other's space. The person's row is locked before it is looked at: a
	// change of their role to viewer takes the same lock before it looks at what
	// they own, so the two cannot pass each other (on PostgreSQL; SQLite has one
	// writer).
	if err := lockRow(ctx, q, "spaces", spaceID); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := lockRow(ctx, q, "users", userID); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return ViewerCannotOwn(ctx, q, spaceID, userID)
}

// ViewerCannotOwn is refuseViewerOwner without its locks, for an invitation to own a
// space: accepting it asks again.
func ViewerCannotOwn(ctx context.Context, q Q, spaceID, userID string) error {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM users u, spaces s WHERE u.id = ? AND u.deleted_at IS NULL AND s.id = ? AND s.personal_of IS NULL
		AND EXISTS (SELECT 1 FROM tenant_members m WHERE m.tenant_id = s.tenant_id AND m.user_id = u.id AND m.role = 'viewer')`, userID, spaceID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrViewerOwner
	}
	return nil
}

// OwnedSharedSpaces lists the spaces of the organisation tenant a person owns,
// by id, directly or through a group that owns them (their personal space is
// not one): the spaces to hand over before they are made a viewer there. A
// person of several organisations is a viewer of one, so only that one's count.
// It locks the person's row first, in the transaction that then changes their
// role.
func OwnedSharedSpaces(ctx context.Context, q Q, userID, tenant string) ([]string, error) {
	if err := lockRow(ctx, q, "users", userID); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return ownedSharedSpaces(ctx, q, userID, tenant)
}

// OwnedSpacesDirect is OwnedSharedSpaces without the spaces a group owns for
// the person: the ones they own themselves (no lock of its own; call it in the
// transaction that locked the person).
func OwnedSpacesDirect(ctx context.Context, q Q, userID, tenant string) ([]string, error) {
	return strCol(ctx, q, `SELECT m.space_id FROM space_members m JOIN spaces s ON s.id = m.space_id
		WHERE m.user_id = ? AND m.role = 'owner' AND s.personal_of IS NULL AND s.tenant_id = ? ORDER BY m.space_id`, userID, tenant)
}

// OwnSpaces are the spaces a person may move to repositories of their own: the
// personal one, and the shared ones of the default organization they own, by
// membership or through a group.
func OwnSpaces(ctx context.Context, q Q, userID string) ([]string, error) {
	personal, err := strCol(ctx, q, `SELECT id FROM spaces WHERE personal_of = ?`, userID)
	if err != nil {
		return nil, err
	}
	shared, err := ownedSharedSpaces(ctx, q, userID, DefaultTenantID)
	return append(personal, shared...), err
}

// Totals are how many attachments there are, and their bytes.
type Totals struct{ Files, Bytes int64 }

// AttachmentTotalsOf is AttachmentTotals of many spaces at once, by space id; one
// without attachments is not in the answer.
func AttachmentTotalsOf(ctx context.Context, q Q, spaces []string) (map[string]Totals, error) {
	out := map[string]Totals{}
	for part := range slices.Chunk(spaces, 200) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := q.Query(ctx, `SELECT space_id, COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments
			WHERE state = 'live' AND space_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`) GROUP BY space_id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var t Totals
			if err := rows.Scan(&id, &t.Files, &t.Bytes); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = t
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// AttachmentTotals is how many live attachments a space has, and their bytes, as
// its rows have them.
func AttachmentTotals(ctx context.Context, q Q, spaceID string) (files, bytes int64, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM attachments WHERE space_id = ? AND state = 'live'`, spaceID).Scan(&files, &bytes)
	return files, bytes, err
}

func ownedSharedSpaces(ctx context.Context, q Q, userID, tenant string) ([]string, error) {
	return strCol(ctx, q, `SELECT m.space_id FROM space_members m JOIN spaces s ON s.id = m.space_id
		WHERE m.user_id = ? AND m.role = 'owner' AND s.personal_of IS NULL AND s.tenant_id = ?
		UNION
		SELECT sg.space_id FROM space_groups sg JOIN group_members gm ON gm.group_id = sg.group_id JOIN spaces s ON s.id = sg.space_id
		WHERE gm.user_id = ? AND sg.role = 'owner' AND s.personal_of IS NULL AND s.tenant_id = ? ORDER BY 1`, userID, tenant, userID, tenant)
}

// ListUserSpaces returns the spaces a user is a member of, the personal one
// first, then by name: one query on the member's index.
func ListUserSpaces(ctx context.Context, q Q, userID string) ([]SpaceInfo, error) {
	rows, err := q.Query(ctx, `SELECT s.id, s.name, m.role, s.personal_of, s.inbox, s.created
		FROM space_members m JOIN spaces s ON s.id = m.space_id
		WHERE m.user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceInfo
	for rows.Next() {
		var s SpaceInfo
		var personal sql.NullString
		var created int64
		if err := rows.Scan(&s.ID, &s.Name, &s.Role, &personal, &s.Inbox, &created); err != nil {
			return nil, err
		}
		s.Personal, s.Created = personal.Valid, fromMS(created)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListUserSpacesIn is ListUserSpaces for what a scope reaches of them: an
// organisation's administrators see the spaces of that organisation the person
// is in, never their personal one nor another organisation's.
func ListUserSpacesIn(ctx context.Context, q Q, sc Scope, userID string) ([]SpaceInfo, error) {
	cond, cargs := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	rows, err := q.Query(ctx, `SELECT s.id, s.name, m.role, s.personal_of, s.inbox, s.created
		FROM space_members m JOIN spaces s ON s.id = m.space_id
		WHERE m.user_id = ? AND `+cond, append([]any{userID}, cargs...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceInfo
	for rows.Next() {
		var s SpaceInfo
		var personal sql.NullString
		var created int64
		if err := rows.Scan(&s.ID, &s.Name, &s.Role, &personal, &s.Inbox, &created); err != nil {
			return nil, err
		}
		s.Personal, s.Created = personal.Valid, fromMS(created)
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSpace returns a space by id, with no member's role: for an administrator
// who is not a member. One primary-key lookup; a space of a tenant outside the
// scope is not found.
func GetSpace(ctx context.Context, q Q, sc Scope, id string) (*SpaceInfo, error) {
	var s SpaceInfo
	var personal sql.NullString
	var created int64
	cond, args := sc.spaceCond("tenant_id", "personal_of IS NULL")
	err := q.QueryRow(ctx, `SELECT id, name, personal_of, inbox, created, tenant_id FROM spaces WHERE id = ? AND `+cond, append([]any{id}, args...)...).
		Scan(&s.ID, &s.Name, &personal, &s.Inbox, &created, &s.TenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.Personal, s.Created = personal.Valid, fromMS(created)
	return &s, nil
}

// Member is a user's membership of a space, with who they are.
type Member struct {
	UserID   string
	Username string
	Name     string
	Role     string
	Created  time.Time
	// Was is the role before a change of it (SetMemberRole in the spaces package fills it).
	Was string
	// Perms is what Role gives in the space: filled by the spaces package, which knows the organisation's roles
	// (the stored role may be the id of a space role).
	Perms perm.Set
	// RoleName is the name of Role when it is a space role of the organisation, "" otherwise (filled with Perms).
	RoleName string
}

// ActiveOwners is the people who own a space and can be told about it: its
// owners by membership and the people of the groups that hold the owner role in
// it, each once, who are not disabled and who stand in the space's organisation
// (a suspended or removed person reaches nothing of it, see MemberStanding).
func ActiveOwners(ctx context.Context, q Q, spaceID string) ([]string, error) {
	members, err := ListMembers(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	_, byGroup, err := OwnerGroupsOf(ctx, q, spaceID)
	if err != nil {
		return nil, err
	}
	var cand []string
	for _, mb := range members {
		if mb.Role == "owner" {
			cand = append(cand, mb.UserID)
		}
	}
	cand = append(cand, byGroup...)
	seen := map[string]bool{}
	var out []string
	for _, u := range cand {
		if seen[u] {
			continue
		}
		seen[u] = true
		_, disabled, err := MemberStanding(ctx, q, spaceID, u)
		if errors.Is(err, ErrNotFound) || (err == nil && disabled) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

// ListMembers returns the members of a space, owners first, then by name. One
// query on the space's index, joined to users; a space has as many members as
// people share it, not as many as the server has users.
func ListMembers(ctx context.Context, q Q, spaceID string) ([]Member, error) {
	rows, err := q.Query(ctx, `SELECT m.user_id, u.username, u.name, m.role, m.created
		FROM space_members m JOIN users u ON u.id = m.user_id
		WHERE m.space_id = ?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		var created int64
		if err := rows.Scan(&m.UserID, &m.Username, &m.Name, &m.Role, &created); err != nil {
			return nil, err
		}
		m.Created = fromMS(created)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Sorted here, not by the database, so SQLite and PostgreSQL agree on case and accents.
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Role == "owner") != (b.Role == "owner") {
			return a.Role == "owner"
		}
		if an, bn := strings.ToLower(a.Name), strings.ToLower(b.Name); an != bn {
			return an < bn
		}
		if a.Username != b.Username {
			return a.Username < b.Username
		}
		return a.UserID < b.UserID
	})
	return out, nil
}

// GetMember returns one member with who they are, or ErrNotFound.
func GetMember(ctx context.Context, q Q, spaceID, userID string) (*Member, error) {
	var m Member
	var created int64
	err := q.QueryRow(ctx, `SELECT m.user_id, u.username, u.name, m.role, m.created
		FROM space_members m JOIN users u ON u.id = m.user_id
		WHERE m.space_id = ? AND m.user_id = ?`, spaceID, userID).Scan(&m.UserID, &m.Username, &m.Name, &m.Role, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	m.Created = fromMS(created)
	return &m, nil
}

// MemberRole returns a user's role in a space, or ErrNotFound if they are not a member.
func MemberRole(ctx context.Context, q Q, spaceID, userID string) (string, error) {
	var role string
	err := q.QueryRow(ctx, `SELECT role FROM space_members WHERE space_id = ? AND user_id = ?`, spaceID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return role, err
}

// SetMemberRole changes a member's role.
func SetMemberRole(ctx context.Context, q Q, spaceID, userID, role string) error {
	if role == "owner" {
		if err := refuseViewerOwner(ctx, q, spaceID, userID); err != nil {
			return err
		}
	}
	res, err := q.Exec(ctx, `UPDATE space_members SET role = ? WHERE space_id = ? AND user_id = ?`, role, spaceID, userID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return settleOwner(ctx, q, spaceID)
}

// RemoveMember removes a member from a space, and what was sent to their addresses
// meanwhile is no way back (hideInvites). Call it inside Tx.
func RemoveMember(ctx context.Context, q Q, spaceID, userID string) error {
	res, err := q.Exec(ctx, `DELETE FROM space_members WHERE space_id = ? AND user_id = ?`, spaceID, userID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	if err := hideInvites(ctx, q, spaceID, "", userID); err != nil {
		return err
	}
	return settleOwner(ctx, q, spaceID)
}

// CountOwners counts the owners of a space.
func CountOwners(ctx context.Context, q Q, spaceID string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members WHERE space_id = ? AND role = 'owner'`, spaceID).Scan(&n)
	return
}

// CountOtherEnabledOwners counts the owners of the space other than except who
// can sign in: a disabled owner cannot act as one, so the "keep one owner" rule
// asks whether anyone else would still be able to.
func CountOtherEnabledOwners(ctx context.Context, q Q, spaceID, except string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members m JOIN users u ON u.id = m.user_id
		WHERE m.space_id = ? AND m.role = 'owner' AND m.user_id <> ? AND u.disabled = 0`, spaceID, except).Scan(&n)
	return
}

// LockSpace makes the rest of the transaction the only one changing who is a
// member of the space: the "keep one owner" rule reads a count and then
// writes, and two people leaving at once must not both pass. See lockRow.
func LockSpace(ctx context.Context, q Q, spaceID string) error {
	return lockRow(ctx, q, "spaces", spaceID)
}

// lockRow takes the row of table with this id for the rest of the transaction,
// or reports ErrNotFound. On PostgreSQL it is SELECT ... FOR NO KEY UPDATE: two
// transactions that lock one row take turns, and, as the no-op UPDATE it
// replaces, it does not block the foreign-key checks of rows that refer to it
// (FOR UPDATE would), but it writes nothing: no new row version, no index
// entries, no dead tuple to vacuum. On SQLite every write transaction holds
// the database's one write lock from its start (BEGIN IMMEDIATE on the one
// write connection), so the transactions are one after the other already and
// the lock is only the check that the row exists.
func lockRow(ctx context.Context, q Q, table, id string) error {
	stmt := `SELECT 1 FROM ` + table + ` WHERE id = ?`
	if isPostgres(q) {
		stmt += ` FOR NO KEY UPDATE`
	}
	var one int
	err := q.QueryRow(ctx, stmt, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// RenameSpace changes a space's display name.
func RenameSpace(ctx context.Context, q Q, id, name string) error {
	res, err := q.Exec(ctx, `UPDATE spaces SET name = ?, name_key = ? WHERE id = ?`, name, FoldName(name), id)
	return oneRow(res, err)
}

// SetSpaceInbox changes the folder quick notes of a space go to.
func SetSpaceInbox(ctx context.Context, q Q, id, inbox string) error {
	res, err := q.Exec(ctx, `UPDATE spaces SET inbox = ? WHERE id = ?`, inbox, id)
	return oneRow(res, err)
}

// SpaceMemberIDs lists the users who are members of a space.
func SpaceMemberIDs(ctx context.Context, q Q, spaceID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT user_id FROM space_members WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SpaceOwner returns the first owner of a space (the one whose name and email
// are the Git author of its commits) and the space's name.
func SpaceOwner(ctx context.Context, q Q, spaceID string) (*User, string, error) {
	var name string
	if err := q.QueryRow(ctx, `SELECT name FROM spaces WHERE id = ?`, spaceID).Scan(&name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	u, err := scanUser(q.QueryRow(ctx, `SELECT `+userSelect("u")+`
		FROM space_members m JOIN users u ON u.id = m.user_id
		WHERE m.space_id = ? AND m.role = 'owner' ORDER BY m.created, u.id LIMIT 1`, spaceID))
	if errors.Is(err, ErrNotFound) {
		return nil, name, nil
	}
	return u, name, err
}

// EnsureLocal makes the built-in user and the one space of single-user mode
// exist, so drafts can refer to them like to any other user and space.
func EnsureLocal(ctx context.Context, q Q, spaceID, spaceName string, now time.Time) error {
	if _, err := q.Exec(ctx, `INSERT INTO users(`+userInsertCols+`, name_key, email_key) VALUES (?, 'local', 'Local user', '', 0, ?, 0, 0, 1, 0, '', ?, '')
		ON CONFLICT (id) DO NOTHING`, LocalUserID, ms(now), FoldName("Local user")); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `INSERT INTO spaces(id, name, name_key, personal_of, created, attachments) VALUES (?, ?, ?, ?, ?, 'git')
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, name_key = excluded.name_key`, spaceID, spaceName, FoldName(spaceName), LocalUserID, ms(now)); err != nil {
		return err
	}
	if err := queueMeasure(ctx, q, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `INSERT INTO space_members(space_id, user_id, role, created) VALUES (?, ?, 'owner', ?)
		ON CONFLICT (space_id, user_id) DO NOTHING`, spaceID, LocalUserID, ms(now))
	return err
}

// CountOwnedSpaces counts the spaces a user is an owner of (their personal one included).
func CountOwnedSpaces(ctx context.Context, q Q, userID string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members WHERE user_id = ? AND role = 'owner'`, userID).Scan(&n)
	return
}
