package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// A person's to-dos (docs/design/milestones/todo-reminders.md, section 2). A row belongs to one person; every
// function that takes a person finds only their rows, so an id of another person's is the same as one that is gone
// (ErrNotFound). The scheduler's functions (NextTodoFire, DueTodos, ClaimTodo) take no person: they work across
// everyone, through the index of what is due.

// The limits and constants of the to-dos.
const (
	// TodoMaxOpen is how many open to-dos one person holds; TodoMaxDone how many done ones are kept (marking one done
	// deletes the oldest past it, in the same transaction).
	TodoMaxOpen = 1000
	TodoMaxDone = 200
	// TodoNoTime is the sort key of an open to-do with no time: after every time that can be set.
	TodoNoTime = int64(8e15)
	// TodoMaxTitle is the longest title, in characters.
	TodoMaxTitle = 200
	// TodoPage is the most to-dos a list answers; TodoDueMax where the count of what is due stops.
	TodoPage   = 100
	TodoDueMax = 100
	// TodoLostKeep is how long a row whose space the person cannot read is kept.
	TodoLostKeep = 30 * 24 * time.Hour
)

// The bits of Todo.Channels.
const (
	TodoChannelApp   = 1
	TodoChannelEmail = 2
	TodoChannelPush  = 4 // reserved
)

var (
	// ErrTodosFull: the person holds TodoMaxOpen open to-dos.
	ErrTodosFull = errors.New("store: the person has too many open to-dos")
	// ErrTodoExists: the person has a to-do on the page already.
	ErrTodoExists = errors.New("store: the person has a to-do on that page")
	// ErrTodoID: another person's to-do has that id.
	ErrTodoID = errors.New("store: the id is another to-do's")
	// ErrTodoChanged: the row is not at the revision the change was made from.
	ErrTodoChanged = errors.New("store: the to-do was changed")
)

// Todo is one row. A time that is not set is the zero time.
type Todo struct {
	ID, UserID string
	// SpaceID and PageID point at a page; both are empty for a to-do with no page.
	SpaceID, PageID string
	Title           string
	PageTitle       string
	RemindAt        time.Time
	// NextFire is when the scheduler fires the row next (zero: nothing to fire).
	NextFire time.Time
	TZ       string
	RRule    string // how it repeats (Core's client/todos/repeat), "" for once
	Channels int64
	DoneAt   time.Time
	FiredAt  time.Time
	LostAt   time.Time
	// MailAt is when the reminder was due while its email is still to be sent (the notice is already written).
	MailAt time.Time
	// Late: the last firing was more than an hour late.
	Late             bool
	Rev              int64
	Created, Updated time.Time
}

// HasPage says whether the to-do points at a page.
func (t Todo) HasPage() bool { return t.SpaceID != "" }

// Email says whether the row has the email channel.
func (t Todo) Email() bool { return t.Channels&TodoChannelEmail != 0 }

// SortKey is the key the open list is ordered by: the time in Unix milliseconds, TodoNoTime for none.
func (t Todo) SortKey() int64 {
	if t.RemindAt.IsZero() {
		return TodoNoTime
	}
	return ms(t.RemindAt)
}

// NewTodoID is an id for a to-do made at t: it sorts by time.
func NewTodoID(t time.Time) string { return NewNotificationID(t) }

// ValidTodoID says whether an id has the form of NewTodoID's: 18 hexadecimal digits in lower case.
func ValidTodoID(id string) bool {
	return len(id) == 18 && strings.Trim(id, "0123456789abcdef") == ""
}

const todoColumns = `t.id, t.user_id, t.space_id, t.page_id, t.title, t.page_title, t.remind_at, t.next_fire, t.tz, t.rrule, t.channels, t.done_at, t.fired_at, t.lost_at, t.mail_at, t.late, t.rev, t.created, t.updated`

func scanTodo(sc interface{ Scan(...any) error }) (Todo, error) {
	var t Todo
	var space sql.NullString
	var remind, next, done, fired, lost, mailAt sql.NullInt64
	var late, created, updated int64
	if err := sc.Scan(&t.ID, &t.UserID, &space, &t.PageID, &t.Title, &t.PageTitle, &remind, &next, &t.TZ, &t.RRule, &t.Channels, &done, &fired, &lost, &mailAt, &late, &t.Rev, &created, &updated); err != nil {
		return Todo{}, err
	}
	t.SpaceID = space.String
	t.RemindAt, t.NextFire, t.DoneAt, t.FiredAt, t.LostAt = nullTime(remind), nullTime(next), nullTime(done), nullTime(fired), nullTime(lost)
	t.MailAt = nullTime(mailAt)
	t.Late, t.Created, t.Updated = late != 0, fromMS(created), fromMS(updated)
	return t, nil
}

