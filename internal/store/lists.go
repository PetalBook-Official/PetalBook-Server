package store

// The lists of the storage administration (milestone 3.5, part 4; docs/api.md,
// "Storage management"): spaces and people, with filters, sorting and cursors.
//
// Every list is one query a page over an index, whatever the page: the cursor is
// keyset ("<sort>.<order>:<value>:<id>"), never an offset. A sort whose value
// can be missing (a space never measured, a person never active) lists the rows
// that have one first and the rest after them in id order, as two ranges of the
// same index; the cursor says which range it is in. The page is cut in a derived
// table before the owners and member counts are looked up, so the work is per
// row returned, not per row on the server.

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// sortSpec describes one sort of a list.
type sortSpec struct {
	name string
	col  string // the column (with its alias), compared and ordered by
	// desc says the index is built with the column descending, which is the
	// order the list gives by default: the other order reads the index backwards.
	desc bool
	text bool // the value is text, not a number
	// none, for a sort whose value can be missing, is the SQL that says it is
	// ("" when it cannot be); the rows that have a value come first, which has
	// says in a form an index range can use.
	none, has string
}

// keyOrder is a sort and a direction.
type keyOrder struct {
	// list names the list the cursors are for: a cursor of another list is bad.
	list  string
	spec  sortSpec
	order string // "asc" or "desc"
}

func pickSort(list string, specs []sortSpec, name, order string) (keyOrder, bool) {
	for _, sp := range specs {
		if sp.name != name {
			continue
		}
		if order == "" {
			order = "asc"
			if sp.desc {
				order = "desc"
			}
		}
		if order != "asc" && order != "desc" {
			return keyOrder{}, false
		}
		return keyOrder{list, sp, order}, true
	}
	return keyOrder{}, false
}

// idAsc is the direction of the id inside equal values: the index's own when the
// list reads it forwards, the opposite when it reads it backwards.
func (k keyOrder) idAsc() bool { return (k.order == "desc") == k.spec.desc }

func (k keyOrder) orderBy(idCol string) string {
	dir := "ASC"
	if k.order == "desc" {
		dir = "DESC"
	}
	idDir := "DESC"
	if k.idAsc() {
		idDir = "ASC"
	}
	return k.spec.col + " " + dir + ", " + idCol + " " + idDir
}

func (k keyOrder) tag() string { return k.list + "." + k.spec.name + "." + k.order }

// cursorOf is the cursor of the page that continues after a row whose sort value
// is v (a string or an int64) and id, in the range of rows without a value
// when none is set.
func (k keyOrder) cursorOf(v any, id string, none bool) string {
	if none {
		return k.tag() + ".none::" + id
	}
	switch x := v.(type) {
	case int64:
		return k.tag() + ":" + strconv.FormatInt(x, 10) + ":" + id
	case string:
		return k.tag() + ":" + x + ":" + id
	}
	panic("cursorOf: a value of a sort is a number or text")
}

