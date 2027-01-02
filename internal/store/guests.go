package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"time"
)

// Editing a page without an account (schema.sql: guest_pages, guest_drafts,
// guest_log; Core's docs/api.md, "Editing without signing in"). Nothing here
// deletes a guest's text to make room: only its own writer, somebody who can edit
// the page, and the end of GuestHeldKeep do.

const (
	// GuestHeldKeep is how long a text that waits for a person is kept.
	GuestHeldKeep = 30 * 24 * time.Hour
	// GuestPageBytes is what guests may write into a page before somebody allows more.
	GuestPageBytes = 50 << 20
)

// Why a guest's text is held.
const (
	GuestHeldConflict = "conflict" // somebody else changed the same passage
	GuestHeldAccess   = "access"   // guests may not change the page any more
	GuestHeldContent  = "content"  // a save of it would be refused
)

// GuestDraft is a text a guest typed and that is not in the page.
type GuestDraft struct {
	SpaceID, PageID, GuestID string
	Pass                     string // LinkPass
	BaseRev, Version         string
	Created, Updated         time.Time
	Held                     time.Time // zero: it waits for Due
	Why                      string
	Due                      time.Time
	Body                     string
}

// GuestDraftConflict: the stored text is not the one the caller meant to replace.
// Current is nil when there is none.
type GuestDraftConflict struct{ Current *GuestDraft }

func (*GuestDraftConflict) Error() string { return "the guest's text is another one" }