func nullTime(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return fromMS(v.Int64)
}

func nullSpace(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// openTodos counts the person's open to-dos, from the open index (at most TodoMaxOpen entries).
func openTodos(ctx context.Context, q Q, user string) (n int, err error) {
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM todos WHERE user_id = ? AND done_at IS NULL`, user).Scan(&n)
	return
}

// AddTodo adds a row whose id the person's own device may have given it, once however often it is asked: made is false,
// and nothing is written, when the person has a to-do with that id, which is returned as it is now (also when they hold
// TodoMaxOpen open ones). ErrTodoID when the id is another person's; the rest as InsertTodo.
func AddTodo(ctx context.Context, q Q, t Todo) (row Todo, made bool, err error) {
	err = atomically(ctx, q, func(q Q) error {
		// The person's lock first: the same id sent twice at once is one after the other.
		if err := lockRow(ctx, q, "users", t.UserID); err != nil {
			return err
		}
		var err error
		if row, err = GetTodo(ctx, q, t.UserID, t.ID); err == nil || !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := InsertTodo(ctx, q, t); errors.Is(err, ErrTodoExists) && !t.HasPage() {
			return ErrTodoID
		} else if err != nil {
			return err
		}
		row, made = t, true
		return nil
	})
	return row, made, err
}

// InsertTodo adds a row, in one step under the person's lock (their users row; what serialises two connections on
// PostgreSQL). ErrTodosFull when it is open and the person holds TodoMaxOpen open ones, ErrTodoExists when they have a
// to-do on the page, or the id is taken. A done row is added with the oldest past TodoMaxDone deleted. Nothing is written on a refusal.
func InsertTodo(ctx context.Context, q Q, t Todo) error {
	return atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", t.UserID); err != nil {
			return err
		}
		if t.DoneAt.IsZero() {
			n, err := openTodos(ctx, q, t.UserID)
			if err != nil {
				return err
			}
			if n >= TodoMaxOpen {
				return ErrTodosFull
			}
		}
		res, err := q.Exec(ctx, `INSERT INTO todos(id, user_id, space_id, page_id, title, page_title, remind_at, next_fire, sort_key, tz, rrule, channels, done_at, fired_at, lost_at, mail_at, late, rev, created, updated)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING`,
			t.ID, t.UserID, nullSpace(t.SpaceID), t.PageID, t.Title, t.PageTitle, nullMS(t.RemindAt), nullMS(t.NextFire), t.SortKey(), t.TZ, t.RRule, t.Channels,
			nullMS(t.DoneAt), nullMS(t.FiredAt), nullMS(t.LostAt), nullMS(t.MailAt), b2i(t.Late), max(t.Rev, 1), ms(t.Created), ms(t.Updated))
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrTodoExists
		}
		if !t.DoneAt.IsZero() {
			return trimDoneTodos(ctx, q, t.UserID)
		}
		return nil
	})
}

// trimDoneTodos deletes the person's done rows past the newest TodoMaxDone: one lookup of the last one kept, one range
// delete, both on todos_done.
func trimDoneTodos(ctx context.Context, q Q, user string) error {
	var at int64
	var id string
	err := q.QueryRow(ctx, `SELECT done_at, id FROM todos WHERE user_id = ? AND done_at IS NOT NULL ORDER BY done_at DESC, id LIMIT 1 OFFSET ?`, user, TodoMaxDone-1).Scan(&at, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `DELETE FROM todos WHERE user_id = ? AND done_at IS NOT NULL AND (done_at < ? OR (done_at = ? AND id > ?))`, user, at, at, id)
	return err
}

// SaveTodo writes the changed fields of a row that was read as prev: the title, the page title, the time, the next
// firing, the zone, the rule, the channels, done, fired, lost and late, with rev one more. It is one step under the person's
// lock: ErrTodoChanged when the row is no longer at prev.Rev (or is gone), ErrTodosFull when it was done and is open
// now and the person holds TodoMaxOpen open ones; a row made done deletes the oldest done ones past TodoMaxDone. The
// row as it is now is returned.
func SaveTodo(ctx context.Context, q Q, prev, next Todo) (Todo, error) {
	var out Todo
	err := atomically(ctx, q, func(q Q) error {
		if err := lockRow(ctx, q, "users", prev.UserID); err != nil {
			return err
		}
		if !prev.DoneAt.IsZero() && next.DoneAt.IsZero() {
			n, err := openTodos(ctx, q, prev.UserID)
			if err != nil {
				return err
			}
			if n >= TodoMaxOpen {
				return ErrTodosFull
			}
		}
		res, err := q.Exec(ctx, `UPDATE todos SET title = ?, page_title = ?, remind_at = ?, next_fire = ?, sort_key = ?, tz = ?, rrule = ?, channels = ?, done_at = ?, fired_at = ?, lost_at = ?, mail_at = ?, late = ?, rev = rev + 1, updated = ?
			WHERE id = ? AND user_id = ? AND rev = ?`,
			next.Title, next.PageTitle, nullMS(next.RemindAt), nullMS(next.NextFire), next.SortKey(), next.TZ, next.RRule, next.Channels, nullMS(next.DoneAt), nullMS(next.FiredAt), nullMS(next.LostAt), nullMS(next.MailAt), b2i(next.Late), ms(next.Updated),
			prev.ID, prev.UserID, prev.Rev)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrTodoChanged
		}
		if !next.DoneAt.IsZero() && prev.DoneAt.IsZero() {
			if err := trimDoneTodos(ctx, q, prev.UserID); err != nil {
				return err
			}
		}
		out, err = GetTodo(ctx, q, prev.UserID, prev.ID)
		return err
	})
	return out, err
}

// GetTodo reads one of the person's to-dos; ErrNotFound for another's and one that is gone.
func GetTodo(ctx context.Context, q Q, user, id string) (Todo, error) {
	t, err := scanTodo(q.QueryRow(ctx, `SELECT `+todoColumns+` FROM todos t WHERE t.id = ? AND t.user_id = ?`, id, user))
	if errors.Is(err, sql.ErrNoRows) {
		return Todo{}, ErrNotFound
	}
	return t, err
}

// GetPageTodo reads the person's to-do on a page (one seek of todos_page); ErrNotFound when they have none.
func GetPageTodo(ctx context.Context, q Q, user, space, page string) (Todo, error) {
	t, err := scanTodo(q.QueryRow(ctx, `SELECT `+todoColumns+` FROM todos t WHERE t.space_id = ? AND t.page_id = ? AND t.user_id = ?`, space, page, user))
	if errors.Is(err, sql.ErrNoRows) {
		return Todo{}, ErrNotFound
	}
	return t, err
}

// DeleteTodo deletes one of the person's to-dos.
func DeleteTodo(ctx context.Context, q Q, user, id string) error {
	res, err := q.Exec(ctx, `DELETE FROM todos WHERE id = ? AND user_id = ?`, id, user)
	return oneRow(res, err)
}

// DeletePageTodo deletes the person's to-do on a page.
func DeletePageTodo(ctx context.Context, q Q, user, space, page string) error {
	res, err := q.Exec(ctx, `DELETE FROM todos WHERE space_id = ? AND page_id = ? AND user_id = ?`, space, page, user)
	return oneRow(res, err)
}

// TodoCursor is what a list asks for to go on after the row: its place in the order of the list it is in.
func TodoCursor(t Todo, done bool) string {
	if done {
		return strconv.FormatInt(ms(t.DoneAt), 10) + ":" + t.ID
	}
	return strconv.FormatInt(t.SortKey(), 10) + ":" + t.ID
}

// ListTodos reads up to limit of the person's open to-dos (by time, those with none last, then by id) or done ones
// (newest first), after the cursor ("" for the start). tenant, when not empty, keeps only the to-dos whose space is of
// that organisation (so none of those with no page); the order is the same.
func ListTodos(ctx context.Context, q Q, user string, done bool, cursor string, limit int, tenant string) ([]Todo, error) {
	var where, order string
	args := []any{user}
	if done {
		where, order = `t.user_id = ? AND t.done_at IS NOT NULL`, `t.done_at DESC, t.id`
	} else {
		where, order = `t.user_id = ? AND t.done_at IS NULL`, `t.sort_key, t.id`
	}
	if cursor != "" {
		k, id, ok := strings.Cut(cursor, ":")
		n, err := strconv.ParseInt(k, 10, 64)
		if !ok || err != nil || n < 0 || id == "" || len(id) > 64 {
			return nil, ErrInvalidCursor
		}
		if done {
			where += ` AND (t.done_at < ? OR (t.done_at = ? AND t.id > ?))`
		} else {
			where += ` AND (t.sort_key > ? OR (t.sort_key = ? AND t.id > ?))`
		}
		args = append(args, n, n, id)
	}
	from := `todos t`
	if tenant != "" {
		from += ` JOIN spaces s ON s.id = t.space_id`
		where += ` AND s.tenant_id = ?`
		args = append(args, tenant)
	}
	rows, err := q.Query(ctx, `SELECT `+todoColumns+` FROM `+from+` WHERE `+where+` ORDER BY `+order+` LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DueTodosOf reads up to limit of the person's open to-dos with a time before the instant that are not marked lost
// (the range of todos_open is read no further); the caller drops those whose space it cannot enter or read. tenant is
// as in ListTodos.
func DueTodosOf(ctx context.Context, q Q, user string, before time.Time, tenant string, limit int) ([]Todo, error) {
	from, where, args := `todos t`, `t.user_id = ? AND t.done_at IS NULL AND t.sort_key < ? AND t.lost_at IS NULL`, []any{user, ms(before)}
	if tenant != "" {
		from += ` JOIN spaces s ON s.id = t.space_id`
		where += ` AND s.tenant_id = ?`
		args = append(args, tenant)
	}
	rows, err := q.Query(ctx, `SELECT `+todoColumns+` FROM `+from+` WHERE `+where+` ORDER BY t.sort_key, t.id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TodoPair is a person and a space they have to-dos on.
type TodoPair struct{ User, Space string }

// TodoSpacePairs walks the distinct (person, space) pairs of the rows that have a page, in order, after the given
// pair, up to limit; lost: only the pairs of rows marked lost, else only of unmarked ones. A range of todos_pairs.
func TodoSpacePairs(ctx context.Context, q Q, lost bool, afterUser, afterSpace string, limit int) ([]TodoPair, error) {
	mark := `t.lost_at IS NULL`
	if lost {
		mark = `t.lost_at IS NOT NULL`
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT t.user_id, t.space_id FROM todos t WHERE t.space_id IS NOT NULL AND `+mark+` AND (t.user_id > ? OR (t.user_id = ? AND t.space_id > ?)) ORDER BY t.user_id, t.space_id LIMIT ?`, afterUser, afterUser, afterSpace, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TodoPair
	for rows.Next() {
		var p TodoPair
		if err := rows.Scan(&p.User, &p.Space); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetTodosLostIn marks all of the person's unmarked to-dos on pages of the space lost at now (and forgets the titles of
// their pages); ClearTodosLostIn removes the marks. Neither changes rev.
func SetTodosLostIn(ctx context.Context, q Q, user, space string, now time.Time) error {
	_, err := q.Exec(ctx, `UPDATE todos SET lost_at = ?, page_title = '' WHERE user_id = ? AND space_id = ? AND lost_at IS NULL`, ms(now), user, space)
	return err
}

// ClearTodosLostIn: see SetTodosLostIn.
func ClearTodosLostIn(ctx context.Context, q Q, user, space string) error {
	_, err := q.Exec(ctx, `UPDATE todos SET lost_at = NULL WHERE user_id = ? AND space_id = ? AND lost_at IS NOT NULL`, user, space)
	return err
}

// SetTodosEmail turns the email channel on or off for all of the person's open to-dos and says how many changed.
func SetTodosEmail(ctx context.Context, q Q, user string, on bool, now time.Time) (int64, error) {
	stmt := `UPDATE todos SET channels = channels - ?, rev = rev + 1, updated = ? WHERE user_id = ? AND done_at IS NULL AND (channels & ?) <> 0`
	if on {
		stmt = `UPDATE todos SET channels = channels + ?, rev = rev + 1, updated = ? WHERE user_id = ? AND done_at IS NULL AND (channels & ?) = 0`
	}
	res, err := q.Exec(ctx, stmt, TodoChannelEmail, ms(now), user, TodoChannelEmail)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetTodoLost records, for the listed to-dos of the person that have no mark yet, that they could not read the space at
// now; ClearTodoLost removes the mark from those that have one. Neither changes rev or updated: what the person can
// read is not a change of the row.
func SetTodoLost(ctx context.Context, q Q, user string, ids []string, now time.Time) error {
	return todoMarks(ctx, q, user, ids, `UPDATE todos SET lost_at = ?, page_title = '' WHERE user_id = ? AND lost_at IS NULL AND id IN (`, ms(now))
}

// ClearTodoLost: see SetTodoLost.
func ClearTodoLost(ctx context.Context, q Q, user string, ids []string) error {
	return todoMarks(ctx, q, user, ids, `UPDATE todos SET lost_at = NULL WHERE user_id = ? AND lost_at IS NOT NULL AND id IN (`)
}

func todoMarks(ctx context.Context, q Q, user string, ids []string, stmt string, lead ...any) error {
	for len(ids) > 0 {
		n := min(len(ids), 200)
		args := append(append([]any{}, lead...), user)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		if _, err := q.Exec(ctx, stmt+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// SetTodoPageTitle stores the title of the page as last read for the person, when it differs. rev stays.
func SetTodoPageTitle(ctx context.Context, q Q, id, title string) error {
	_, err := q.Exec(ctx, `UPDATE todos SET page_title = ? WHERE id = ? AND page_title <> ?`, title, id, title)
	return err
}

// PurgeLostTodos deletes the rows whose space the person could not read since before t, and says how many (a range of
// todos_lost).
func PurgeLostTodos(ctx context.Context, q Q, before time.Time) (int64, error) {
	res, err := q.Exec(ctx, `DELETE FROM todos WHERE lost_at IS NOT NULL AND lost_at < ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteTodosOfUser deletes the person's to-dos (the account's purge: the row of the person stays as a tombstone, so
// the cascade of the foreign key does not run).
func DeleteTodosOfUser(ctx context.Context, q Q, user string) error {
	_, err := q.Exec(ctx, `DELETE FROM todos WHERE user_id = ?`, user)
	return err
}

// NextTodoFire is the earliest time anything is due: a firing or a pending email, one seek of each of todos_due and
// todos_mail. ok is false when nothing is.
func NextTodoFire(ctx context.Context, q Q) (at time.Time, ok bool, err error) {
	return nextTodoFire(ctx, q, "", nil)
}

// NextTodoFireAfter is NextTodoFire of what is due later than after: what a row that is still due would hide.
func NextTodoFireAfter(ctx context.Context, q Q, after time.Time) (at time.Time, ok bool, err error) {
	return nextTodoFire(ctx, q, " > ?", []any{ms(after)})
}

func nextTodoFire(ctx context.Context, q Q, later string, args []any) (at time.Time, ok bool, err error) {
	for _, col := range []string{"next_fire", "mail_at"} {
		cond := col + " IS NOT NULL"
		if later != "" {
			cond += " AND " + col + later
		}
		var v int64
		err = q.QueryRow(ctx, `SELECT `+col+` FROM todos WHERE `+cond+` ORDER BY `+col+` LIMIT 1`, args...).Scan(&v)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return time.Time{}, false, err
		}
		if t := fromMS(v); !ok || t.Before(at) {
			at, ok = t, true
		}
	}
	return at, ok, nil
}

// DueTodos reads up to limit rows whose time to fire is not after now, the earliest first and a person's together: a
// range of todos_due, in (next_fire, user_id) order.
func DueTodos(ctx context.Context, q Q, now time.Time, limit int) ([]Todo, error) {
	return dueTodos(ctx, q, `t.next_fire IS NOT NULL AND t.next_fire <= ? ORDER BY t.next_fire, t.user_id`, now, limit)
}

// DueTodoMails reads up to limit rows whose email is pending and was due before now, in (mail_at, user_id) order: a
// range of todos_mail.
func DueTodoMails(ctx context.Context, q Q, now time.Time, limit int) ([]Todo, error) {
	return dueTodos(ctx, q, `t.mail_at IS NOT NULL AND t.mail_at <= ? ORDER BY t.mail_at, t.user_id`, now, limit)
}

func dueTodos(ctx context.Context, q Q, where string, now time.Time, limit int) ([]Todo, error) {
	rows, err := q.Query(ctx, `SELECT `+todoColumns+` FROM todos t WHERE `+where+` LIMIT ?`, ms(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ClaimTodoMail takes the pending email of a row, as a compare-and-set on mail_at: only one of two claimers gets true,
// and a change of the time or a done mark (which clear mail_at) takes it away. The claimer writes the email's outbox
// row in the same transaction. rev is left as it is: the person's view of the row does not change.
func ClaimTodoMail(ctx context.Context, q Q, id string, seen time.Time) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE todos SET mail_at = NULL WHERE id = ? AND mail_at = ?`, id, ms(seen))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReopenTodoMail leaves the email of the rows pending again from at (the queue refused it after its claim); a row that
// has a pending email is not moved.
func ReopenTodoMail(ctx context.Context, q Q, ids []string, at time.Time) error {
	for len(ids) > 0 {
		n := min(len(ids), 200)
		args := []any{ms(at)}
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		if _, err := q.Exec(ctx, `UPDATE todos SET mail_at = ? WHERE mail_at IS NULL AND done_at IS NULL AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// TodoClaim says what a claim of a firing records.
type TodoClaim struct {
	// Fired: a reminder was sent, so fired_at is now (a firing that is dropped, for a disabled account or a space the
	// person cannot read, leaves fired_at as it was).
	Fired bool
	// Late: the firing was more than an hour late.
	Late bool
	// Lost: the person could not read the space: lost_at is now, when it has no mark yet.
	Lost bool
	// MailAt, when set, leaves the firing's email pending from that time (the mail queue was busy): the notice is
	// written with the claim and only the email waits (DueTodoMails).
	MailAt time.Time
	// Next is the next firing of one that repeats (zero: none).
	Next time.Time
}

// ClaimTodo is the firing of a row, as a compare-and-set: it takes the row's next firing (next_fire becomes c.Next, rev
// one more, and what c says) only if next_fire is still the time it was read at. Of two claimers, or a firing and an
// edit, only one gets true; the one that did writes what the firing makes (the notice) in the same transaction.
func ClaimTodo(ctx context.Context, q Q, id string, seen, now time.Time, c TodoClaim) (bool, error) {
	res, err := q.Exec(ctx, `UPDATE todos SET next_fire = ?,
		fired_at = CASE WHEN ? = 1 THEN ? ELSE fired_at END,
		late = CASE WHEN ? = 1 THEN ? ELSE late END,
		lost_at = CASE WHEN ? = 1 AND lost_at IS NULL THEN ? ELSE lost_at END,
		page_title = CASE WHEN ? = 1 THEN '' ELSE page_title END,
		mail_at = ?,
		rev = rev + 1 WHERE id = ? AND next_fire = ?`,
		nullMS(c.Next), b2i(c.Fired), ms(now), b2i(c.Fired), b2i(c.Late), b2i(c.Lost), ms(now), b2i(c.Lost), nullMS(c.MailAt), id, ms(seen))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// TodoPerson is what the scheduler needs of a person to decide a firing.
type TodoPerson struct {
	// Disabled or Deleted: nothing is sent to them.
	Disabled, Deleted bool
	// Leaving: the deletion of their account waits (account_deletions). No email goes to
	// them: its link leads to a sign-in, and signing in cancels the deletion.
	Leaving bool
	// Email is the primary address; Verified says it counts (a provider vouched for it, or an administrator, or the
	// person followed its link).
	Email    string
	Verified bool
	Lang     string
}

// TodoPeople reads those of the people (at most 200 at once) that exist, by id: one query.
func TodoPeople(ctx context.Context, q Q, ids []string) (map[string]TodoPerson, error) {
	out := make(map[string]TodoPerson, len(ids))
	for len(ids) > 0 {
		n := min(len(ids), 200)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		ids = ids[n:]
		rows, err := q.Query(ctx, `SELECT id, disabled, deleted_at IS NOT NULL, email, email_verified, lang,
			EXISTS (SELECT 1 FROM account_deletions d WHERE d.user_id = users.id) FROM users WHERE id IN (`+strings.TrimSuffix(strings.Repeat("?,", n), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			var p TodoPerson
			var disabled, verified int64
			if err := rows.Scan(&id, &disabled, &p.Deleted, &p.Email, &verified, &p.Lang, &p.Leaving); err != nil {
				rows.Close()
				return nil, err
			}
			p.Disabled, p.Verified = disabled != 0, verified != 0
			out[id] = p
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}
