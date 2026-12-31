package store

import (
	"context"
	"strings"
)

// PersonRef is the little that a picker may show of a person: enough to pick
// them, nothing a tenant's directory should give away (no address, no role).
type PersonRef struct {
	ID       string
	Username string
	Name     string
}

// PeopleSearch is who searches, for a search a person makes as a person: whoever
// blocked Viewer is left out. With Known only the people of the spaces they are in
// are looked through. The zero value is an administrator's search, which
// leaves nobody out.
type PeopleSearch struct {
	Viewer string
	Known  bool
}

// SearchPeople finds the enabled people of the scope whose username starts
// with query or whose name holds it, by name, at most limit of them. It reads
// the users_live_name_all index and stops after its rows; with by.Known it reads
// the direct members of by.Viewer's own spaces instead.
func SearchPeople(ctx context.Context, q Q, sc Scope, by PeopleSearch, query string, limit int) ([]PersonRef, error) {
	cond, cargs := sc.activePerson("u.id")
	from := "users u"
	var args []any
	if by.Known {
		from = `(SELECT DISTINCT o.user_id FROM space_members m
			JOIN spaces s ON s.id = m.space_id AND s.tenant_id = '` + DefaultTenantID + `' AND s.personal_of IS NULL
			JOIN space_members o ON o.space_id = m.space_id
			WHERE m.user_id = ? AND o.user_id <> ?) k JOIN users u ON u.id = k.user_id`
		args = append(args, by.Viewer, by.Viewer)
	}
	args = append(args, cargs...)
	if by.Viewer != "" {
		cond += ` AND NOT EXISTS (SELECT 1 FROM person_blocks b WHERE b.user_id = u.id AND b.blocked = ?)`
		args = append(args, by.Viewer)
	}
	rows, err := q.Query(ctx, `SELECT u.id, u.username, u.name FROM `+from+` WHERE u.deleted_at IS NULL AND u.disabled = 0 AND `+cond+
		` AND (u.username LIKE ? ESCAPE '\' OR u.name_key LIKE ? ESCAPE '\') ORDER BY u.name_key, u.id LIMIT ?`,
		append(args, likeEscape(strings.ToLower(query))+"%", "%"+likeEscape(FoldName(query))+"%", limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PersonRef{}
	for rows.Next() {
		var p PersonRef
		if err := rows.Scan(&p.ID, &p.Username, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PersonHit is an account a file's row names, with the place it has in the
// tenant asked about, so that the caller can tell a person who is not in it
// from one nobody has.
type PersonHit struct {
	ID       string
	Username string
	Name     string
	Disabled bool
	// Held says, for a person found by an address, whether they hold it
	// (EmailRow.Holds). Anyone can type any free address into their account:
	// one that is not held must give them nothing.
	Held bool
	// Primary says, for a person found by an address, whether it is their primary one.
	Primary bool
	// Role is their role in the tenant (admin, member or viewer): their active
	// membership there, or the one everyone has in the personal home. "" when
	// they are not in it (no membership, or a suspended one).
	Role string
}

// InTenant reports whether the person is in the tenant asked about.
func (h PersonHit) InTenant() bool { return h.Role != "" }

// roleInSQL is the role of the account of table t in a tenant (two arguments,
// the tenant twice): its active membership there, the personal home's role in
// the default tenant of a person of the home (homePersonSQL), otherwise "".
func roleInSQL(t string) string {
	return `COALESCE((SELECT m.role FROM tenant_members m WHERE m.tenant_id = ? AND m.user_id = ` + t + `.id AND m.state = 'active'),
		CASE WHEN ? = '` + DefaultTenantID + `' AND ` + homePersonSQL(t) + ` THEN ` + userRoleSQL(t) + ` ELSE '' END)`
}

// FindPeople looks up accounts that are not deleted by username (already
// lower case) and by address (EmailKey form, any address of the account, not
// only the primary one), in groups of 200 keys: one statement per group on
// the unique index of each key, never a scan. It returns them keyed by the
// key that matched.
func FindPeople(ctx context.Context, q Q, tenant string, usernames, emailKeys []string) (byUsername, byEmail map[string]PersonHit, err error) {
	byUsername, byEmail = map[string]PersonHit{}, map[string]PersonHit{}
	scan := func(query string, keys []string, into map[string]PersonHit) error {
		for i := 0; i < len(keys); i += 200 {
			chunk := keys[i:min(i+200, len(keys))]
			args := make([]any, 0, len(chunk)+2)
			args = append(args, tenant, tenant)
			for _, k := range chunk {
				args = append(args, k)
			}
			rows, err := q.Query(ctx, strings.Replace(query, "(?)", "("+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+")", 1), args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var h PersonHit
				var key string
				var disabled, verified, primary int64
				var by string
				if err := rows.Scan(&key, &h.ID, &h.Username, &h.Name, &disabled, &h.Role, &verified, &by, &primary); err != nil {
					rows.Close()
					return err
				}
				h.Disabled, h.Held, h.Primary = disabled != 0, EmailRow{Verified: verified != 0, VerifiedBy: by}.Holds(), primary != 0
				into[key] = h
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		return nil
	}
	if err = scan(`SELECT username, id, username, name, disabled, `+roleInSQL("users")+`, 0, '', 0 FROM users WHERE deleted_at IS NULL AND username IN (?)`, usernames, byUsername); err != nil {
		return nil, nil, err
	}
	err = scan(`SELECT e.email_key, u.id, u.username, u.name, u.disabled, `+roleInSQL("u")+`, e.verified, e.verified_by, e.is_primary FROM user_emails e JOIN users u ON u.id = e.user_id
		WHERE u.deleted_at IS NULL AND e.email_key <> '' AND e.email_key IN (?)`, emailKeys, byEmail)
	if err != nil {
		return nil, nil, err
	}
	return byUsername, byEmail, nil
}

// SpaceMembersAmong returns which of the users are members of the space, in
// groups of 200 ids (the primary key of space_members).
func SpaceMembersAmong(ctx context.Context, q Q, spaceID string, ids []string) (map[string]bool, error) {
	in := map[string]bool{}
	for i := 0; i < len(ids); i += 200 {
		chunk := ids[i:min(i+200, len(ids))]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, spaceID)
		for _, id := range chunk {
			args = append(args, id)
		}
		got, err := strCol(ctx, q, `SELECT user_id FROM space_members WHERE space_id = ? AND user_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, id := range got {
			in[id] = true
		}
	}
	return in, nil
}

// LocalGroupsByName finds the local groups of the scope by name (compared as
// names are, folded), in groups of 200 names on the group's name index. It
// returns their ids by the folded name.
func LocalGroupsByName(ctx context.Context, q Q, sc Scope, names []string) (map[string]string, error) {
	out := map[string]string{}
	seen := map[string]bool{}
	var keys []string
	for _, n := range names {
		if k := FoldName(strings.TrimSpace(n)); k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for i := 0; i < len(keys); i += 200 {
		chunk := keys[i:min(i+200, len(keys))]
		cond, args := sc.cond("tenant_id")
		args = append(args, GroupLocal)
		for _, k := range chunk {
			args = append(args, k)
		}
		rows, err := q.Query(ctx, `SELECT name_key, id FROM groups WHERE `+cond+` AND source = ? AND name_key IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, id string
			if err := rows.Scan(&k, &id); err != nil {
				rows.Close()
				return nil, err
			}
			out[k] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