func didChange(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

const guestDraftCols = `space_id, page_id, guest_id, link_id, base_rev, version, created, updated, held, why, due, body`

func scanGuestDraft(row interface{ Scan(...any) error }) (*GuestDraft, error) {
	var d GuestDraft
	var created, updated, held, due int64
	if err := row.Scan(&d.SpaceID, &d.PageID, &d.GuestID, &d.Pass, &d.BaseRev, &d.Version, &created, &updated, &held, &d.Why, &due, &d.Body); err != nil {
		return nil, mapNoRows(err)
	}
	d.Created, d.Updated, d.Due = time.UnixMilli(created), time.UnixMilli(updated), time.UnixMilli(due)
	if held != 0 {
		d.Held = time.UnixMilli(held)
	}
	return &d, nil
}

// GetGuestDraft is the text a guest has of a page; ErrNotFound for none.
func GetGuestDraft(ctx context.Context, q Q, spaceID, pageID, guestID string) (*GuestDraft, error) {
	return scanGuestDraft(q.QueryRow(ctx, `SELECT `+guestDraftCols+` FROM guest_drafts WHERE space_id = ? AND page_id = ? AND guest_id = ?`, spaceID, pageID, guestID))
}

// PutGuestDraft stores a guest's text in place of the version prev ("" for none),
// to be written idle after this, and at the latest max after the first of it. A held one that
// its own guest replaces waits again. A *GuestDraftConflict when prev is not what is stored.
func PutGuestDraft(ctx context.Context, q Q, in GuestDraft, prev string, idle, max time.Duration) (*GuestDraft, error) {
	in.Version, in.Held, in.Why = rand.Text(), time.Time{}, ""
	now, latest := ms(in.Updated), ms(in.Updated.Add(max))
	in.Due = in.Updated.Add(idle)
	var n int64
	if prev == "" {
		in.Created = in.Updated
		res, err := q.Exec(ctx, `INSERT INTO guest_drafts(space_id, page_id, guest_id, link_id, base_rev, version, created, updated, due, bytes, body)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (space_id, page_id, guest_id) DO NOTHING`,
			in.SpaceID, in.PageID, in.GuestID, in.Pass, in.BaseRev, in.Version, now, now, min(ms(in.Due), latest), len(in.Body), in.Body)
		if err != nil {
			return nil, err
		}
		if n, err = res.RowsAffected(); err != nil {
			return nil, err
		}
	} else {
		// One that was held begins anew: it is another attempt.
		res, err := q.Exec(ctx, `UPDATE guest_drafts SET link_id = ?, base_rev = ?, version = ?, updated = ?, bytes = ?, body = ?,
				created = CASE WHEN held <> 0 THEN ? ELSE created END,
				due = CASE WHEN held <> 0 OR created + ? > ? THEN ? ELSE created + ? END, held = 0, why = ''
			WHERE space_id = ? AND page_id = ? AND guest_id = ? AND version = ?`,
			in.Pass, in.BaseRev, in.Version, now, len(in.Body), in.Body, now, max.Milliseconds(), ms(in.Due), ms(in.Due), max.Milliseconds(),
			in.SpaceID, in.PageID, in.GuestID, prev)
		if err != nil {
			return nil, err
		}
		if n, err = res.RowsAffected(); err != nil {
			return nil, err
		}
	}
	cur, err := GetGuestDraft(ctx, q, in.SpaceID, in.PageID, in.GuestID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if n == 0 {
		return nil, &GuestDraftConflict{cur}
	}
	if cur == nil || cur.Version != in.Version { // replaced again or written into the page meanwhile
		return &in, nil
	}
	return cur, nil
}

// HoldGuestDraft puts that version aside for a person to look at; false when it is
// not the stored one any more, or is held already.
func HoldGuestDraft(ctx context.Context, q Q, d GuestDraft, why string, now time.Time) (bool, error) {
	return didChange(q.Exec(ctx, `UPDATE guest_drafts SET held = ?, why = ? WHERE space_id = ? AND page_id = ? AND guest_id = ? AND version = ? AND held = 0`,
		ms(now), why, d.SpaceID, d.PageID, d.GuestID, d.Version))
}

// DelayGuestDraft sets when that version is tried again; false when it is not the stored
// one any more, is held, or somebody else set that since d was read.
func DelayGuestDraft(ctx context.Context, q Q, d GuestDraft, due time.Time) (bool, error) {
	return didChange(q.Exec(ctx, `UPDATE guest_drafts SET due = ? WHERE space_id = ? AND page_id = ? AND guest_id = ? AND version = ? AND held = 0 AND due = ?`,
		ms(due), d.SpaceID, d.PageID, d.GuestID, d.Version, ms(d.Due)))
}

// DeleteGuestDraft deletes that version of a guest's text, held or not; false when
// it is not there.
func DeleteGuestDraft(ctx context.Context, q Q, spaceID, pageID, guestID, version string) (bool, error) {
	return didChange(q.Exec(ctx, `DELETE FROM guest_drafts WHERE space_id = ? AND page_id = ? AND guest_id = ? AND version = ?`, spaceID, pageID, guestID, version))
}

// DeleteHeldGuestDraft deletes that version of a held text; false when it is not there, or
// not held any more.
func DeleteHeldGuestDraft(ctx context.Context, q Q, spaceID, pageID, guestID, version string) (bool, error) {
	return didChange(q.Exec(ctx, `DELETE FROM guest_drafts WHERE space_id = ? AND page_id = ? AND guest_id = ? AND version = ? AND held <> 0`, spaceID, pageID, guestID, version))
}

// HeldGuestDrafts are the held texts of a page, oldest first.
func HeldGuestDrafts(ctx context.Context, q Q, spaceID, pageID string, limit int) ([]GuestDraft, error) {
	rows, err := q.Query(ctx, `SELECT `+guestDraftCols+` FROM guest_drafts WHERE space_id = ? AND page_id = ? AND held <> 0 ORDER BY held, guest_id LIMIT ?`, spaceID, pageID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GuestDraft
	for rows.Next() {
		d, err := scanGuestDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// WaitingGuestDraft is a text that is not held, without the text.
type WaitingGuestDraft struct {
	SpaceID, PageID, GuestID string
	Due                      time.Time
}

// WaitingGuestDrafts are the texts that are to be written into their pages, the one
// that is due first at the front.
func WaitingGuestDrafts(ctx context.Context, q Q, limit int) ([]WaitingGuestDraft, error) {
	rows, err := q.Query(ctx, `SELECT space_id, page_id, guest_id, due FROM guest_drafts WHERE held = 0 ORDER BY due, space_id, page_id, guest_id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitingGuestDraft
	for rows.Next() {
		var d WaitingGuestDraft
		var due int64
		if err := rows.Scan(&d.SpaceID, &d.PageID, &d.GuestID, &due); err != nil {
			return nil, err
		}
		d.Due = time.UnixMilli(due)
		out = append(out, d)
	}
	return out, rows.Err()
}

// GuestRoom is how much there is of what the limits of guests count.
type GuestRoom struct {
	Waiting                       int // texts to be written, on the whole server
	Held, HeldInSpace, HeldOfPage int
	HeldBytes                     int64
	PageWaiting, SpaceWaiting     int
	PageBytes, PageBytesMax       int64 // written into the page, and how much may be
}

// GetGuestRoom counts it for a page.
func GetGuestRoom(ctx context.Context, q Q, spaceID, pageID string) (GuestRoom, error) {
	r := GuestRoom{PageBytesMax: GuestPageBytes}
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN held = 0 THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN held <> 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN held <> 0 THEN bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN held <> 0 AND space_id = ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN held <> 0 AND space_id = ? AND page_id = ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN held = 0 AND space_id = ? AND page_id = ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN held = 0 AND space_id = ? THEN 1 ELSE 0 END), 0) FROM guest_drafts`,
		spaceID, spaceID, pageID, spaceID, pageID, spaceID).Scan(&r.Waiting, &r.Held, &r.HeldBytes, &r.HeldInSpace, &r.HeldOfPage, &r.PageWaiting, &r.SpaceWaiting)
	if err != nil {
		return r, err
	}
	err = q.QueryRow(ctx, `SELECT bytes, bytes_max FROM guest_pages WHERE space_id = ? AND page_id = ?`, spaceID, pageID).Scan(&r.PageBytes, &r.PageBytesMax)
	if err = mapNoRows(err); errors.Is(err, ErrNotFound) {
		err = nil
	}
	return r, err
}

// GuestMark says that guests changed a page since somebody last looked.
type GuestMark struct {
	Before      string // the version before their first change; "" for no mark
	Since, Last time.Time
}

// GetGuestMark is the mark of a page, the zero one for none.
func GetGuestMark(ctx context.Context, q Q, spaceID, pageID string) (GuestMark, error) {
	var out GuestMark
	var since, last int64
	err := mapNoRows(q.QueryRow(ctx, `SELECT before, since, last FROM guest_pages WHERE space_id = ? AND page_id = ? AND before <> ''`, spaceID, pageID).Scan(&out.Before, &since, &last))
	if errors.Is(err, ErrNotFound) {
		return GuestMark{}, nil
	}
	out.Since, out.Last = time.UnixMilli(since), time.UnixMilli(last)
	return out, err
}

// NoteGuestWrite keeps that a guest's text of so many bytes was written into the page,
// whose version before it was before.
func NoteGuestWrite(ctx context.Context, q Q, spaceID, pageID, before string, bytes int, now time.Time) error {
	_, err := q.Exec(ctx, `INSERT INTO guest_pages(space_id, page_id, before, since, last, bytes, bytes_max) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (space_id, page_id) DO UPDATE SET
			before = CASE WHEN guest_pages.before = '' THEN excluded.before ELSE guest_pages.before END,
			since = CASE WHEN guest_pages.before = '' THEN excluded.since ELSE guest_pages.since END,
			last = excluded.last, bytes = guest_pages.bytes + excluded.bytes`, spaceID, pageID, before, ms(now), ms(now), bytes, GuestPageBytes)
	return err
}

// ClearGuestMark takes the mark away that the caller saw; false when guests wrote
// since, or there is none.
func ClearGuestMark(ctx context.Context, q Q, spaceID, pageID string, seen GuestMark) (bool, error) {
	return didChange(q.Exec(ctx, `UPDATE guest_pages SET before = '', since = 0 WHERE space_id = ? AND page_id = ? AND before = ? AND last = ?`, spaceID, pageID, seen.Before, ms(seen.Last)))
}

// AllowMoreGuests lets guests write another GuestPageBytes into the page from now.
func AllowMoreGuests(ctx context.Context, q Q, spaceID, pageID string) error {
	_, err := q.Exec(ctx, `UPDATE guest_pages SET bytes_max = bytes + ? WHERE space_id = ? AND page_id = ?`, GuestPageBytes, spaceID, pageID)
	return err
}

// GuestLogRow is a guest who began to edit a page (Rev ""), or a text written into it.
type GuestLogRow struct {
	ID                                         string
	TenantID, SpaceID, PageID, LinkID, GuestID string
	Rev                                        string
	Bytes                                      int
	IP                                         string
}

// At is when it was.
func (r GuestLogRow) At() time.Time {
	if len(r.ID) < 12 {
		return time.Time{}
	}
	n, _ := strconv.ParseInt(r.ID[:12], 16, 64)
	return time.UnixMilli(n)
}

// LogGuest adds a row, made at now. With join a text goes into the latest row of the
// same guest on the same page instead, when there is one: for a log that is full. It
// says whether a row was added.
func LogGuest(ctx context.Context, q Q, r GuestLogRow, join bool, now time.Time) (bool, error) {
	if join && r.Rev != "" {
		done, err := didChange(q.Exec(ctx, `UPDATE guest_log SET rev = ?, bytes = bytes + ? WHERE id = (SELECT MAX(id) FROM guest_log
			WHERE tenant_id = ? AND id >= ? AND space_id = ? AND page_id = ? AND guest_id = ?)`,
			r.Rev, r.Bytes, r.TenantID, AuditIDBefore(now.Add(-24*time.Hour)), r.SpaceID, r.PageID, r.GuestID))
		if done || err != nil {
			return false, err
		}
	}
	_, err := q.Exec(ctx, `INSERT INTO guest_log(id, tenant_id, space_id, page_id, link_id, guest_id, rev, bytes, ip) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		NewNotificationID(now), r.TenantID, r.SpaceID, r.PageID, r.LinkID, r.GuestID, r.Rev, r.Bytes, r.IP)
	return err == nil, err
}

// CountGuestLog is how many rows the log has.
func CountGuestLog(ctx context.Context, q Q) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM guest_log`).Scan(&n)
	return n, err
}

// ListGuestLog is the log of the organisation in scope, or of all, newest first, before the id of a
// cursor ("" from the start).
func ListGuestLog(ctx context.Context, q Q, sc Scope, before string, limit int) ([]GuestLogRow, error) {
	where, args := `1 = 1`, []any{}
	if !sc.All() {
		where, args = `tenant_id = ?`, append(args, sc.Tenant())
	}
	if before != "" {
		where, args = where+` AND id < ?`, append(args, before)
	}
	rows, err := q.Query(ctx, `SELECT id, tenant_id, space_id, page_id, link_id, guest_id, rev, bytes, ip FROM guest_log WHERE `+where+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GuestLogRow
	for rows.Next() {
		var r GuestLogRow
		if err := rows.Scan(&r.ID, &r.TenantID, &r.SpaceID, &r.PageID, &r.LinkID, &r.GuestID, &r.Rev, &r.Bytes, &r.IP); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GuestTextsOfSpace are the texts of all guests in a space, waiting and held.
func GuestTextsOfSpace(ctx context.Context, q Q, spaceID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT body FROM guest_drafts WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, rows.Err()
}

// SweepGuests deletes the log from before logBefore and the held texts whose time is over.
func SweepGuests(ctx context.Context, q Q, logBefore, now time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM guest_log WHERE id < ?`, AuditIDBefore(logBefore)); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM guest_drafts WHERE held <> 0 AND held < ?`, ms(now.Add(-GuestHeldKeep)))
	return err
}

// HeldGuestTexts are the texts of guests that wait for a person, in one page or space.
type HeldGuestTexts struct {
	SpaceID, PageID string // PageID is "" for a whole space
	Count           int
	Bytes           int64
	Oldest          time.Time // zero for none
	MostOfPage      int       // the most that one page has
	Written         bool      // guests wrote as much into the page as they may
}

// HeldGuestPages are the pages of a space that have some, the most first, and then those
// that guests wrote as much into as they may.
func HeldGuestPages(ctx context.Context, q Q, spaceID string, limit int) ([]HeldGuestTexts, error) {
	out, err := heldGuestTexts(ctx, q, `SELECT space_id, page_id, COUNT(*) AS n, SUM(bytes), MIN(held), COUNT(*) FROM guest_drafts
		WHERE held <> 0 AND space_id = ? GROUP BY space_id, page_id ORDER BY n DESC, page_id LIMIT ?`, spaceID, limit)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT page_id FROM guest_pages WHERE space_id = ? AND bytes >= bytes_max ORDER BY page_id LIMIT ?`, spaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var page string
		if err := rows.Scan(&page); err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(out, func(h HeldGuestTexts) bool { return h.PageID == page }); i >= 0 {
			out[i].Written = true
		} else if len(out) < limit {
			out = append(out, HeldGuestTexts{SpaceID: spaceID, PageID: page, Written: true})
		}
	}
	return out, rows.Err()
}

// HeldGuestSpaces are the spaces that have some, the most bytes first.
func HeldGuestSpaces(ctx context.Context, q Q, limit int) ([]HeldGuestTexts, error) {
	return heldGuestTexts(ctx, q, `SELECT space_id, '', SUM(n), SUM(b) AS size, MIN(since), MAX(n) FROM (
			SELECT space_id, COUNT(*) AS n, SUM(bytes) AS b, MIN(held) AS since FROM guest_drafts
			WHERE held <> 0 GROUP BY space_id, page_id) AS pages
		GROUP BY space_id ORDER BY size DESC, space_id LIMIT ?`, limit)
}

func heldGuestTexts(ctx context.Context, q Q, query string, args ...any) ([]HeldGuestTexts, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HeldGuestTexts
	for rows.Next() {
		var h HeldGuestTexts
		var at int64
		if err := rows.Scan(&h.SpaceID, &h.PageID, &h.Count, &h.Bytes, &at, &h.MostOfPage); err != nil {
			return nil, err
		}
		h.Oldest = time.UnixMilli(at)
		out = append(out, h)
	}
	return out, rows.Err()
}

// AnyGuestText says whether the site has a text of a guest, or a page guests wrote into.
func AnyGuestText(ctx context.Context, q Q) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT CASE WHEN EXISTS (SELECT 1 FROM guest_drafts) OR EXISTS (SELECT 1 FROM guest_pages) THEN 1 ELSE 0 END`).Scan(&n)
	return n != 0, err
}

// DeleteHeldGuestTexts deletes the held texts of a space that were put aside until then,
// and says how many.
func DeleteHeldGuestTexts(ctx context.Context, q Q, spaceID string, until time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM guest_drafts WHERE held <> 0 AND held <= ? AND space_id = ?`, ms(until), spaceID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
