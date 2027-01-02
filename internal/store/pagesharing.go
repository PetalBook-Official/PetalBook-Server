package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// Pages open to more than their space, the links that open them, and who
// opened them by one (schema.sql: page_sharing, share_links, page_openers). Core's
// docs/api.md, "Sharing one page, and links".

// The values of page_sharing.open_to.
const (
	OpenToMembers      = ""
	OpenToOrganization = "organization"
	OpenToSignedIn     = "signedIn"
	OpenToAnyone       = "anyone"
)

// PageStanding is all that decides who may read a page beside the people of its
// space: the space, the page's own choice and its link. A page nobody shared
// has OpenTo "" and no link.
type PageStanding struct {
	TenantID  string
	Personal  bool
	TakenDown bool
	Kept      bool // there is a row of the page
	Gone      bool // and it says that the page was found missing
	Title     string
	OpenTo    string
	Edit      bool   // and that to edit it
	Named     bool   // somebody was added to it by name
	Invited   bool   // an address waits
	LinkID    string // "" for none
	KeyHash   string
	PassRev   string // of the link's password, "" while it never had one
	Password  bool   // and it has one
	Ends      int64  // ms; 0 for none
}

// LinkPass is what somebody without an account holds of a link they opened: its id
// and the PassRev of its password then. It opens the page while it is the link's.
func LinkPass(linkID, passRev string) string {
	if linkID == "" || passRev == "" {
		return linkID
	}
	return linkID + "-" + passRev
}

// LinkOfPass is the id of the link of a pass.
func LinkOfPass(pass string) string {
	id, _, _ := strings.Cut(pass, "-")
	return id
}

// GetPageStanding reads it in one query by primary keys; ErrNotFound for a
// space that is not there.
func GetPageStanding(ctx context.Context, q Q, spaceID, pageID string) (PageStanding, error) {
	var out PageStanding
	var down int64
	var role string
	err := q.QueryRow(ctx, `SELECT s.tenant_id, s.personal_of IS NOT NULL, (SELECT COUNT(*) FROM publish_takedowns d WHERE d.space_id = s.id),
			p.page_id IS NOT NULL, p.gone_at IS NOT NULL, COALESCE(p.title, ''), COALESCE(p.open_to, ''), COALESCE(l.id, ''), COALESCE(l.key_hash, ''), COALESCE(l.pass_rev, ''), COALESCE(l.pass_hash, '') <> '', COALESCE(l.ends, 0), COALESCE(p.open_role, ''),
			EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = s.id AND n.page_id = ?), EXISTS (SELECT 1 FROM share_invites i WHERE i.space_id = s.id AND i.page_id = ?)
		FROM spaces s
		LEFT JOIN page_sharing p ON p.space_id = s.id AND p.page_id = ?
		LEFT JOIN share_links l ON l.space_id = s.id AND l.page_id = ?
		WHERE s.id = ?`, pageID, pageID, pageID, pageID, spaceID).Scan(&out.TenantID, &out.Personal, &down, &out.Kept, &out.Gone, &out.Title, &out.OpenTo, &out.LinkID, &out.KeyHash, &out.PassRev, &out.Password, &out.Ends, &role, &out.Named, &out.Invited)
	out.TakenDown, out.Edit = down > 0, role == OpenRoleEditor
	return out, mapNoRows(err)
}

// SetPageOpenTo stores a page's choice, to read or to edit it, with its title.
func SetPageOpenTo(ctx context.Context, q Q, spaceID, pageID, title, openTo string, edit bool, now time.Time) error {
	role := ""
	if openTo != OpenToMembers {
		role = pageRole(edit)
	}
	_, err := q.Exec(ctx, `INSERT INTO page_sharing(space_id, page_id, title, open_to, open_role, updated) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id, page_id) DO UPDATE SET title = excluded.title, open_to = excluded.open_to, open_role = excluded.open_role, gone_at = NULL, updated = excluded.updated`,
		spaceID, pageID, title, openTo, role, ms(now))
	return err
}

// NotePage keeps a shared page's title, or that the page was found missing
// (gone); nothing for a page with no row.
func NotePage(ctx context.Context, q Q, spaceID, pageID, title string, gone bool, now time.Time) error {
	if gone {
		_, err := q.Exec(ctx, `UPDATE page_sharing SET gone_at = ? WHERE space_id = ? AND page_id = ? AND gone_at IS NULL`, ms(now), spaceID, pageID)
		return err
	}
	_, err := q.Exec(ctx, `UPDATE page_sharing SET title = ?, gone_at = NULL WHERE space_id = ? AND page_id = ? AND (title <> ? OR gone_at IS NOT NULL)`, title, spaceID, pageID, title)
	return err
}

