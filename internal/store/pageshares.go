package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// The people a page is shared with by name, the addresses invited to one, and
// which address of a person the others of their organisation see (schema.sql:
// page_shares, share_invites). Core's docs/api.md, "People added by name".

const (
	// InviteLifetime is how long an invitation waits, and InviteEndedKeep how long
	// it is listed after that.
	InviteLifetime  = 30 * 24 * time.Hour
	InviteEndedKeep = 30 * 24 * time.Hour
	// InviteResendAfter is the least time between two mails of one invitation, and
	// InviteMaxSends how many there are at most.
	InviteResendAfter = 10 * time.Minute
	InviteMaxSends    = 5
	// MaxPageInvitesListed bounds the invitations a page lists (sharing.peoplePerPage
	// is at most that; ended ones are beside them).
	MaxPageInvitesListed = 1000
)

func pageRole(edit bool) string {
	if edit {
		return OrgRoleEditor
	}
	return OrgRoleViewer
}

// PageShare is a person a page is shared with by name.
type PageShare struct {
	UserID, Username, Name string
	Edit                   bool
	Disabled               bool
	Created                int64
}

// ListPageShares are the people of a page, the last one added first. An account
// in the recycle bin is not listed.
func ListPageShares(ctx context.Context, q Q, spaceID, pageID string) ([]PageShare, error) {
	rows, err := q.Query(ctx, `SELECT n.user_id, u.username, u.name, n.role, u.disabled, n.created FROM page_shares n JOIN users u ON u.id = n.user_id
		WHERE n.space_id = ? AND n.page_id = ? AND u.deleted_at IS NULL ORDER BY n.created DESC, n.user_id DESC`, spaceID, pageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageShare
	for rows.Next() {
		var p PageShare
		var role string
		var disabled int64
		if err := rows.Scan(&p.UserID, &p.Username, &p.Name, &role, &disabled, &p.Created); err != nil {
			return nil, err
		}
		p.Edit, p.Disabled = role == OrgRoleEditor, disabled != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPageShare says whether the page is shared with the person by name, and
// whether to edit.
func GetPageShare(ctx context.Context, q Q, spaceID, pageID, userID string) (named, edit bool, err error) {
	l, err := stringColumn(ctx, q, `SELECT role FROM page_shares WHERE space_id = ? AND page_id = ? AND user_id = ?`, spaceID, pageID, userID)
	if err != nil || len(l) == 0 {
		return false, false, err
	}
	return true, l[0] == OrgRoleEditor, nil
}

// PutPageShare adds a person to a page by name, or changes what they may do. The
// page has a row of page_sharing (KeepPage).
func PutPageShare(ctx context.Context, q Q, spaceID, pageID, userID string, edit bool, by string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO page_shares(space_id, page_id, user_id, role, shared_by, created) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id, page_id, user_id) DO UPDATE SET role = excluded.role`, spaceID, pageID, userID, pageRole(edit), by, ms(now))
	return err
}

// SetPageShareRole changes what a person of a page may do; ErrNotFound for one who
// is not on it.
func SetPageShareRole(ctx context.Context, q Q, spaceID, pageID, userID string, edit bool) error {
	res, err := q.Exec(ctx, `UPDATE page_shares SET role = ? WHERE space_id = ? AND page_id = ? AND user_id = ?`, pageRole(edit), spaceID, pageID, userID)
	return oneRow(res, err)
}

// DropPageShare takes a person off a page, and what was sent to their addresses
// meanwhile is no way back (hideInvites); ErrNotFound for one who is not on it. Call
// it inside Tx.
func DropPageShare(ctx context.Context, q Q, spaceID, pageID, userID string) error {
	res, err := q.Exec(ctx, `DELETE FROM page_shares WHERE space_id = ? AND page_id = ? AND user_id = ?`, spaceID, pageID, userID)
	if err := oneRow(res, err); err != nil {
		return err
	}
	return hideInvites(ctx, q, spaceID, pageID, userID)
}

// KeepPage makes the row of page_sharing the people of a page hang on, or brings
// its title up to date.
func KeepPage(ctx context.Context, q Q, spaceID, pageID, title string, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO page_sharing(space_id, page_id, title, updated) VALUES (?, ?, ?, ?)
		ON CONFLICT (space_id, page_id) DO UPDATE SET title = excluded.title, gone_at = NULL, updated = excluded.updated`, spaceID, pageID, title, ms(now))
	return err
}

// CountPagePeople is how many people and invitations that have not ended a page
// has.
func CountPagePeople(ctx context.Context, q Q, spaceID, pageID string, now time.Time) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM page_shares WHERE space_id = ? AND page_id = ?) + (SELECT COUNT(*) FROM share_invites WHERE space_id = ? AND page_id = ? AND expires > ?)`,
		spaceID, pageID, spaceID, pageID, ms(now)).Scan(&n)
	return n, err
}

// dropSharesIn takes the person's name off the pages of the organisation's
// spaces, and hides the invitations of their addresses to those pages, as
// DropPageShare does.
func dropSharesIn(ctx context.Context, q Q, tenant, userID string) error {
	if _, err := q.Exec(ctx, `UPDATE share_invites SET declined = 1 WHERE declined = 0 AND email_key IN `+holdsKeys+`
		AND EXISTS (SELECT 1 FROM page_shares n JOIN spaces s ON s.id = n.space_id
			WHERE n.space_id = share_invites.space_id AND n.page_id = share_invites.page_id AND n.user_id = ? AND s.tenant_id = ?)`, userID, userID, tenant); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM page_shares WHERE user_id = ? AND space_id IN (SELECT id FROM spaces WHERE tenant_id = ?)`, userID, tenant)
	return err
}