// after is the condition that continues a page after the cursor, whether the
// cursor is in the range without values, and its arguments; a cursor that was
// made for another sort, order or list is ErrBadCursor.
func (k keyOrder) after(cursor, idCol string) (cond string, args []any, none bool, err error) {
	head, rest, ok := strings.Cut(cursor, ":")
	if !ok {
		return "", nil, false, ErrBadCursor
	}
	switch head {
	case k.tag() + ".none":
		if k.spec.none == "" || !strings.HasPrefix(rest, ":") || len(rest) < 2 {
			return "", nil, false, ErrBadCursor
		}
		return idCol + " > ?", []any{rest[1:]}, true, nil
	case k.tag():
	default:
		return "", nil, false, ErrBadCursor
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 || i == len(rest)-1 {
		return "", nil, false, ErrBadCursor
	}
	val, id := rest[:i], rest[i+1:]
	var v any = val
	if !k.spec.text {
		n, perr := strconv.ParseInt(val, 10, 64)
		if perr != nil {
			return "", nil, false, ErrBadCursor
		}
		v = n
	}
	cmp, idCmp := ">", "<"
	if k.order == "desc" {
		cmp = "<"
	}
	if k.idAsc() {
		idCmp = ">"
	}
	// The bound on the column alone is what the index is searched by; the rest
	// decides the rows that tie with the cursor, among a few. (As one OR the
	// planner may take two ranges and sort their union.)
	return k.spec.col + " " + cmp + "= ? AND (" + k.spec.col + " " + cmp + " ? OR " + idCol + " " + idCmp + " ?)", []any{v, v, id}, false, nil
}

// pageQuery runs a page of a list in its ranges: the rows that have a sort value
// (valued, which gets the keyset condition of the cursor when it is in that
// range), then, if the page is not full, the rows that have none (missing). run
// reads rows by the extra condition and arguments, in the order and up to the
// limit it is given.
type pageQuery struct {
	k      keyOrder
	idCol  string
	cursor string
	limit  int
}

// run calls read for each range it needs: read(extraCond, extraArgs, orderBy, n)
// appends up to n rows and reports each row's (value, id, none) through add.
func (pq pageQuery) run(read func(cond string, args []any, orderBy string, n int, none bool) (int, error)) error {
	var cond string
	var args []any
	inNone := false
	if pq.cursor != "" {
		var err error
		if cond, args, inNone, err = pq.k.after(pq.cursor, pq.idCol); err != nil {
			return err
		}
	}
	want := pq.limit + 1
	if !inNone {
		c := cond
		if pq.k.spec.none != "" {
			c = joinAnd(pq.k.spec.has, c)
		}
		n, err := read(c, args, pq.k.orderBy(pq.idCol), want, false)
		if err != nil {
			return err
		}
		want -= n
		cond, args = "", nil
	}
	if pq.k.spec.none == "" || want <= 0 {
		return nil
	}
	_, err := read(joinAnd("("+pq.k.spec.none+")", cond), args, pq.idCol+" ASC", want, true)
	return err
}

func joinAnd(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + " AND " + b
}

// --- spaces ----------------------------------------------------------------------

var spaceSorts = []sortSpec{
	{name: "created", col: "s.created"},
	{name: "name", col: "s.name_key", text: true},
	{name: "bytes", col: "s.size_bytes", desc: true, none: "s.size_bytes IS NULL", has: "s.size_bytes IS NOT NULL"},
	{name: "lastUsed", col: "s.last_used", desc: true, none: "s.last_used = 0", has: "s.last_used > 0"},
}

// SpaceSort and the like are the names ListAllSpaces accepts.
var (
	SpaceSorts    = []string{"created", "name", "bytes", "lastUsed"}
	SpaceCaches   = []string{"local", "full", "partial", "evicted", "archived", "restoring"}
	SpaceRemotes  = []string{"none", "ok", "offline", "error", "rescued"}
	SpaceDeadline = []string{"grace", "overdue"}
)

// SpaceFilter picks a page of ListAllSpaces. The filters combine.
type SpaceFilter struct {
	// Query keeps the spaces whose name contains it, ignoring case. The search
	// compares the folded name (FoldName) the space was written with, so both
	// databases find the same spaces.
	Query string
	// ID keeps only the space with this id: the same row the list has, found
	// directly.
	ID string
	// IDs keeps only these spaces.
	IDs []string
	// Owner keeps the spaces counted for this person (their first owner).
	Owner string
	// Cache keeps the spaces in this cache state: "local" (no remote), "evicted",
	// "partial", "archived" or "full" (a space that follows a remote and is none
	// of the others). "restoring" is not stored and keeps nothing.
	Cache string
	// Remote keeps the spaces by where their remote stands: "none" (no remote),
	// "ok", "offline", or "error" (an error, or a rewritten history).
	Remote string
	// Deadline, with Policy, keeps the spaces the policy asks for a remote that
	// they lack and whose deadline has not passed ("grace") or has ("overdue").
	Deadline string
	Policy   *RemotePolicy
	// Missing, with Policy and AssetsPolicy, keeps the spaces with a last day: for
	// the notes ("notes"), for the attachments ("assets"), or either ("any").
	Missing      string
	AssetsPolicy *RemotePolicy
	// Pinned and Exempt keep the pinned spaces, and those an administrator
	// exempted.
	Pinned, Exempt bool
	// IdleBefore keeps the spaces last used before it, or never (idleDays).
	IdleBefore time.Time
	// Sort and Order: one of SpaceSorts, and "asc" or "desc" ("" for the default
	// of the sort).
	Sort, Order string
	// After is the cursor of the page before ("" for the first).
	After string
	// Limit is the page size; at most one more row is read to learn whether
	// there is another page.
	Limit int
}

// deadlineCond is the SQL that keeps the spaces in their days or past their last
// one under the policies, one for the notes and one for the attachments: past it
// when either is, in their days while neither is. askedSQL and lastDaySQL decide;
// the set of ids beside them only names every space that can be one, as ranges of
// an index (created; spaces_lost and spaces_lost_t, which hold the spaces that
// lost a remote, and which the literal "<> 0" lets the planner use). An OR of the
// ranges in the one WHERE makes SQLite walk the whole created index, so they are
// put to the database as a union, inside the scope sc of the list.
func deadlineCond(ps []RemotePolicy, which string, sc Scope) (string, []any) {
	overdue := which == "overdue"
	var either, not, sub []string
	var eargs, nargs, sargs []any
	for _, p := range ps {
		if !p.Active() {
			continue
		}
		asked, aargs := askedSQL(p)
		last, largs := lastDaySQL(p)
		passed := `(CASE WHEN ` + asked + ` AND ` + last + ` < CAST(? AS BIGINT) THEN 1 ELSE 0 END) = `
		if overdue {
			if ms(p.Since) >= ms(p.Now)-p.Grace.Milliseconds() {
				continue // nobody's days ended before they began
			}
			either = append(either, passed+`1`)
			eargs = append(eargs, concat(aargs, largs, ms(p.Now))...)
		} else {
			either = append(either, `(`+asked+` AND `+last+` >= CAST(? AS BIGINT))`)
			eargs = append(eargs, concat(aargs, largs, ms(p.Now))...)
			not = append(not, passed+`0`)
			nargs = append(nargs, concat(aargs, largs, ms(p.Now))...)
		}
		q, a := deadlineCandidates(p, overdue, sc)
		sub, sargs = append(sub, q...), append(sargs, a...)
	}
	if len(either) == 0 {
		return "1 = 0", nil
	}
	cond := `(` + strings.Join(either, " OR ") + `)`
	if len(not) > 0 {
		cond += ` AND ` + strings.Join(not, " AND ")
	}
	return cond + ` AND s.id IN (` + strings.Join(sub, " UNION ALL ") + `)`, concat(eargs, nargs, sargs)
}

// deadlineCandidates are the queries that name every space that can be in its
// days, or past its last one, under p.
func deadlineCandidates(p RemotePolicy, overdue bool, sc Scope) (sub []string, sargs []any) {
	since, from, cut := ms(p.Since), ms(p.From), ms(p.Now)-p.Grace.Milliseconds()
	type term struct {
		sql  string
		args []any
	}
	column := "d.remote_lost_at"
	if p.Assets {
		column = "d.assets_lost_at"
	}
	lost := func(least int64) term { return term{column + ` <> 0 AND ` + column + ` >= ?`, []any{least}} }
	var terms []term
	switch {
	case overdue && p.All:
		terms = []term{{`d.created < ?`, []any{cut}}}
	case overdue:
		terms = []term{{`d.created >= ? AND d.created < ?`, []any{from, cut}}, lost(from)}
	case since >= cut && p.All:
		// Everybody's days are still running.
		terms = []term{{`d.created >= ?`, []any{int64(math.MinInt64)}}}
	case since >= cut:
		terms = []term{{`d.created >= ?`, []any{from}}, lost(from)}
	case p.All:
		terms = []term{{`d.created >= ?`, []any{cut}}, lost(cut)}
	default:
		terms = []term{{`d.created >= ?`, []any{max(from, cut)}}, lost(cut)}
	}
	for _, tm := range terms {
		scope, scargs := sc.spaceCond("d.tenant_id", "d.personal_of IS NULL")
		sub = append(sub, `SELECT d.id FROM spaces d WHERE `+scope+` AND `+tm.sql)
		sargs = append(append(sargs, scargs...), tm.args...)
	}
	if !overdue {
		// A prolonged day keeps in its days a space the ranges above leave out.
		scope, scargs := sc.spaceCond("d.tenant_id", "d.personal_of IS NULL")
		sub = append(sub,
			`SELECT d.id FROM storage_deadlines sd JOIN space_members um ON um.user_id = sd.subject_id AND um.role = 'owner' JOIN spaces d ON d.id = um.space_id
				WHERE sd.subject_kind = 'user' AND sd.until <> 0 AND sd.until >= ? AND `+scope,
			`SELECT d.id FROM storage_deadlines sd JOIN group_members gm ON gm.user_id = sd.subject_id
				JOIN space_groups sg ON sg.group_id = gm.group_id AND sg.role = 'owner' JOIN spaces d ON d.id = sg.space_id
				WHERE sd.subject_kind = 'user' AND sd.until <> 0 AND sd.until >= ? AND `+scope,
			`SELECT d.id FROM storage_deadlines sd JOIN spaces d ON d.tenant_id = sd.subject_id
				WHERE sd.subject_kind = 'tenant' AND sd.until <> 0 AND sd.until >= ? AND `+scope)
		for range 3 {
			sargs = append(append(sargs, ms(p.Now)), scargs...)
		}
	}
	return sub, sargs
}

// missingCond is the SQL that keeps the spaces with a last day under p, passed or not.
func missingCond(p RemotePolicy) (string, []any) {
	asked, aargs := askedSQL(p)
	last, largs := lastDaySQL(p)
	return `(` + asked + ` AND ` + last + ` IS NOT NULL)`, concat(aargs, largs)
}

// ListAllSpaces returns one page of the spaces in the scope: the first owner and
// the number of members come with the page only. next is the cursor of the
// following page, "" at the end. A sort or order it does not know, or a cursor
// made for another sort, is ErrBadCursor or ErrBadFilter.
func ListAllSpaces(ctx context.Context, q Q, sc Scope, f SpaceFilter) (out []AdminSpace, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Sort == "" {
		f.Sort = "created"
	}
	k, ok := pickSort("spaces", spaceSorts, f.Sort, f.Order)
	if !ok {
		return nil, "", ErrBadFilter
	}
	var where []string
	var args []any
	sCond, sArgs := sc.spaceCond("s.tenant_id", "s.personal_of IS NULL")
	where, args = append(where, sCond), append(args, sArgs...)
	add := func(c string, a ...any) { where, args = append(where, c), append(args, a...) }
	if f.ID != "" {
		add(`s.id = ?`, f.ID)
	}
	if len(f.IDs) > 0 {
		ids := make([]any, len(f.IDs))
		for i, id := range f.IDs {
			ids[i] = id
		}
		add(`s.id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, ids...)
	}
	if f.Owner != "" {
		add(`s.usage_user = ?`, f.Owner)
	}
	if f.Query != "" {
		add(`s.name_key LIKE ? ESCAPE '\'`, "%"+likeEscape(FoldName(f.Query))+"%")
	}
	switch f.Cache {
	case "":
	case "local":
		add(`s.remote_via = ''`)
	case "evicted", "partial", "archived":
		add(`s.remote_via <> '' AND s.cache_state = '` + f.Cache + `'`)
	case "full":
		add(`s.remote_via <> '' AND s.cache_state NOT IN ('evicted', 'partial', 'archived')`)
	case "restoring":
		add(`1 = 0`) // not stored: it is in memory
	default:
		return nil, "", ErrBadFilter
	}
	switch f.Remote {
	case "":
	case "none":
		add(`s.remote_via = ''`)
	case "ok", "offline":
		add(`s.remote_state = ?`, f.Remote)
	case "error":
		add(`s.remote_state IN ('error', 'rewritten')`)
	case "rescued":
		// Content set aside by a refetch: the few remotes the partial index
		// remotes_rescued holds, not a walk of the spaces in error.
		add(`s.id IN (SELECT space_id FROM remotes WHERE role = 'content' AND error_kind = 'rescued')`)
	default:
		return nil, "", ErrBadFilter
	}
	switch f.Deadline {
	case "":
	case "grace", "overdue":
		var ps []RemotePolicy
		for _, p := range []*RemotePolicy{f.Policy, f.AssetsPolicy} {
			if p != nil {
				ps = append(ps, *p)
			}
		}
		c, a := deadlineCond(ps, f.Deadline, sc)
		add(c, a...)
	default:
		return nil, "", ErrBadFilter
	}
	switch f.Missing {
	case "":
	case "notes", "assets", "any":
		var either []string
		var margs []any
		for _, w := range []struct {
			name string
			p    *RemotePolicy
		}{{"notes", f.Policy}, {"assets", f.AssetsPolicy}} {
			if (f.Missing == w.name || f.Missing == "any") && w.p != nil && w.p.Active() {
				c, a := missingCond(*w.p)
				either, margs = append(either, c), append(margs, a...)
			}
		}
		if len(either) == 0 {
			either = []string{"1 = 0"}
		}
		add(`(`+strings.Join(either, " OR ")+`)`, margs...)
	default:
		return nil, "", ErrBadFilter
	}
	if f.Pinned {
		add(`s.pinned <> 0`)
	}
	if f.Exempt {
		add(`s.exempt <> 0`)
	}
	if !f.IdleBefore.IsZero() {
		add(`s.last_used < ?`, ms(f.IdleBefore))
	}
	pq := pageQuery{k: k, idCol: "s.id", cursor: f.After, limit: f.Limit}
	var vals []any // the sort value of each row, for the cursor
	err = pq.run(func(extra string, eargs []any, orderBy string, n int, none bool) (int, error) {
		w := append(append([]string(nil), where...), extra)
		a := append(append([]any(nil), args...), eargs...)
		a = append(a, n)
		got, err := queryAdminSpaces(ctx, q, strings.Join(nonEmpty(w), " AND "), orderBy, a)
		if err != nil {
			return 0, err
		}
		for _, r := range got {
			vals = append(vals, sortValueOf(f.Sort, r))
		}
		out = append(out, got...)
		return len(got), nil
	})
	if err != nil {
		return nil, "", err
	}
	if len(out) > f.Limit {
		last := out[f.Limit-1]
		next = k.cursorOf(vals[f.Limit-1], last.ID, sortMissing(f.Sort, last))
		out = out[:f.Limit]
	}
	return out, next, nil
}

func nonEmpty(l []string) []string {
	var out []string
	for _, s := range l {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// sortValueOf is the value of the sort in a row, as the cursor keeps it.
func sortValueOf(sort string, r AdminSpace) any {
	switch sort {
	case "name":
		return r.NameKey
	case "bytes":
		if r.SizeBytes != nil {
			return *r.SizeBytes
		}
		return int64(0)
	case "lastUsed":
		if r.Storage.LastUsed.IsZero() {
			return int64(0)
		}
		return ms(r.Storage.LastUsed)
	}
	return ms(r.Created)
}

// sortMissing says the row is in the range of rows without a value of the sort.
func sortMissing(sort string, r AdminSpace) bool {
	switch sort {
	case "bytes":
		return r.SizeBytes == nil
	case "lastUsed":
		return r.Storage.LastUsed.IsZero()
	}
	return false
}

func queryAdminSpaces(ctx context.Context, q Q, where, orderBy string, args []any) (out []AdminSpace, err error) {
	rows, err := q.Query(ctx, `SELECT p.id, p.name, p.personal_of, p.inbox, p.created, p.disabled, p.size_bytes,
			(SELECT sm.size_at FROM space_measure sm WHERE sm.space_id = p.id), p.members, p.tenant_id, u.id, u.username, u.name,
			p.last_used, p.cache_state, p.pinned, p.exempt, p.index_bytes, p.cred_type, p.provider, p.owner_exempt, p.has_assets, p.location, p.remote_state, p.name_key, p.remote_lost_at, p.kept, p.archived_at, p.storage_mode, p.storage_target, p.open_to, p.open_role, p.disk_bytes, p.`+strings.Join(factsNames, ", p.")+`
		FROM (SELECT s.id, s.name, s.name_key, s.personal_of, s.inbox, s.created, s.disabled, s.size_bytes, s.tenant_id,
			s.last_used, s.cache_state, s.pinned, s.exempt, s.index_bytes, s.location, s.remote_state, s.remote_lost_at, s.kept, s.archived_at, s.storage_mode, s.storage_target, s.open_to, s.open_role, s.disk_bytes,
			COALESCE((SELECT r.cred_type FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '' AND `+usableRemote+`), '') AS cred_type,
			COALESCE((SELECT r.provider FROM remotes r WHERE r.space_id = s.id AND r.role = 'content' AND r.url <> '' AND `+usableRemote+`), '') AS provider,
			(SELECT COUNT(*) FROM remotes ar WHERE ar.space_id = s.id AND ar.role = 'assets' AND ar.url <> '') AS has_assets,
			(CASE WHEN `+ownerExemptSQL+` THEN 1 ELSE 0 END) AS owner_exempt,
			(SELECT COUNT(*) FROM space_members m WHERE m.space_id = s.id) AS members,
			`+factsSelect+`,
			(SELECT m.user_id FROM space_members m WHERE m.space_id = s.id AND m.role = 'owner' ORDER BY m.created, m.user_id LIMIT 1) AS owner_id
			FROM spaces s WHERE `+where+` ORDER BY `+orderBy+` LIMIT ?) p
		LEFT JOIN users u ON u.id = p.owner_id
		ORDER BY `+strings.ReplaceAll(strings.ReplaceAll(orderBy, "s.id", "p.id"), "s.", "p."), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s AdminSpace
		var personal, ownerID, ownerUser, ownerName sql.NullString
		var created, disabled int64
		var size, sizeAt sql.NullInt64
		var used, pinned, exempt, ownerExempt, hasAssets, lost, kept, archivedAt int64
		var more factsRow
		if err := rows.Scan(append([]any{&s.ID, &s.Name, &personal, &s.Inbox, &created, &disabled, &size, &sizeAt, &s.Members, &s.TenantID, &ownerID, &ownerUser, &ownerName,
			&used, &s.Storage.Cache, &pinned, &exempt, &s.Storage.IndexBytes, &s.CredType, &s.Provider, &ownerExempt, &hasAssets, &s.Location, &s.RemoteState, &s.NameKey, &lost, &kept, &archivedAt, &s.StorageMode, &s.StorageTarget, &s.Open.To, &s.Open.Role, &s.Storage.DiskBytes}, more.dest()...)...); err != nil {
			return nil, err
		}
		if used > 0 {
			s.Storage.LastUsed = fromMS(used)
		}
		s.Storage.Pinned, s.Storage.Exempt, s.OwnerExempt = pinned != 0, exempt != 0, ownerExempt != 0
		s.Storage.AssetsRepo = hasAssets != 0
		s.Assets, s.Until = more.facts()
		s.Storage.Kept = kept != 0
		if archivedAt > 0 {
			s.Storage.ArchivedAt = fromMS(archivedAt)
		}
		if lost > 0 {
			s.RemoteLostAt = fromMS(lost)
		}
		s.Personal, s.Created, s.Disabled, s.DisabledBy = personal.Valid, fromMS(created), disabled != 0, DisabledByOf(disabled)
		// A space whose first measurement failed has a size_at (it was put at the
		// back of the queue, see SkipSpaceSize) but no size: it is reported as
		// not measured, both null, never a time with nothing measured.
		if size.Valid {
			v := size.Int64
			s.SizeBytes = &v
			if sizeAt.Valid {
				t := fromMS(sizeAt.Int64)
				s.SizeAt = &t
			}
		}
		if ownerID.Valid {
			s.Owner = &AdminOwner{ID: ownerID.String, Username: ownerUser.String, Name: ownerName.String}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// --- people ----------------------------------------------------------------------

var personSorts = []sortSpec{
	{name: "held", col: "p.held_bytes", desc: true},
	{name: "bytes", col: "p.bytes", desc: true},
	{name: "lastActive", col: "p.last_active", desc: true, none: "p.last_active = 0", has: "p.last_active > 0"},
	{name: "created", col: "p.created"},
	{name: "spaces", col: "p.spaces", desc: true},
}

// dueSort is by the nearest last day, of the table of those who are not done:
// a list that is narrowed to them sorts by it too (DueSort).
var dueSort = sortSpec{name: DueSort, col: "due.day"}

// DueSort names the sort by the nearest last day.
const DueSort = "deadline"

// PersonSorts and the like are the names ListPeople accepts.
var (
	PersonSorts   = []string{"held", "bytes", "lastActive", "created", "spaces"}
	PersonRemotes = []string{"none", "some"}
)

// PersonUsage is one person with what the server holds for them: their usage row
// and the person.
type PersonUsage struct {
	ID, TenantID, Username, Name string
	Disabled                     bool
	Created                      time.Time
	LastActive, FirstWrite       time.Time // zero: never
	Dormant, Connected           bool
	Spaces, RemoteSpaces         int64
	EvictedSpaces, PinnedSpaces  int64
	GraceSpaces, OverdueSpaces   int64
	UsageBytes, HeldBytes        int64
	Measured                     time.Time // zero: never
	// Due is what they have not done, where the list was asked for it, and
	// NeverSignedIn goes with it.
	Due           *DueCounts
	NeverSignedIn bool
}

// PeopleFilter picks a page of ListPeople. The filters combine.
type PeopleFilter struct {
	// ID keeps one person.
	ID string
	// Query keeps the people whose username or name contains it, ignoring case.
	Query string
	// Dormant keeps the people who never used the server nor connected anything.
	Dormant bool
	// Remote: "none" (no space follows a remote) or "some".
	Remote string
	// Deadline: "grace" (a space of theirs is in its grace period) or "overdue".
	Deadline string
	// InactiveBefore keeps the people last active before it, or never.
	InactiveBefore time.Time
	// Disabled keeps the disabled (true) or the enabled (false) people.
	Disabled *bool
	// Due narrows the list to those who are not done; the sort "deadline" needs it.
	Due *DueFilter
	// Days are the policies in force: GraceSpaces, OverdueSpaces and Deadline
	// count by the day at the time of the question; none while they ask nothing.
	Days        []RemotePolicy
	Sort, Order string
	After       string
	Limit       int
}

// ListPeople returns one page of the people in the scope with what they hold,
// by the usage rows' indexes. A person who is deleted is not listed.
func ListPeople(ctx context.Context, q Q, d Dialect, sc Scope, f PeopleFilter) (out []PersonUsage, next string, err error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Sort == "" {
		f.Sort = "held"
	}
	sorts := personSorts
	if f.Due != nil {
		sorts = append(slices.Clip(sorts), dueSort)
	}
	k, ok := pickSort("people", sorts, f.Sort, f.Order)
	if !ok {
		return nil, "", ErrBadFilter
	}
	cond, cargs := sc.person("p.id")
	tcond, targs := sc.listRows("p.tenant_id")
	where := []string{`p.kind = 'user'`, cond, tcond, `u.deleted_at IS NULL`}
	args := append(append([]any(nil), cargs...), targs...)
	add := func(c string, a ...any) { where, args = append(where, c), append(args, a...) }
	if f.ID != "" {
		add(`p.id = ?`, f.ID)
	}
	if f.Query != "" {
		c, a := personMatches("u.", f.Query)
		add(c, a...)
	}
	if f.Dormant {
		add(`p.dormant = 1`)
	}
	switch f.Remote {
	case "":
	case "none":
		add(`p.remote_spaces = 0`)
	case "some":
		add(`p.remote_spaces > 0`)
	default:
		return nil, "", ErrBadFilter
	}
	switch f.Deadline {
	case "":
	case "grace", "overdue":
		query, qargs := dayCountsSQL(f.Days, "", nil)
		if query == "" {
			add(`1 = 0`)
			break
		}
		past := `0`
		if f.Deadline == "overdue" {
			past = `1`
		}
		add(`(p.id, p.tenant_id) IN (SELECT c.usage_user, c.tenant_id FROM (`+query+`) c WHERE c.past = `+past+`)`, qargs...)
	default:
		return nil, "", ErrBadFilter
	}
	if !f.InactiveBefore.IsZero() {
		add(`p.last_active < ?`, ms(f.InactiveBefore))
	}
	if f.Disabled != nil {
		add(`u.disabled = ?`, b2i(*f.Disabled))
	}
	from, extraCols := `usage p JOIN users u ON u.id = p.id`, ""
	if f.Due != nil {
		missing, known := missingDue(f.Due.Missing)
		if !known || missing == "" {
			return nil, "", ErrBadFilter
		}
		table, targs := dueByOwner(SubjectUser, *f.Due)
		from += ` JOIN ` + table + ` due ON due.who = p.id`
		// The table's placeholders come before those of the conditions.
		args = append(append([]any(nil), targs...), args...)
		where = append(where, missing)
		extraCols = `, due.day, ` + dueSelect(SubjectUser, "p.id") + `, CASE WHEN u.last_active IS NULL AND NOT EXISTS (SELECT 1 FROM sessions se WHERE se.user_id = u.id) THEN 1 ELSE 0 END`
	}
	pq := pageQuery{k: k, idCol: "p.id", cursor: f.After, limit: f.Limit}
	var vals []any
	err = pq.run(func(extra string, eargs []any, orderBy string, n int, none bool) (int, error) {
		w := append(append([]string(nil), where...), extra)
		a := append(append([]any(nil), args...), eargs...)
		a = append(a, n)
		rows, err := q.Query(ctx, `SELECT p.id, p.tenant_id, u.username, u.name, u.disabled, p.created, p.last_active, u.first_write, p.dormant, p.connected,
				p.spaces, p.remote_spaces, p.evicted_spaces, p.pinned_spaces, p.bytes, p.held_bytes, p.measured`+extraCols+`
			FROM `+from+` WHERE `+strings.Join(nonEmpty(w), " AND ")+` ORDER BY `+orderBy+` LIMIT ?`, a...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		got := 0
		for rows.Next() {
			var e PersonUsage
			var disabled, created, active, dormant, connected, measured int64
			var first sql.NullInt64
			dest := []any{&e.ID, &e.TenantID, &e.Username, &e.Name, &disabled, &created, &active, &first, &dormant, &connected,
				&e.Spaces, &e.RemoteSpaces, &e.EvictedSpaces, &e.PinnedSpaces, &e.UsageBytes, &e.HeldBytes, &measured}
			var day, never int64
			var due dueScan
			if f.Due != nil {
				dest = append(append(append(dest, &day), due.dest()...), &never)
			}
			if err := rows.Scan(dest...); err != nil {
				return 0, err
			}
			if f.Due != nil {
				counts := due.counts()
				e.Due, e.NeverSignedIn = &counts, never != 0
			}
			e.Disabled, e.Created, e.Dormant, e.Connected = disabled != 0, fromMS(created), dormant != 0, connected != 0
			if active > 0 {
				e.LastActive = fromMS(active)
			}
			if first.Valid {
				e.FirstWrite = fromMS(first.Int64)
			}
			if measured > 0 {
				e.Measured = fromMS(measured)
			}
			out = append(out, e)
			v := personSortValue(f.Sort, e)
			if f.Sort == "deadline" {
				v = day
			}
			vals = append(vals, v)
			got++
		}
		return got, rows.Err()
	})
	if err != nil {
		return nil, "", err
	}
	if len(out) > f.Limit {
		last := out[f.Limit-1]
		next = k.cursorOf(vals[f.Limit-1], last.ID, f.Sort == "lastActive" && last.LastActive.IsZero())
		out = out[:f.Limit]
	}
	if err := countDays(ctx, q, out, f.Days); err != nil {
		return nil, "", err
	}
	return out, next, nil
}

// countDays sets the GraceSpaces and OverdueSpaces of the people of a page.
func countDays(ctx context.Context, q Q, page []PersonUsage, days []RemotePolicy) error {
	if len(page) == 0 || len(days) == 0 {
		return nil
	}
	ids := make([]any, len(page))
	for i, e := range page {
		ids[i] = e.ID
	}
	counts, err := dayCounts(ctx, q, days, `s.usage_user IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, ids)
	if err != nil {
		return err
	}
	for i, e := range page {
		c := counts[[2]string{e.ID, e.TenantID}]
		page[i].GraceSpaces, page[i].OverdueSpaces = c.Grace, c.Overdue
	}
	return nil
}

func personSortValue(sort string, e PersonUsage) any {
	switch sort {
	case "bytes":
		return e.UsageBytes
	case "lastActive":
		if e.LastActive.IsZero() {
			return int64(0)
		}
		return ms(e.LastActive)
	case "created":
		return ms(e.Created)
	case "spaces":
		return e.Spaces
	}
	return e.HeldBytes
}

// GetPerson returns one person as the list shows them, or ErrNotFound.
func GetPerson(ctx context.Context, q Q, d Dialect, sc Scope, id string, days ...RemotePolicy) (PersonUsage, error) {
	rows, _, err := ListPeople(ctx, q, d, sc, PeopleFilter{ID: id, Limit: 1, Days: days})
	if err != nil {
		return PersonUsage{}, err
	}
	if len(rows) == 0 {
		return PersonUsage{}, ErrNotFound
	}
	e := rows[0]
	if sc.all {
		// Across the site a person is one: what their spaces hold in every
		// tenant, where the list shows their row of the personal home.
		var measured int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(SUM(spaces), 0), COALESCE(SUM(remote_spaces), 0), COALESCE(SUM(evicted_spaces), 0), COALESCE(SUM(pinned_spaces), 0),
			COALESCE(SUM(bytes), 0), COALESCE(SUM(held_bytes), 0), COALESCE(MAX(measured), 0)
			FROM usage WHERE kind = 'user' AND id = ?`, id).
			Scan(&e.Spaces, &e.RemoteSpaces, &e.EvictedSpaces, &e.PinnedSpaces, &e.UsageBytes, &e.HeldBytes, &measured); err != nil {
			return PersonUsage{}, err
		}
		counts, err := dayCounts(ctx, q, days, `s.usage_user = ?`, []any{id})
		if err != nil {
			return PersonUsage{}, err
		}
		e.GraceSpaces, e.OverdueSpaces = 0, 0
		for _, c := range counts {
			e.GraceSpaces, e.OverdueSpaces = e.GraceSpaces+c.Grace, e.OverdueSpaces+c.Overdue
		}
		if measured > 0 {
			e.Measured = fromMS(measured)
		}
	}
	return e, nil
}

// --- the summary -----------------------------------------------------------------

// StorageSummary is the totals of the storage administration for a tenant or the
// whole server: the usage rows' sums, never a walk of anything.
type StorageSummary struct {
	Local, Full, Partial, Evicted, Archived int64
	People, Dormant                         int64
	HeldBytes, UsageBytes                   int64
	InGrace, Overdue                        int64
	Measured                                time.Time // zero: never
	RecycleItems, RecycleBytes              int64
	ExportItems, ExportBytes                int64
}

// GetStorageSummary reads the summary of the scope: one usage row for a tenant,
// one aggregate over the tenants' rows for every tenant. The recycle bin and the
// exports are counted in the scope as their lists are (a tenant administrator
// sees neither a personal space's item nor a site administrator's export).
// InGrace and Overdue count by the day at the time of the question under the
// policies days.
func GetStorageSummary(ctx context.Context, q Q, sc Scope, days ...RemotePolicy) (StorageSummary, error) {
	var s StorageSummary
	cond, args := sc.cond("tenant_id")
	// The personal home counts the accounts in no organisation, and an
	// organisation its active members: across the site the people (and the dormant
	// among them) are the home's together with the accounts in an organisation
	// (org_people), once each, not a sum that counts a person once for each place.
	people, dormant := "SUM(people)", "SUM(dormant)"
	if sc.all {
		people, dormant = "SUM(CASE WHEN id = '"+DefaultTenantID+"' THEN people + org_people ELSE 0 END)", "SUM(CASE WHEN id = '"+DefaultTenantID+"' THEN dormant + org_dormant ELSE 0 END)"
	}
	var spaces, remote, partial, measured int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(spaces), 0), COALESCE(SUM(remote_spaces), 0), COALESCE(SUM(partial_spaces), 0), COALESCE(SUM(evicted_spaces), 0),
		COALESCE(SUM(archived_spaces), 0), COALESCE(`+people+`, 0), COALESCE(`+dormant+`, 0), COALESCE(SUM(held_bytes), 0), COALESCE(SUM(bytes), 0)
		FROM usage WHERE kind = 'tenant' AND `+cond, args...).
		Scan(&spaces, &remote, &partial, &s.Evicted, &s.Archived, &s.People, &s.Dormant, &s.HeldBytes, &s.UsageBytes)
	if err != nil {
		return s, err
	}
	scope, scargs := sc.cond("s.tenant_id")
	counts, err := dayCounts(ctx, q, days, scope, scargs)
	if err != nil {
		return s, err
	}
	for _, c := range counts {
		s.InGrace, s.Overdue = s.InGrace+c.Grace, s.Overdue+c.Overdue
	}
	// When a space of the scope was last measured: the newest of the queue, one
	// lookup of its index.
	if err := q.QueryRow(ctx, `SELECT COALESCE(MAX(measured_at), 0) FROM space_measure WHERE `+cond, args...).Scan(&measured); err != nil {
		return s, err
	}
	s.Local, s.Partial = max(spaces-remote, 0), partial
	s.Full = max(remote-partial-s.Evicted-s.Archived, 0)
	if measured > 0 {
		s.Measured = fromMS(measured)
	}
	rc, ra := sc.spaceCond("tenant_id", "personal = 0")
	if err := q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM recycle_items WHERE `+rc, ra...).Scan(&s.RecycleItems, &s.RecycleBytes); err != nil {
		return s, err
	}
	ec, ea := jobCond(sc)
	err = q.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes_done), 0) FROM jobs WHERE kind = 'export' AND state = 'done' AND `+ec, ea...).Scan(&s.ExportItems, &s.ExportBytes)
	return s, err
}

// --- the deadline counts ---------------------------------------------------------

// DayCounts is how many spaces are in their days and past their last one.
type DayCounts struct{ Grace, Overdue int64 }

// dayCountsSQL is a query of the spaces that have a last day under ps: usage_user,
// tenant_id and past, 1 once that day is over and 0 before it. A space counts
// once: it is past when the day of the notes or of the attachments is. cond
// narrows the spaces s. The query is "" while nothing is asked.
func dayCountsSQL(ps []RemotePolicy, cond string, cargs []any) (string, []any) {
	var cols, grace, overdue, asks []string
	var colArgs, askArgs []any
	var now int64
	for i, p := range ps {
		if !p.Active() {
			continue
		}
		asked, aargs := askedSQL(p)
		last, largs := lastDaySQL(p)
		col := "last" + strconv.Itoa(i)
		cols = append(cols, `(CASE WHEN `+asked+` THEN `+last+` END) AS `+col)
		colArgs = append(colArgs, concat(aargs, largs)...)
		asks = append(asks, `(`+asked+`)`)
		askArgs = append(askArgs, aargs...)
		grace = append(grace, `x.`+col+` IS NOT NULL`)
		overdue = append(overdue, `COALESCE(x.`+col+`, 9223372036854775807) < CAST(? AS BIGINT)`)
		now = ms(p.Now)
	}
	if len(cols) == 0 {
		return "", nil
	}
	var nows []any
	for range overdue {
		nows = append(nows, now)
	}
	where := `(` + strings.Join(asks, " OR ") + `)`
	if cond != "" {
		where += ` AND ` + cond
	}
	return `SELECT x.usage_user, x.tenant_id, CASE WHEN (` + strings.Join(overdue, " OR ") + `) THEN 1 ELSE 0 END AS past
		FROM (SELECT s.usage_user, s.tenant_id, ` + strings.Join(cols, ", ") + ` FROM spaces s WHERE ` + where + `) x
		WHERE ` + strings.Join(grace, " OR "), concat(nows, colArgs, askArgs, cargs)
}

// dayCounts counts the spaces of dayCountsSQL by the person they are counted for
// and their tenant.
func dayCounts(ctx context.Context, q Q, ps []RemotePolicy, cond string, cargs []any) (map[[2]string]DayCounts, error) {
	out := map[[2]string]DayCounts{}
	query, args := dayCountsSQL(ps, cond, cargs)
	if query == "" {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT usage_user, tenant_id, COALESCE(SUM(1 - past), 0), COALESCE(SUM(past), 0) FROM (`+query+`) c GROUP BY usage_user, tenant_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var user, tenant string
		var c DayCounts
		if err := rows.Scan(&user, &tenant, &c.Grace, &c.Overdue); err != nil {
			return nil, err
		}
		out[[2]string{user, tenant}] = c
	}
	return out, rows.Err()
}

// CountDays is how many spaces of a tenant ("" for every one) are in their days
// and past their last one under the policies, on the day of the question.
func CountDays(ctx context.Context, q Q, tenant string, ps ...RemotePolicy) (total DayCounts, err error) {
	cond, args := "", []any(nil)
	if tenant != "" {
		cond, args = `s.tenant_id = ?`, []any{tenant}
	}
	counts, err := dayCounts(ctx, q, ps, cond, args)
	for _, c := range counts {
		total.Grace, total.Overdue = total.Grace+c.Grace, total.Overdue+c.Overdue
	}
	return total, err
}

// SettleDeadlines writes how many spaces of each person and each tenant are in
// their grace period and past their deadline under the policy. These two numbers
// change with the clock and with the policy, not only with a write, so they are
// not kept by difference: this one grouped query over the spaces that lack what
// is required, run every hour, when the policy changes and by the daily recount,
// sets them. It writes only the rows that differ and reports how many. What is
// shown counts by the day at the time of the question instead.
func (s *Store) SettleDeadlines(ctx context.Context, ps ...RemotePolicy) (changed int, err error) {
	type pair struct{ grace, overdue int64 }
	want := map[string]pair{}
	counts, err := dayCounts(ctx, s.Q(), ps, "", nil)
	if err != nil {
		return 0, err
	}
	// The two counts of each person and of each tenant.
	for k, c := range counts {
		add := func(key string) {
			w := want[key]
			want[key] = pair{w.grace + c.Grace, w.overdue + c.Overdue}
		}
		if user, tenant := k[0], k[1]; user != "" {
			add(UsageUser + "\x00" + user + "\x00" + tenant)
		}
		add(UsageTenant + "\x00" + k[1])
	}
	err = s.Tx(ctx, func(q Q) error {
		rows, err := q.Query(ctx, `SELECT kind, id, tenant_id, grace_spaces, overdue_spaces FROM usage WHERE grace_spaces <> 0 OR overdue_spaces <> 0`)
		if err != nil {
			return err
		}
		have := map[string]pair{}
		for rows.Next() {
			var kind, id, tenant string
			var g, o int64
			if err := rows.Scan(&kind, &id, &tenant, &g, &o); err != nil {
				rows.Close()
				return err
			}
			if kind == UsageUser {
				id += "\x00" + tenant
			}
			have[kind+"\x00"+id] = pair{g, o}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		set := func(k string, w pair) error {
			parts := strings.SplitN(k, "\x00", 3)
			tenant := parts[1] // a tenant's row is under itself
			if len(parts) == 3 {
				tenant = parts[2]
			}
			res, err := q.Exec(ctx, `UPDATE usage SET grace_spaces = ?, overdue_spaces = ? WHERE kind = ? AND id = ? AND tenant_id = ? AND (grace_spaces <> ? OR overdue_spaces <> ?)`,
				w.grace, w.overdue, parts[0], parts[1], tenant, w.grace, w.overdue)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				changed++
			}
			return nil
		}
		// The rows are written in the global order of the usage rows (the
		// personal home's first, then the tenants', then the people's; see
		// addUsage), never in the order of a map, so that a pass cannot wait for
		// an organisation's row while holding one a membership change wants first.
		type write struct {
			k string
			w pair
		}
		var writes []write
		for k, w := range want {
			if have[k] != w {
				writes = append(writes, write{k, w})
			}
		}
		for k := range have {
			if _, ok := want[k]; !ok {
				writes = append(writes, write{k, pair{}})
			}
		}
		home := UsageTenant + "\x00" + DefaultTenantID
		sort.Slice(writes, func(i, j int) bool {
			a, b := writes[i].k, writes[j].k
			if (a == home) != (b == home) {
				return a == home
			}
			return a < b
		})
		for _, x := range writes {
			if err := set(x.k, x.w); err != nil {
				return err
			}
		}
		return nil
	})
	return changed, err
}