// GonePage is a page that was found missing, and when (ms).
type GonePage struct {
	SpaceID, PageID string
	At              int64
}

// GonePages are the pages noted as missing, by space.
func GonePages(ctx context.Context, q Q) ([]GonePage, error) {
	rows, err := q.Query(ctx, `SELECT space_id, page_id, gone_at FROM page_sharing WHERE gone_at IS NOT NULL ORDER BY space_id, page_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GonePage
	for rows.Next() {
		var p GonePage
		if err := rows.Scan(&p.SpaceID, &p.PageID, &p.At); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PageIsBack forgets that a page was found missing.
func PageIsBack(ctx context.Context, q Q, spaceID, pageID string) error {
	_, err := q.Exec(ctx, `UPDATE page_sharing SET gone_at = NULL WHERE space_id = ? AND page_id = ?`, spaceID, pageID)
	return err
}

// EndGonePage deletes the sharing of a page, blocks included, if it is noted
// as missing since before the time given.
func EndGonePage(ctx context.Context, q Q, spaceID, pageID string, before time.Time) error {
	return Atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM share_links WHERE space_id = ? AND page_id = ? AND EXISTS (SELECT 1 FROM page_sharing p WHERE p.space_id = share_links.space_id AND p.page_id = share_links.page_id AND p.gone_at < ?)`, spaceID, pageID, ms(before)); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE space_id = ? AND page_id = ? AND EXISTS (SELECT 1 FROM page_sharing p WHERE p.space_id = share_invites.space_id AND p.page_id = share_invites.page_id AND p.gone_at < ?)`, spaceID, pageID, ms(before)); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM guest_pages WHERE space_id = ? AND page_id = ? AND EXISTS (SELECT 1 FROM page_sharing p WHERE p.space_id = guest_pages.space_id AND p.page_id = guest_pages.page_id AND p.gone_at < ?)`, spaceID, pageID, ms(before)); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM page_sharing WHERE space_id = ? AND page_id = ? AND gone_at < ?`, spaceID, pageID, ms(before))
		return err
	})
}

// SharedAmong are those of the pages that are open to somebody, have a link, or
// were shared with somebody by name or address.
func SharedAmong(ctx context.Context, q Q, spaceID string, pages []string) ([]string, error) {
	var out []string
	for chunk := range slices.Chunk(pages, 500) {
		in := `(` + strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",") + `)`
		args := make([]any, 0, 4*len(chunk)+4)
		for range 4 {
			args = append(args, spaceID)
			for _, id := range chunk {
				args = append(args, id)
			}
		}
		l, err := stringColumn(ctx, q, `SELECT page_id FROM page_sharing WHERE space_id = ? AND page_id IN `+in+` AND open_to <> ''
			UNION SELECT page_id FROM share_links WHERE space_id = ? AND page_id IN `+in+`
			UNION SELECT page_id FROM page_shares WHERE space_id = ? AND page_id IN `+in+`
			UNION SELECT page_id FROM share_invites WHERE space_id = ? AND page_id IN `+in, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}

// EndPageSharing makes a page one for the people of its space only and deletes
// its link, the people added by name and the invitations. Who is blocked stays so.
func EndPageSharing(ctx context.Context, q Q, spaceID, pageID string, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE page_sharing SET open_to = '', open_role = '', updated = ? WHERE space_id = ? AND page_id = ? AND open_to <> ''`, ms(now), spaceID, pageID); err != nil {
		return err
	}
	for _, table := range []string{"page_shares", "share_invites"} {
		if _, err := q.Exec(ctx, `DELETE FROM `+table+` WHERE space_id = ? AND page_id = ?`, spaceID, pageID); err != nil {
			return err
		}
	}
	return DeletePageLink(ctx, q, spaceID, pageID)
}

// What the sharing of a page that was deleted still gave the author of a draft of
// it (drafts.shared).
const (
	KeptByPage    = 1 // the page
	KeptOfOrg     = 2 // only with the organisation's proof
	KeptWithTitle = 4 // its title to change
)