// ListSharedWith are the pages the person was added to by name, or opened by the
// link they still have, the last first, after the place (at, space, page) of the
// last one listed (0 for the start). A page of both is there once, by name.
func ListSharedWith(ctx context.Context, q Q, userID string, at int64, space, page string, limit int) ([]OpenedPage, error) {
	where, args := ``, []any{userID, userID, userID}
	if at != 0 {
		where = ` WHERE t.at < ? OR t.at = ? AND (t.space_id < ? OR t.space_id = ? AND t.page_id < ?)`
		args = append(args, at, at, space, space, page)
	}
	rows, err := q.Query(ctx, `SELECT t.space_id, t.space_name, t.page_id, t.title, t.at, t.by_name FROM (
			SELECT n.space_id AS space_id, s.name AS space_name, n.page_id AS page_id, p.title AS title, n.created AS at, COALESCE(b.name, '') AS by_name
			FROM page_shares n JOIN page_sharing p ON p.space_id = n.space_id AND p.page_id = n.page_id JOIN spaces s ON s.id = n.space_id
			LEFT JOIN users b ON b.id = n.shared_by AND b.deleted_at IS NULL
			WHERE n.user_id = ? AND p.gone_at IS NULL
			UNION ALL SELECT o.space_id, s.name, o.page_id, p.title, o.opened, ''`+openedFrom+`
			AND NOT EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = o.space_id AND n.page_id = o.page_id AND n.user_id = ?)
		) t`+where+` ORDER BY t.at DESC, t.space_id DESC, t.page_id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenedPage
	for rows.Next() {
		var p OpenedPage
		if err := rows.Scan(&p.SpaceID, &p.SpaceName, &p.PageID, &p.Title, &p.Opened, &p.By); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- invitations -------------------------------------------------------------------

// ShareInvite is a row of share_invites.
type ShareInvite struct {
	ID, SpaceID, PageID string
	Email, EmailKey     string
	Edit                bool
	By                  string // who invited
	ByID, ByName        string // their account and its name now, "" when it is gone
	Created, Expires    int64
	Sent, Sends         int64
	Declined            bool
}

const shareInviteFrom = `SELECT i.id, i.space_id, i.page_id, i.email, i.email_key, i.role, i.invited_by, COALESCE(b.id, ''), COALESCE(b.name, ''), i.created, i.expires, i.sent, i.sends, i.declined
	FROM share_invites i LEFT JOIN users b ON b.id = i.invited_by AND b.deleted_at IS NULL `

func shareInvites(ctx context.Context, q Q, where string, args ...any) ([]ShareInvite, error) {
	rows, err := q.Query(ctx, shareInviteFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ShareInvite
	for rows.Next() {
		var i ShareInvite
		var role string
		var declined int64
		if err := rows.Scan(&i.ID, &i.SpaceID, &i.PageID, &i.Email, &i.EmailKey, &role, &i.By, &i.ByID, &i.ByName, &i.Created, &i.Expires, &i.Sent, &i.Sends, &declined); err != nil {
			return nil, err
		}
		i.Edit, i.Declined = role == OrgRoleEditor, declined != 0
		out = append(out, i)
	}
	return out, rows.Err()
}

// ListPageInvites are the invitations of a page, the last one first.
func ListPageInvites(ctx context.Context, q Q, spaceID, pageID string) ([]ShareInvite, error) {
	return shareInvites(ctx, q, `WHERE i.space_id = ? AND i.page_id = ? ORDER BY i.created DESC, i.id DESC LIMIT ?`, spaceID, pageID, MaxPageInvitesListed)
}

// GetPageInvite is one of them; ErrNotFound for one that is not of the page.
func GetPageInvite(ctx context.Context, q Q, spaceID, pageID, id string) (ShareInvite, error) {
	return oneInvite(shareInvites(ctx, q, `WHERE i.id = ? AND i.space_id = ? AND i.page_id = ?`, id, spaceID, pageID))
}

func oneInvite(l []ShareInvite, err error) (ShareInvite, error) {
	if err != nil {
		return ShareInvite{}, err
	}
	if len(l) == 0 {
		return ShareInvite{}, ErrNotFound
	}
	return l[0], nil
}

// PutPageInvite invites an address: a new row, or the one there is for longer and
// with another access. It answers the row as it is then; fresh is false for an
// invitation that still waited, and changed says that this one gives another access now.
func PutPageInvite(ctx context.Context, q Q, i ShareInvite, now time.Time) (out ShareInvite, fresh, changed bool, err error) {
	had, err := oneInvite(shareInvites(ctx, q, `WHERE i.space_id = ? AND i.page_id = ? AND i.email_key = ?`, i.SpaceID, i.PageID, i.EmailKey))
	if err != nil && err != ErrNotFound {
		return ShareInvite{}, false, false, err
	}
	i.Created, i.Expires = ms(now), ms(now.Add(InviteLifetime))
	if err == nil && had.Expires > ms(now) {
		_, err := q.Exec(ctx, `UPDATE share_invites SET role = ?, expires = ? WHERE id = ?`, pageRole(i.Edit), i.Expires, had.ID)
		changed = had.Edit != i.Edit
		had.Edit, had.Expires = i.Edit, i.Expires
		return had, false, changed, err
	}
	if err == nil {
		if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE id = ?`, had.ID); err != nil {
			return ShareInvite{}, false, false, err
		}
	}
	_, err = q.Exec(ctx, `INSERT INTO share_invites(id, space_id, page_id, email, email_key, role, invited_by, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, i.SpaceID, i.PageID, i.Email, i.EmailKey, pageRole(i.Edit), i.By, i.Created, i.Expires)
	return i, true, false, err
}

// SetPageInviteRole changes what an invitation gives.
func SetPageInviteRole(ctx context.Context, q Q, id string, edit bool) error {
	res, err := q.Exec(ctx, `UPDATE share_invites SET role = ? WHERE id = ?`, pageRole(edit), id)
	return oneRow(res, err)
}

// DropPageInvite takes an invitation back; ErrNotFound when it is gone.
func DropPageInvite(ctx context.Context, q Q, spaceID, pageID, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM share_invites WHERE id = ? AND space_id = ? AND page_id = ?`, id, spaceID, pageID)
	return oneRow(res, err)
}

