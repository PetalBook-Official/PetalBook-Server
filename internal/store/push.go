package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"petalbook.app/core/client/push"
)

// Notices to closed apps and browsers (Core's docs/api.md, "Push"): where a person is
// reached (push_targets), what they chose (users.push) and which rows of the
// notification centre are still to be sent (notifications.push_at). internal/push sends.

// The kinds of push target: the service that reaches it.
const (
	PushAPNs        = "apns"
	PushAPNsSandbox = "apns_sandbox"
	PushFCM         = "fcm"
	PushWeb         = "webpush"
)

const (
	// PushWait is how long a notice waits before it is pushed: one read meanwhile is not sent.
	PushWait = 10 * time.Second
	// MaxPushTargets is how many addresses one person has; a new one drops the oldest.
	MaxPushTargets = 10
)

// PushTarget is one address of an app or a browser.
type PushTarget struct {
	ID, UserID, Kind, Address string
	// DeviceID is set for an app's address, SessionID for a browser's.
	DeviceID, SessionID string
	// Keys are the device's public key and secret, sealed.
	Keys string
	// AsOf and Until say what a phone reminds of itself (zero: nothing, and all).
	AsOf, Until, Created time.Time
}

// PushTargetID names the row of an address: one address belongs to one device or browser.
func PushTargetID(kind, address string) string {
	h := sha256.Sum256([]byte(kind + "\x00" + address))
	return hex.EncodeToString(h[:16])
}

const pushTargetCols = `id, user_id, kind, address, device_id, session_id, keys, reminders_as_of, reminders_until, created`