// ForgetSharedDrafts takes back what KeepSharedDraft wrote for the pages: they came
// back since, and are deleted again.
func ForgetSharedDrafts(ctx context.Context, q Q, spaceID string, pages []string) error {
	for chunk := range slices.Chunk(pages, 500) {
		args := []any{spaceID}
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := q.Exec(ctx, `UPDATE drafts SET shared = 0 WHERE space_id = ? AND shared <> 0 AND page_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// DraftAuthors are the people who have a draft of the page.
func DraftAuthors(ctx context.Context, q Q, spaceID, pageID string) ([]string, error) {
	return stringColumn(ctx, q, `SELECT user_id FROM drafts WHERE space_id = ? AND page_id = ? ORDER BY user_id`, spaceID, pageID)
}

// KeepSharedDraft writes what the page, which is gone, gave the author of a draft.
func KeepSharedDraft(ctx context.Context, q Q, spaceID, pageID, userID string, kept int) error {
	_, err := q.Exec(ctx, `UPDATE drafts SET shared = ? WHERE space_id = ? AND page_id = ? AND user_id = ? AND shared <> ?`, kept, spaceID, pageID, userID, kept)
	return err
}

// SharedDraftKept is what KeepSharedDraft wrote, 0 also when there is no draft.
func SharedDraftKept(ctx context.Context, q Q, spaceID, pageID, userID string) (int, error) {
	var kept int
	err := q.QueryRow(ctx, `SELECT shared FROM drafts WHERE space_id = ? AND page_id = ? AND user_id = ?`, spaceID, pageID, userID).Scan(&kept)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return kept, err
}

// clearSpaceSharing forgets the sharing of a space's pages, blocks included: the
// space is going to other people, those of the organisation to. Whoever was added
// to a page by name and is one of them stays.
func clearSpaceSharing(ctx context.Context, q Q, spaceID, to string) error {
	for _, stmt := range []string{
		`DELETE FROM share_links WHERE space_id = ?`,
		`DELETE FROM page_openers WHERE space_id = ?`,
		`DELETE FROM share_invites WHERE space_id = ?`,
		`DELETE FROM space_invites WHERE space_id = ?`, // the people of another place answer for themselves
		`UPDATE drafts SET shared = 0 WHERE space_id = ? AND shared <> 0`,
	} {
		if _, err := q.Exec(ctx, stmt, spaceID); err != nil {
			return err
		}
	}
	if _, err := q.Exec(ctx, `DELETE FROM page_shares WHERE space_id = ? AND NOT EXISTS (SELECT 1 FROM tenant_members m WHERE m.tenant_id = ? AND m.user_id = page_shares.user_id)`, spaceID, to); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE page_sharing SET open_to = '', open_role = '' WHERE space_id = ?`, spaceID); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM page_sharing WHERE space_id = ? AND `+saysNothing, spaceID)
	return err
}

// saysNothing is a row of page_sharing that nothing needs.
const saysNothing = `open_to = '' AND NOT EXISTS (SELECT 1 FROM page_openers o WHERE o.space_id = page_sharing.space_id AND o.page_id = page_sharing.page_id)
	AND NOT EXISTS (SELECT 1 FROM page_shares n WHERE n.space_id = page_sharing.space_id AND n.page_id = page_sharing.page_id)`

// ShareLink is a row of share_links.
type ShareLink struct {
	ID, SpaceID, PageID string
	KeyHash, KeySealed  string
	Ends, Used          int64 // ms; 0 for none
	CreatedBy           string
	// PassHash is the hash of the password the link asks for, "" for none; PassRev is
	// another one after every change of it.
	PassHash, PassRev string
}

const shareLinkCols = `id, space_id, page_id, key_hash, key_sealed, COALESCE(ends, 0), used, created_by, pass_hash, pass_rev`

func scanShareLink(row *sql.Row) (ShareLink, error) {
	var l ShareLink
	err := row.Scan(&l.ID, &l.SpaceID, &l.PageID, &l.KeyHash, &l.KeySealed, &l.Ends, &l.Used, &l.CreatedBy, &l.PassHash, &l.PassRev)
	return l, mapNoRows(err)
}

// GetShareLink is the link with this id, ErrNotFound for none.
func GetShareLink(ctx context.Context, q Q, id string) (ShareLink, error) {
	return scanShareLink(q.QueryRow(ctx, `SELECT `+shareLinkCols+` FROM share_links WHERE id = ?`, id))
}

// PageLink is the link of a page, ErrNotFound for none.
func PageLink(ctx context.Context, q Q, spaceID, pageID string) (ShareLink, error) {
	return scanShareLink(q.QueryRow(ctx, `SELECT `+shareLinkCols+` FROM share_links WHERE space_id = ? AND page_id = ?`, spaceID, pageID))
}

// InsertShareLink stores a new link.
func InsertShareLink(ctx context.Context, q Q, l ShareLink, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO share_links(id, space_id, page_id, key_hash, key_sealed, ends, used, created, created_by, pass_hash, pass_rev) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.ID, l.SpaceID, l.PageID, l.KeyHash, l.KeySealed, nullZero(l.Ends), l.Used, ms(now), l.CreatedBy, l.PassHash, l.PassRev)
	return err
}

// nullZero is a moment as it is stored, NULL for none.
func nullZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// DeletePageLink deletes the link of a page, if it has one.
func DeletePageLink(ctx context.Context, q Q, spaceID, pageID string) error {
	_, err := q.Exec(ctx, `DELETE FROM share_links WHERE space_id = ? AND page_id = ?`, spaceID, pageID)
	return err
}

// SetLinkEnds sets when a link ends (0: never); ErrNotFound when it is gone.
func SetLinkEnds(ctx context.Context, q Q, id string, ends int64) error {
	res, err := q.Exec(ctx, `UPDATE share_links SET ends = ? WHERE id = ?`, nullZero(ends), id)
	return oneRow(res, err)
}

// SetLinkPassword stores the hash of a link's password ("" takes it away) with its
// new rev, which lets in nobody who came before; ErrNotFound when the link is gone.
func SetLinkPassword(ctx context.Context, q Q, id, hash, rev string) error {
	res, err := q.Exec(ctx, `UPDATE share_links SET pass_hash = ?, pass_rev = ? WHERE id = ?`, hash, rev, id)
	return oneRow(res, err)
}

// UseLink notes that a link was opened, at most once a day.
func UseLink(ctx context.Context, q Q, id string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE share_links SET used = ? WHERE id = ? AND used < ?`, ms(now), id, ms(now.Add(-24*time.Hour)))
	return err
}