// SendPageInvite counts a mail of an invitation; false, and nothing counted,
// when there was one a moment ago, there were InviteMaxSends, or it has ended.
func SendPageInvite(ctx context.Context, q Q, id string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE share_invites SET sent = ?, sends = sends + 1 WHERE id = ? AND sends < ? AND sent <= ? AND expires > ?`,
		ms(now), id, InviteMaxSends, ms(now.Add(-InviteResendAfter)), ms(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// holdsKeys are the keys of the addresses the account holds.
const holdsKeys = `(SELECT e.email_key FROM user_emails e WHERE e.user_id = ? AND e.email_key <> '' AND e.verified = 1 AND e.verified_by <> '` + VerifiedByTenantAdmin + `')`

// notSilenced is the condition on a row of share_invites (its name or alias t)
// that the person (two arguments, the person twice) may know of it: they did not
// block who sent it, or are an active member of the organisation of the space,
// where a block is silence and no more. Listing, opening, accepting and declining
// an invitation all ask it, so none of them says more than another.
func notSilenced(t string) string {
	return `(NOT EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = ? AND b.blocked = ` + t + `.invited_by)
		OR EXISTS (SELECT 1 FROM spaces s JOIN tenant_members m ON m.tenant_id = s.tenant_id
			WHERE s.id = ` + t + `.space_id AND s.personal_of IS NULL AND s.tenant_id <> '` + DefaultTenantID + `' AND m.user_id = ? AND m.state = 'active'))`
}

// SilencedAt says whether the account that holds the address (EmailKey) verified
// has blocked by: nothing is sent there then, and by is not told.
func SilencedAt(ctx context.Context, q Q, key, by string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM user_emails e JOIN person_blocks b ON b.user_id = e.user_id AND b.blocked = ?
		WHERE e.email_key = ? AND e.email_key <> '' AND e.verified = 1 AND e.verified_by <> '`+VerifiedByTenantAdmin+`'`, by, key).Scan(&n)
	return n > 0, err
}