func pushTargets(ctx context.Context, q Q, rest string, args ...any) ([]PushTarget, error) {
	rows, err := q.Query(ctx, `SELECT `+pushTargetCols+` FROM push_targets `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushTarget
	for rows.Next() {
		var t PushTarget
		var session sql.NullString
		var asOf, until, created int64
		if err := rows.Scan(&t.ID, &t.UserID, &t.Kind, &t.Address, &t.DeviceID, &session, &t.Keys, &asOf, &until, &created); err != nil {
			return nil, err
		}
		t.SessionID, t.Created = session.String, fromMS(created)
		if asOf != 0 {
			t.AsOf = fromMS(asOf)
		}
		if until != 0 {
			t.Until = fromMS(until)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PushTargetsOf are the addresses of one person, the oldest first.
func PushTargetsOf(ctx context.Context, q Q, userID string) ([]PushTarget, error) {
	return pushTargets(ctx, q, `WHERE user_id = ? ORDER BY created, id`, userID)
}

// PushTargetsAfter walks every address in the order of the ids, for what goes to many.
func PushTargetsAfter(ctx context.Context, q Q, after string, limit int) ([]PushTarget, error) {
	return pushTargets(ctx, q, `WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
}

// GetPushTarget is the row of an address, or ErrNotFound.
func GetPushTarget(ctx context.Context, q Q, id string) (*PushTarget, error) {
	l, err := pushTargets(ctx, q, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0], nil
}

// SetPushTarget stores the address of one device (t.DeviceID) or browser (t.SessionID), in
// place of what that one had and of what anybody else had at this address. ErrNotFound when
// the device's sign-in or the session is no longer there.
func SetPushTarget(ctx context.Context, q Q, t PushTarget) error {
	t.ID = PushTargetID(t.Kind, t.Address)
	return atomically(ctx, q, func(q Q) error {
		// The sign-in is asked for under a lock, so that one ending at the same time
		// does not leave the address behind.
		var one int
		held := `SELECT 1 FROM app_devices WHERE id = ? AND user_id = ? AND ended = 0`
		by := t.DeviceID
		if t.DeviceID == "" {
			held, by = `SELECT 1 FROM sessions WHERE id = ? AND user_id = ?`, t.SessionID
		}
		if err := q.QueryRow(ctx, held+forUpdate(q), by, t.UserID).Scan(&one); err != nil {
			return mapNoRows(err)
		}
		own := `device_id = ?`
		if t.DeviceID == "" {
			own = `session_id = ?`
		}
		if _, err := q.Exec(ctx, `DELETE FROM push_targets WHERE id = ? OR `+own, t.ID, by); err != nil {
			return err
		}
		var session any
		if t.SessionID != "" {
			session = t.SessionID
		}
		// Somebody else may register the same address at this moment: the later one has it.
		if _, err := q.Exec(ctx, `INSERT INTO push_targets(`+pushTargetCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET user_id = excluded.user_id, device_id = excluded.device_id, session_id = excluded.session_id, keys = excluded.keys,
			reminders_as_of = excluded.reminders_as_of, reminders_until = excluded.reminders_until, created = excluded.created`,
			t.ID, t.UserID, t.Kind, t.Address, t.DeviceID, session, t.Keys, msIfSet(t.AsOf), msIfSet(t.Until), ms(t.Created)); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM push_targets WHERE id IN (SELECT id FROM push_targets WHERE user_id = ? AND id <> ? ORDER BY created DESC, id LIMIT 1000 OFFSET ?)`,
			t.UserID, t.ID, MaxPushTargets-1)
		return err
	})
}

func msIfSet(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// DeletePushTarget forgets an address its service says is gone.
func DeletePushTarget(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `DELETE FROM push_targets WHERE id = ?`, id)
	return err
}

// DeleteDevicePushTarget forgets the address of one sign-in of an app.
func DeleteDevicePushTarget(ctx context.Context, q Q, deviceID string) error {
	if deviceID == "" {
		return nil
	}
	_, err := q.Exec(ctx, `DELETE FROM push_targets WHERE device_id = ?`, deviceID)
	return err
}

// DeleteSessionPushTarget forgets the address of the browser of one session.
func DeleteSessionPushTarget(ctx context.Context, q Q, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	_, err := q.Exec(ctx, `DELETE FROM push_targets WHERE session_id = ?`, sessionID)
	return err
}

// PushTargetCounts is how many addresses there are of each kind.
func PushTargetCounts(ctx context.Context, q Q) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT kind, COUNT(*) FROM push_targets GROUP BY kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// PushChoice is what a person chose, as bits that say where it differs from the defaults,
// so that 0 is what nobody has chosen.
type PushChoice int64

const pushNoDetails PushChoice = 1 << 5

var pushGroupBits = map[push.Group]PushChoice{push.Shares: 1, push.Reminders: 2, push.Account: 4, push.Announcements: 8, push.Results: 16}

// On says whether notices of a group are pushed to the person.
func (c PushChoice) On(g push.Group) bool {
	bit, ok := pushGroupBits[g]
	return ok && g.OnByDefault() != (c&bit != 0)
}

// Set is the choice with one group turned on or off.
func (c PushChoice) Set(g push.Group, on bool) PushChoice {
	bit := pushGroupBits[g]
	if on == g.OnByDefault() {
		return c &^ bit
	}
	return c | bit
}

// Details says whether a sealed notice names what it is about.
func (c PushChoice) Details() bool { return c&pushNoDetails == 0 }

// SetDetails is the choice with details turned on or off.
func (c PushChoice) SetDetails(on bool) PushChoice {
	if on {
		return c &^ pushNoDetails
	}
	return c | pushNoDetails
}

// GetPushChoice reads a person's choice.
func GetPushChoice(ctx context.Context, q Q, userID string) (PushChoice, error) {
	var c int64
	err := q.QueryRow(ctx, `SELECT push FROM users WHERE id = ?`, userID).Scan(&c)
	return PushChoice(c), mapNoRows(err)
}

// ChangePushChoice reads, changes and writes a person's choice in one transaction.
func ChangePushChoice(ctx context.Context, q Q, userID string, change func(PushChoice) PushChoice) (out PushChoice, err error) {
	err = atomically(ctx, q, func(q Q) error {
		var c int64
		if err := q.QueryRow(ctx, `SELECT push FROM users WHERE id = ?`+forUpdate(q), userID).Scan(&c); err != nil {
			return mapNoRows(err)
		}
		if out = change(PushChoice(c)); out == PushChoice(c) {
			return nil
		}
		_, err := q.Exec(ctx, `UPDATE users SET push = ? WHERE id = ?`, int64(out), userID)
		return err
	})
	return out, err
}

// PushRow is a row of the notification centre that is to be pushed, or was.
type PushRow struct {
	Notification
	// At is notifications.push_at as it was read, which a claim compares.
	At int64
}

const pushRowCols = `id, user_id, tenant_id, kind, ref, payload, created, read_at, push_at`

func pushRows(ctx context.Context, q Q, rest string, args ...any) ([]PushRow, error) {
	rows, err := q.Query(ctx, `SELECT `+pushRowCols+` FROM notifications `+rest, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushRow
	for rows.Next() {
		var r PushRow
		var created int64
		var read, at sql.NullInt64
		if err := rows.Scan(&r.ID, &r.UserID, &r.Tenant, &r.Kind, &r.Ref, &r.Payload, &created, &read, &at); err != nil {
			return nil, err
		}
		r.Created, r.Read, r.At = fromMS(created), read.Valid, at.Int64
		out = append(out, r)
	}
	return out, rows.Err()
}

// DuePushes are rows whose time to be pushed has come, the longest waiting first.
func DuePushes(ctx context.Context, q Q, now time.Time, limit int) ([]PushRow, error) {
	return pushRows(ctx, q, `WHERE push_at > 0 AND push_at <= ? ORDER BY push_at, id LIMIT ?`, ms(now), limit)
}

// NextPush is when the next row is due; zero when none waits.
func NextPush(ctx context.Context, q Q) (time.Time, error) {
	var at int64
	err := q.QueryRow(ctx, `SELECT push_at FROM notifications WHERE push_at > 0 ORDER BY push_at LIMIT 1`).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromMS(at), nil
}

// ClaimPush takes a due row: false when another run took it or its time changed.
// A claimed row has push_at 0.
func ClaimPush(ctx context.Context, q Q, id string, at int64) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE notifications SET push_at = 0 WHERE id = ? AND push_at = ?`, id, at)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MovePush gives a row another time to be sent, or (zero) says that no phone has it, so
// that reading it is told to none. from is the row's time as it was read, 0 for a claimed
// one; false when that changed.
func MovePush(ctx context.Context, q Q, id string, from int64, at time.Time) (bool, error) {
	var v any
	if !at.IsZero() {
		v = ms(at)
	}
	res, err := q.Exec(ctx, `UPDATE notifications SET push_at = ? WHERE id = ? AND push_at = ?`, v, id, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PutOffReminders has all reminders of the person that are due wait until then.
func PutOffReminders(ctx context.Context, q Q, userID string, now, until time.Time) error {
	_, err := q.Exec(ctx, `UPDATE notifications SET push_at = ? WHERE user_id = ? AND kind = '`+NotifyTodo+`' AND push_at > 0 AND push_at <= ?`, ms(until), userID, ms(now))
	return err
}

// ReadPushed are the person's rows that a phone was sent and that are read now.
func ReadPushed(ctx context.Context, q Q, userID string, limit int) ([]PushRow, error) {
	return pushRows(ctx, q, `WHERE user_id = ? AND push_at = 0 AND read_at IS NOT NULL ORDER BY id DESC LIMIT ?`, userID, limit)
}

// NotificationByID is one row of the person's own; ErrNotFound for any other. The caller
// asks whether the session reaches the row's tenant.
func NotificationByID(ctx context.Context, q Q, userID, id string) (*Notification, error) {
	l, err := pushRows(ctx, q, `WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0].Notification, nil
}

// StartAnnouncementPush has a live announcement walk the addresses.
func StartAnnouncementPush(ctx context.Context, q Q, id string) error {
	_, err := q.Exec(ctx, `UPDATE announcements SET push_after = '' WHERE id = ? AND state = 'live'`, id)
	return err
}

// PushingAnnouncement is a live announcement whose walk is not done, the oldest first, and
// the address it got to. ErrNotFound when none is.
func PushingAnnouncement(ctx context.Context, q Q) (id, after string, err error) {
	err = q.QueryRow(ctx, `SELECT id, push_after FROM announcements WHERE state = 'live' AND push_after IS NOT NULL ORDER BY published, id LIMIT 1`).Scan(&id, &after)
	return id, after, mapNoRows(err)
}

// AdvanceAnnouncementPush moves the walk from one address to a later one, or ends it (done).
// False when the walk is no longer where it was.
func AdvanceAnnouncementPush(ctx context.Context, q Q, id, from, to string, done bool) (bool, error) {
	var v any = to
	if done {
		v = nil
	}
	res, err := q.Exec(ctx, `UPDATE announcements SET push_after = ? WHERE id = ? AND state = 'live' AND push_after = ?`, v, id, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// OnPushDue sets what is told when a row is written that is to be pushed, with the
// time it is due. It may be told before the row's transaction commits.
func (s *Store) OnPushDue(f func(at time.Time)) {
	if f == nil {
		s.pushDue.Store(nil)
		return
	}
	s.pushDue.Store(&f)
}

func pushDue(q Q, at time.Time) {
	if b, ok := q.(bound); ok {
		if f := b.s.pushDue.Load(); f != nil {
			(*f)(at)
		}
	}
}

// PushRowByID is one row as internal/push holds it in mind for another try; ErrNotFound
// when it is gone.
func PushRowByID(ctx context.Context, q Q, id string) (*PushRow, error) {
	l, err := pushRows(ctx, q, `WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, ErrNotFound
	}
	return &l[0], nil
}