// HasOpenedPages says whether anyone can open a page of the space by a link
// that was opened since then.
func HasOpenedPages(ctx context.Context, q Q, spaceID string, since time.Time) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `SELECT 1 FROM share_links l JOIN page_sharing p ON p.space_id = l.space_id AND p.page_id = l.page_id
		WHERE l.space_id = ? AND l.used >= ? AND p.open_to = 'anyone' LIMIT 1`, spaceID, ms(since)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Opener is a person who opened a page by a link.
type Opener struct {
	UserID, Username, Name string
	LinkID                 string
	Opened                 int64
	Blocked                bool
}

// NoteOpener records that the person opened the page by the link, as it was when
// they did (passRev). It reports false, and changes nothing, for one who is blocked.
func NoteOpener(ctx context.Context, q Q, spaceID, pageID, userID, linkID, passRev string, now time.Time) (bool, error) {
	res, err := q.Exec(ctx, `INSERT INTO page_openers(space_id, page_id, user_id, link_id, pass_rev, opened) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id, page_id, user_id) DO UPDATE SET link_id = excluded.link_id, pass_rev = excluded.pass_rev, opened = excluded.opened WHERE page_openers.blocked = 0`,
		spaceID, pageID, userID, linkID, passRev, ms(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// GetOpener is the pass (LinkPass) by which the person opened the page ("" for none)
// and whether they are blocked.
func GetOpener(ctx context.Context, q Q, spaceID, pageID, userID string) (pass string, blocked bool, err error) {
	var b int64
	var link, rev string
	err = q.QueryRow(ctx, `SELECT link_id, pass_rev, blocked FROM page_openers WHERE space_id = ? AND page_id = ? AND user_id = ?`, spaceID, pageID, userID).Scan(&link, &rev, &b)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return LinkPass(link, rev), b != 0, err
}

// BlockOpener blocks a person of the page's list, or ends the block; it reports
// false when nothing changed and ErrNotFound for a person who is not in it.
func BlockOpener(ctx context.Context, q Q, spaceID, pageID, userID string, on bool) (bool, error) {
	_, was, err := GetOpener(ctx, q, spaceID, pageID, userID)
	if err != nil {
		return false, err
	}
	res, err := q.Exec(ctx, `UPDATE page_openers SET blocked = ? WHERE space_id = ? AND page_id = ? AND user_id = ?`, b2i(on), spaceID, pageID, userID)
	if err := oneRow(res, err); err != nil {
		return false, err
	}
	return was != on, nil
}

// DropOpener forgets that the person opened the page; ErrNotFound when there is
// nothing to forget. A block stays.
func DropOpener(ctx context.Context, q Q, spaceID, pageID, userID string) error {
	res, err := q.Exec(ctx, `DELETE FROM page_openers WHERE space_id = ? AND page_id = ? AND user_id = ? AND blocked = 0`, spaceID, pageID, userID)
	return oneRow(res, err)
}

// CountOpeners is how many people have the page by this link as it is now, at most max.
func CountOpeners(ctx context.Context, q Q, spaceID, pageID, linkID, passRev string, max int) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM (SELECT 1 AS one FROM page_openers WHERE space_id = ? AND page_id = ? AND link_id = ? AND pass_rev = ? AND blocked = 0 LIMIT ?) t`, spaceID, pageID, linkID, passRev, max).Scan(&n)
	return n, err
}

// ListOpeners are the people who have the page by this link as it is now and those who are
// blocked, the last to open it first, after the place (at, user) of the last
// one listed (0 for the start).
func ListOpeners(ctx context.Context, q Q, spaceID, pageID, linkID, passRev string, at int64, user string, limit int) ([]Opener, error) {
	where, args := ``, []any{spaceID, pageID, linkID, passRev}
	if at != 0 {
		where = ` AND (o.opened < ? OR o.opened = ? AND o.user_id < ?)`
		args = append(args, at, at, user)
	}
	rows, err := q.Query(ctx, `SELECT o.user_id, u.username, u.name, o.link_id, o.opened, o.blocked FROM page_openers o JOIN users u ON u.id = o.user_id
		WHERE o.space_id = ? AND o.page_id = ? AND (o.link_id = ? AND o.pass_rev = ? OR o.blocked = 1) AND u.deleted_at IS NULL`+where+`
		ORDER BY o.opened DESC, o.user_id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Opener
	for rows.Next() {
		var o Opener
		var b int64
		if err := rows.Scan(&o.UserID, &o.Username, &o.Name, &o.LinkID, &o.Opened, &b); err != nil {
			return nil, err
		}
		o.Blocked = b != 0
		out = append(out, o)
	}
	return out, rows.Err()
}

// OpenedPage is a page somebody opened by a link, or was added to by name.
type OpenedPage struct {
	SpaceID, SpaceName, PageID, Title string
	Opened                            int64
	By                                string // the name of who added them
}

func openedPages(ctx context.Context, q Q, query string, args ...any) ([]OpenedPage, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpenedPage
	for rows.Next() {
		var p OpenedPage
		if err := rows.Scan(&p.SpaceID, &p.SpaceName, &p.PageID, &p.Title, &p.Opened); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const openedFrom = ` FROM page_openers o JOIN page_sharing p ON p.space_id = o.space_id AND p.page_id = o.page_id
	JOIN share_links l ON l.id = o.link_id AND l.pass_rev = o.pass_rev JOIN spaces s ON s.id = o.space_id
	WHERE o.user_id = ? AND o.blocked = 0 AND p.gone_at IS NULL`

// OpenedInTenant are the pages of the organisation's spaces the person opened
// by a link that is still theirs: how many, and the last ones opened.
func OpenedInTenant(ctx context.Context, q Q, tenant, userID string, limit int) (int, []OpenedPage, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*)`+openedFrom+` AND s.tenant_id = ?`, userID, tenant).Scan(&n); err != nil || n == 0 {
		return 0, nil, err
	}
	l, err := openedPages(ctx, q, `SELECT o.space_id, s.name, o.page_id, p.title, o.opened`+openedFrom+` AND s.tenant_id = ?
		ORDER BY o.opened DESC, o.space_id DESC, o.page_id DESC LIMIT ?`, userID, tenant, limit)
	return n, l, err
}

// dropOpenedIn forgets what the person opened by a link in the organisation's
// spaces. A block stays.
func dropOpenedIn(ctx context.Context, q Q, tenant, userID string) error {
	_, err := q.Exec(ctx, `DELETE FROM page_openers WHERE user_id = ? AND blocked = 0 AND space_id IN (SELECT id FROM spaces WHERE tenant_id = ?)`, userID, tenant)
	return err
}

// SweepPageSharing deletes what nothing uses any more: the record of who opened
// a link that is gone or has another password since (not a block), invitations that ended InviteEndedKeep ago,
// and rows that say nothing.
func SweepPageSharing(ctx context.Context, q Q, now time.Time) error {
	return Atomically(ctx, q, func(q Q) error {
		if _, err := q.Exec(ctx, `DELETE FROM page_openers WHERE blocked = 0 AND NOT EXISTS (SELECT 1 FROM share_links l WHERE l.id = page_openers.link_id AND l.pass_rev = page_openers.pass_rev)`); err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM share_invites WHERE expires < ?`, ms(now.Add(-InviteEndedKeep))); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM page_sharing WHERE `+saysNothing)
		return err
	})
}

// CountSpaceMembers is how many people are members of a space themselves.
func CountSpaceMembers(ctx context.Context, q Q, spaceID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM space_members WHERE space_id = ?`, spaceID).Scan(&n)
	return n, err
}