// InviteFor is the invitation to the page that waits for an address the person
// holds verified, and that they did not decline; ErrNotFound for none, and for one
// of somebody they blocked (notSilenced).
func InviteFor(ctx context.Context, q Q, spaceID, pageID, userID string, now time.Time) (ShareInvite, error) {
	return oneInvite(shareInvites(ctx, q, `WHERE i.space_id = ? AND i.page_id = ? AND i.expires > ? AND i.declined = 0 AND i.email_key IN `+holdsKeys+` AND `+notSilenced("i")+`
		AND NOT EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = i.space_id AND n.page_id = i.page_id AND n.user_id = ?)
		ORDER BY i.created DESC, i.id DESC LIMIT 1`, spaceID, pageID, ms(now), userID, userID, userID, userID))
}

// InvitesFor are all of these the person has, the last first, at most limit;
// none for a page they are on by name, which is not offered to them.
func InvitesFor(ctx context.Context, q Q, userID string, now time.Time, limit int) ([]ShareInvite, error) {
	return shareInvites(ctx, q, `WHERE i.page_id <> '' AND i.expires > ? AND i.declined = 0 AND i.email_key IN `+holdsKeys+` AND `+notSilenced("i")+`
		AND NOT EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = i.space_id AND n.page_id = i.page_id AND n.user_id = ?)
		ORDER BY i.created DESC, i.id DESC LIMIT ?`, ms(now), userID, userID, userID, userID, limit)
}

// DeclineInvites hides the invitations to the page from the person.
func DeclineInvites(ctx context.Context, q Q, spaceID, pageID, userID string) error {
	_, err := q.Exec(ctx, `UPDATE share_invites SET declined = 1 WHERE space_id = ? AND page_id = ? AND email_key IN `+holdsKeys+` AND `+notSilenced("share_invites"), spaceID, pageID, userID, userID, userID)
	return err
}

