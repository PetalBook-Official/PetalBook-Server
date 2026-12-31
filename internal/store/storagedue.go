package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// DueSpace is a space with a last day: for its notes, for its attachments, or both.
type DueSpace struct {
	ID, TenantID string
	// Personal is set for somebody's own space.
	Personal bool
	// Pages is how many pages the space had when it was last counted.
	Pages int64
	// Notes and Assets are the last days (zero: none), Until the prolonged day
	// that holds for the space (zero: none).
	Notes, Assets, Until time.Time
}

// People says the space is its owners' to move: somebody's own, or one of the
// default organization. Any other is its organization's.
func (d DueSpace) People() bool { return d.Personal || d.TenantID == DefaultTenantID }

// dayColumn is the last day of a space s under p as SQL, NULL without one.
func dayColumn(p RemotePolicy) (string, []any) {
	if !p.Active() {
		return `CAST(NULL AS BIGINT)`, nil
	}
	asked, aargs := askedSQL(p)
	last, largs := lastDaySQL(p)
	return `CASE WHEN ` + asked + ` THEN ` + last + ` END`, concat(aargs, largs)
}

// dueColumns are the columns of a space s that dueRows and the lists of who is
// not done read.
func dueColumns(notes, assets RemotePolicy) (string, []any) {
	n, nargs := dayColumn(notes)
	a, aargs := dayColumn(assets)
	return `s.id AS id, s.tenant_id AS tenant_id, CASE WHEN s.personal_of IS NULL THEN 0 ELSE 1 END AS personal, s.page_count AS pages, ` +
		n + ` AS nday, ` + a + ` AS aday, ` + untilSQL + ` AS until_day`, concat(nargs, aargs)
}

// DueSpaces returns the spaces with a last day that come after the id after, at
// most limit of them.
func DueSpaces(ctx context.Context, q Q, notes, assets RemotePolicy, after string, limit int) ([]DueSpace, error) {
	return dueRows(ctx, q, notes, assets, `s.id > ?`, []any{after}, limit)
}

// ownedBy keeps the spaces s whose days a person or an organization answers for:
// a person's own spaces and those of the default organization they own, by
// membership or through a group, or an organization's shared spaces.
func ownedBy(kind, id string) (string, []any) {
	if kind == SubjectTenant {
		return `s.personal_of IS NULL AND s.tenant_id = ?`, []any{id}
	}
	return `(s.personal_of IS NOT NULL OR s.tenant_id = '` + DefaultTenantID + `')
		AND s.id IN (SELECT o.space_id FROM (` + ownerPairsSQL + `) o WHERE o.user_id = ?)`, []any{id}
}

// DueSpacesOf returns the spaces with a last day of a person (SubjectUser) or an
// organization (SubjectTenant).
func DueSpacesOf(ctx context.Context, q Q, notes, assets RemotePolicy, kind, id string) ([]DueSpace, error) {
	cond, args := ownedBy(kind, id)
	return dueRows(ctx, q, notes, assets, cond, args, math.MaxInt32)
}

func dueRows(ctx context.Context, q Q, notes, assets RemotePolicy, cond string, cargs []any, limit int) ([]DueSpace, error) {
	if !notes.Active() && !assets.Active() {
		return nil, nil
	}
	cols, args := dueColumns(notes, assets)
	rows, err := q.Query(ctx, `SELECT id, tenant_id, personal, pages, nday, aday, until_day FROM (SELECT `+cols+` FROM spaces s WHERE `+cond+`) d
		WHERE nday IS NOT NULL OR aday IS NOT NULL ORDER BY id LIMIT ?`, concat(args, cargs, []any{limit})...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DueSpace
	for rows.Next() {
		var d DueSpace
		var personal, until int64
		var n, a sql.NullInt64
		if err := rows.Scan(&d.ID, &d.TenantID, &personal, &d.Pages, &n, &a, &until); err != nil {
			return nil, err
		}
		d.Personal = personal != 0
		if n.Valid {
			d.Notes = fromMS(n.Int64)
		}
		if a.Valid {
			d.Assets = fromMS(a.Int64)
		}
		if until > 0 {
			d.Until = fromMS(until)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// The kinds of storage_deadlines.
const (
	SubjectUser   = "user"
	SubjectTenant = "tenant"
)

// ProlongedUntil is the prolonged day of a person or an organization (zero: none).
func ProlongedUntil(ctx context.Context, q Q, kind, id string) (time.Time, error) {
	var until int64
	err := q.QueryRow(ctx, `SELECT until FROM storage_deadlines WHERE subject_kind = ? AND subject_id = ?`, kind, id).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) || err == nil && until == 0 {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromMS(until), nil
}

// Prolong sets the prolonged day of a person or an organization. A day is never
// made earlier; it reports whether the row holds until now.
func Prolong(ctx context.Context, q Q, kind, id string, until time.Time) (bool, error) {
	res, err := q.Exec(ctx, `INSERT INTO storage_deadlines(subject_kind, subject_id, until) VALUES (?, ?, ?)
		ON CONFLICT (subject_kind, subject_id) DO UPDATE SET until = excluded.until WHERE storage_deadlines.until <= excluded.until`,
		kind, id, ms(until))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Told is what a person was told of a space's notes or attachments.
type Told struct {
	UserID, SpaceID, About string
	Day                    time.Time
	Stage                  int
}

// ToldOf returns what the people were told, at most 200 people at a time.
func ToldOf(ctx context.Context, q Q, users []string) ([]Told, error) {
	var out []Told
	for part := range slices.Chunk(users, 200) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := q.Query(ctx, `SELECT user_id, space_id, about, day, stage FROM storage_told WHERE user_id IN (`+
			strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var t Told
			var day, stage int64
			if err := rows.Scan(&t.UserID, &t.SpaceID, &t.About, &day, &stage); err != nil {
				rows.Close()
				return nil, err
			}
			t.Day, t.Stage = fromMS(day), int(stage)
			out = append(out, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// PutTold records what a person was told.
func PutTold(ctx context.Context, q Q, t Told) error {
	_, err := q.Exec(ctx, `INSERT INTO storage_told(user_id, space_id, about, day, stage) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user_id, space_id, about) DO UPDATE SET day = excluded.day, stage = excluded.stage`,
		t.UserID, t.SpaceID, t.About, ms(t.Day), t.Stage)
	return err
}

// ActiveOwnersOf is ActiveOwners of many spaces at once, by space id: the owners
// who are enabled and stand in the space's organization.
func ActiveOwnersOf(ctx context.Context, q Q, spaces []string) (map[string][]string, error) {
	out := map[string][]string{}
	for part := range slices.Chunk(spaces, 200) {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(part)), ",")
		args := make([]any, 0, 2*len(part))
		for range 2 {
			for _, id := range part {
				args = append(args, id)
			}
		}
		rows, err := q.Query(ctx, `SELECT x.space_id, u.id FROM (
				SELECT space_id, user_id FROM space_members WHERE role = 'owner' AND space_id IN (`+marks+`)
				UNION SELECT sg.space_id, gm.user_id FROM space_groups sg JOIN group_members gm ON gm.group_id = sg.group_id
					WHERE sg.role = 'owner' AND sg.space_id IN (`+marks+`)
			) x JOIN users u ON u.id = x.user_id
			WHERE u.disabled = 0 AND `+standingSQL("x.space_id")+` ORDER BY x.space_id, u.id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var space, user string
			if err := rows.Scan(&space, &user); err != nil {
				rows.Close()
				return nil, err
			}
			out[space] = append(out[space], user)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