// TakeInvite ends the invitation a person accepted: that row goes, and those to
// other addresses of theirs are not shown to them any more and go on waiting for
// who shares, since a row that vanished would say whose the address is.
func TakeInvite(ctx context.Context, q Q, spaceID, pageID, userID, id string) error {
	if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE id = ? AND space_id = ? AND page_id = ?`, id, spaceID, pageID); err != nil {
		return err
	}
	return hideInvites(ctx, q, spaceID, pageID, userID)
}

// --- the address the others see ------------------------------------------------------

// AppleRelayDomain is where Apple's hidden addresses are: they help nobody to
// recognise a person.
const AppleRelayDomain = "privaterelay.appleid.com"

// ShownEmails are the addresses the people of an organisation see of these
// people, by id: the one they hold on a verified domain of it, the primary first
// and then the oldest; else the primary one, if they hold it and it is on no
// verified domain of another organisation. Whoever has none is not in the answer.
func ShownEmails(ctx context.Context, q Q, tenant string, users []string) (map[string]string, error) {
	out := map[string]string{}
	if tenant == DefaultTenantID || tenant == "" {
		return out, nil
	}
	type addr struct {
		user, email, domain string
		primary             bool
	}
	var all []addr
	domains := map[string]string{} // the organisation that has it verified
	for chunk := range slices.Chunk(users, 200) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := q.Query(ctx, `SELECT user_id, email, email_key, is_primary FROM user_emails WHERE email_key <> '' AND verified = 1 AND verified_by <> '`+VerifiedByTenantAdmin+`'
			AND user_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`) ORDER BY user_id, is_primary DESC, created, email`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a addr
			var key string
			var primary int64
			if err := rows.Scan(&a.user, &a.email, &key, &primary); err != nil {
				rows.Close()
				return nil, err
			}
			a.primary, a.domain = primary != 0, key[strings.LastIndexByte(key, '@')+1:]
			if a.domain == AppleRelayDomain {
				continue
			}
			domains[a.domain] = ""
			all = append(all, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	names := make([]string, 0, len(domains))
	for d := range domains {
		names = append(names, d)
	}
	slices.Sort(names)
	if len(names) == 0 && len(users) > 0 {
		names = []string{""} // asked also of people with no address, so that they take as long
	}
	for chunk := range slices.Chunk(names, 200) {
		args := make([]any, len(chunk))
		for i, d := range chunk {
			args[i] = d
		}
		rows, err := q.Query(ctx, `SELECT domain, tenant_id FROM tenant_domains WHERE verified_at > 0 AND domain IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d, t string
			if err := rows.Scan(&d, &t); err != nil {
				rows.Close()
				return nil, err
			}
			domains[d] = t
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	own := map[string]bool{}
	for _, a := range all {
		switch {
		case own[a.user]:
		case domains[a.domain] == tenant:
			own[a.user], out[a.user] = true, a.email
		case a.primary && domains[a.domain] == "":
			out[a.user] = a.email
		}
	}
	return out, nil
}

// Colleague is an active member of an organisation, as the others see them.
type Colleague struct {
	PersonRef
	Email string // "" for none shown
}

func colleagues(ctx context.Context, q Q, tenant, where string, limit int, args ...any) ([]Colleague, error) {
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name FROM tenant_members m JOIN users u ON u.id = m.user_id
		WHERE m.tenant_id = ? AND m.state = 'active' AND u.deleted_at IS NULL AND u.disabled = 0 AND `+where+` ORDER BY m.name_key, u.id LIMIT ?`, append(append([]any{tenant}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Colleague
	for rows.Next() {
		var c Colleague
		if err := rows.Scan(&c.ID, &c.Username, &c.Name); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FindColleagues finds active members of an organisation by a part of the name,
// the start of the username, or, with emails, a part of the address the others
// see: at most limit, by name.
func FindColleagues(ctx context.Context, q Q, tenant, query string, emails bool, limit int) ([]Colleague, error) {
	name, user := FoldName(query), strings.ToLower(query)
	where, args := `(u.username LIKE ? ESCAPE '\' OR m.name_key LIKE ? ESCAPE '\')`, []any{likeEscape(user) + "%", "%" + likeEscape(name) + "%"}
	if emails {
		where = `(u.username LIKE ? ESCAPE '\' OR m.name_key LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM user_emails e WHERE e.user_id = u.id AND e.verified = 1 AND e.email_key LIKE ? ESCAPE '\'))`
		args = append(args, "%"+likeEscape(user)+"%")
	}
	// More than asked for: some are found by an address that is not shown.
	l, err := colleagues(ctx, q, tenant, where, 3*limit, args...)
	if err != nil || !emails {
		return l[:min(len(l), limit)], err
	}
	if err := fillEmails(ctx, q, tenant, l); err != nil {
		return nil, err
	}
	out := l[:0]
	for _, c := range l {
		if strings.HasPrefix(c.Username, user) || strings.Contains(FoldName(c.Name), name) || strings.Contains(strings.ToLower(c.Email), user) {
			out = append(out, c)
		}
	}
	return out[:min(len(out), limit)], nil
}

func fillEmails(ctx context.Context, q Q, tenant string, l []Colleague) error {
	ids := make([]string, len(l))
	for i, c := range l {
		ids[i] = c.ID
	}
	shown, err := ShownEmails(ctx, q, tenant, ids)
	for i := range l {
		l[i].Email = shown[l[i].ID]
	}
	return err
}

// ColleagueByEmail is the active member of an organisation whose address the
// others see is this one (EmailKey); ErrNotFound for every other address, held by
// somebody or not.
func ColleagueByEmail(ctx context.Context, q Q, tenant, key string) (Colleague, error) {
	l, err := colleagues(ctx, q, tenant, `u.id = (SELECT e.user_id FROM user_emails e WHERE e.email_key = ? AND e.email_key <> '')`, 1, key)
	if err != nil {
		return Colleague{}, err
	}
	// The same statements whether a member has the address: one with a hidden address
	// is told by nothing from an address nobody has.
	if len(l) == 0 {
		l = []Colleague{{}}
	}
	if err := fillEmails(ctx, q, tenant, l); err != nil {
		return Colleague{}, err
	}
	if len(l) == 1 && l[0].ID != "" && storedEmailKey(l[0].Email) == key {
		return l[0], nil
	}
	return Colleague{}, ErrNotFound
}

// PersonByUsername is an account that can sign in; ErrNotFound for every other.
func PersonByUsername(ctx context.Context, q Q, username string) (PersonRef, error) {
	var p PersonRef
	err := q.QueryRow(ctx, `SELECT id, username, name FROM users WHERE username = ? AND deleted_at IS NULL AND disabled = 0`, username).Scan(&p.ID, &p.Username, &p.Name)
	return p, mapNoRows(err)
}

// PersonToShare is the account with the id, or else the username, for me to share a
// page with: one that can sign in, and one me blocked also when it is disabled (gone),
// so that their own block answers alike whatever became of the person. One statement
// whoever it is.
func PersonToShare(ctx context.Context, q Q, me, id, username string) (p PersonRef, gone bool, err error) {
	col, v := "id", id
	if id == "" {
		col, v = "username", username
	}
	var off int64
	err = q.QueryRow(ctx, `SELECT u.id, u.username, u.name, u.disabled FROM users u WHERE u.`+col+` = ? AND u.deleted_at IS NULL
		AND (u.disabled = 0 OR EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = ? AND b.blocked = u.id))`, v, me).Scan(&p.ID, &p.Username, &p.Name, &off)
	return p, off != 0, mapNoRows(err)
}

// EmailHolder is the account that holds the address (EmailKey) verified and can
// sign in; ErrNotFound for none.
func EmailHolder(ctx context.Context, q Q, key string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT u.id FROM user_emails e JOIN users u ON u.id = e.user_id WHERE e.email_key = ? AND e.verified = 1 AND e.verified_by <> '`+VerifiedByTenantAdmin+`'
		AND u.deleted_at IS NULL AND u.disabled = 0 LIMIT 1`, key).Scan(&id)
	return id, mapNoRows(err)
}
