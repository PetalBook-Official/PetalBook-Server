package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/client/todos/repeat"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/todos"
)

// To-dos with reminders (Core's docs/api.md, "To-dos"; docs/design/milestones/todo-reminders.md): a person's own list,
// each with an optional time to be reminded. Every route acts on the caller's own rows and takes no person, so no one
// else's can be named; none is reachable with a token (tokenAllowed), in a view as a person (viewableRoutes), by an
// administrator's scope header (400 invalid, as for every route that is not administration), or in single-user mode, and
// none acts in an organisation (proofFree) except the three on a page, which are routes of the space and so enter its
// organisation. A session made by an organisation's single sign-on by the domain rule reaches the list, the count, a
// change and a deletion, and sees only that organisation's spaces' to-dos.

func init() {
	routeTable = append(routeTable, todoRoutes...)
	for _, rt := range todoRoutes {
		if rt.access.kind != kindSpace {
			proofFree[rt.method+" "+rt.pattern] = true
		}
	}
	for _, k := range []string{"GET /api/todos", "GET /api/todos/due", "PATCH /api/todos/{id}", "DELETE /api/todos/{id}"} {
		scopedRoutes[k] = true
	}
	// Only the read answers from the index of an evicted space; a change reads the page's summary like any write.
	indexOnlyRoutes["GET /api/spaces/{space}/pages/{id}/todo"] = true
}

var todoRoutes = []route{
	{"GET", "/api/todos", signedIn.always(), true, false, false, (*server).listTodos},
	{"GET", "/api/todos/due", signedIn.always(), true, false, false, (*server).todosDue},
	{"POST", "/api/todos", signedIn.always(), true, false, false, (*server).createTodo},
	{"POST", "/api/todos/email", signedIn.always(), true, false, false, (*server).todosEmail},
	{"PATCH", "/api/todos/{id}", signedIn.always(), true, false, false, (*server).patchTodo},
	{"DELETE", "/api/todos/{id}", signedIn.always(), true, false, false, (*server).deleteTodo},
	{"GET", "/api/spaces/{space}/pages/{id}/todo", inSpaceMembers(perm.Read).byLink().always(), true, false, false, (*server).getPageTodo},
	{"PUT", "/api/spaces/{space}/pages/{id}/todo", inSpaceMembers(perm.Read).byLink().always(), true, false, false, (*server).putPageTodo},
	{"DELETE", "/api/spaces/{space}/pages/{id}/todo", inSpaceMembers(perm.Read).byLink().always(), true, false, false, (*server).deletePageTodo},
}

const (
	// todoWritesPerMinute is how many changes one person may make in a minute.
	todoWritesPerMinute = 120
	// todoBodyLimit bounds a JSON body of the to-dos.
	todoBodyLimit = 16 << 10
	// todoMaxAhead is how far ahead a reminder may be set.
	todoMaxAheadYears = 5
)

// todoSpaceJSON is the space of a to-do.
type todoSpaceJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// todoJSON is a To-do of docs/api.md.
type todoJSON struct {
	ID           string         `json:"id"`
	Title        string         `json:"title"`
	Space        *todoSpaceJSON `json:"space"`
	Page         *string        `json:"page"`
	PageTitle    *string        `json:"pageTitle"`
	Access       string         `json:"access"`
	RemindAt     *string        `json:"remindAt"`
	TZ           string         `json:"tz"`
	Email        bool           `json:"email"`
	EmailAllowed bool           `json:"emailAllowed"`
	EmailOffBy   string         `json:"emailOffBy,omitempty"`
	Repeat       *repeat.Rule   `json:"repeat"`
	Done         *string        `json:"done"`
	FiredAt      *string        `json:"firedAt"`
	Late         bool           `json:"late"`
	Rev          int64          `json:"rev"`
	Created      string         `json:"created"`
	Updated      string         `json:"updated"`
}

func timePtr(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := rfc3339(t)
	return &s
}

// todoViews makes the To-do of each row for the caller: whether they can read its space now, the title of its page as
// the open index of the space has it (stored when it has changed; a closed space is not opened), whether the page is
// gone, and whether email is allowed for it. It also keeps the rows' marks true: a row whose space the person cannot
// read is marked lost (once), one whose space they can read again is cleared, so that the scheduler and the daily
// cleanup agree with what is shown. A row whose space the person can read but whose organisation this session has not
// proved itself to is shown as lost and not marked: it is not lost.
func (s *server) todoViews(c *call, rows []store.Todo) []todoJSON {
	ctx, user := c.r.Context(), c.user().ID
	type reach struct {
		name, tenant string
		ok, closed   bool
		// unknown: whether the person can read the space could not be found out, which shows it as lost and marks nothing.
		unknown bool
	}
	reached := map[string]reach{}
	reads := ctx
	if s.countsLink(c) {
		reads = spaces.WithLink(ctx)
	}
	pages := map[string][]string{}
	for _, r := range rows {
		if !r.HasPage() {
			continue
		}
		if _, seen := reached[r.SpaceID]; !seen {
			in, ok, err := s.spaces.ReadableSpace(reads, user, r.SpaceID)
			re := reach{name: in.Name, tenant: in.TenantID, ok: ok}
			if err != nil {
				// Not known: not shown as readable (a row must not tell what the person may not read), and not marked.
				s.log.Warn("could not read a person's spaces for their to-dos", "error", err)
				re = reach{unknown: true}
			}
			if re.ok && !in.LinkOnly && s.closed(c, in.TenantID) {
				re.closed = true
			}
			reached[r.SpaceID] = re
		}
		if re := reached[r.SpaceID]; re.ok && !re.closed {
			pages[r.SpaceID] = append(pages[r.SpaceID], r.PageID)
		}
	}
	titles, open := map[string]map[string]string{}, map[string]bool{}
	for space, ids := range pages {
		t, isOpen, err := s.spaces.PageTitles(space, ids)
		if err != nil {
			s.log.Warn("could not read the titles of pages for to-dos", "space", space, "error", err)
			continue
		}
		titles[space], open[space] = t, isOpen
	}
	var lost, found []string
	allowed := map[string]string{}
	// emailAllowed is todos.email for a tenant and, when it is off, who turned it off.
	emailAllowed := func(tenant string) (bool, string) {
		by, ok := allowed[tenant]
		if !ok {
			by = todos.EmailOffBy(ctx, s.settings, tenant)
			allowed[tenant] = by
		}
		return by == "", by
	}
	now := s.now().UTC()
	out := make([]todoJSON, len(rows))
	for i, r := range rows {
		v := todoJSON{ID: r.ID, Title: r.Title, Access: "ok", TZ: r.TZ, Email: r.Email(), Repeat: repeat.Parse(r.RRule),
			RemindAt: timePtr(r.RemindAt), Done: timePtr(r.DoneAt), FiredAt: timePtr(r.FiredAt), Late: r.Late, Rev: r.Rev,
			Created: rfc3339(r.Created), Updated: rfc3339(r.Updated)}
		tenant := store.DefaultTenantID
		if r.HasPage() {
			re := reached[r.SpaceID]
			switch {
			case re.unknown:
				v.Access = "lost"
			case !re.ok:
				v.Access = "lost"
				if r.LostAt.IsZero() {
					lost = append(lost, r.ID)
				}
			case re.closed:
				v.Access = "lost"
			default:
				tenant = re.tenant
				if !r.LostAt.IsZero() {
					found = append(found, r.ID)
				}
				title := r.PageTitle
				if open[r.SpaceID] {
					if t, ok := titles[r.SpaceID][r.PageID]; ok {
						if t != title {
							title = t
							if err := store.SetTodoPageTitle(ctx, s.opt.Store.Q(), r.ID, t); err != nil {
								s.log.Warn("could not store the title of a page for a to-do", "error", err)
							}
						}
					} else {
						v.Access = "gone"
					}
				}
				v.Space = &todoSpaceJSON{ID: r.SpaceID, Name: re.name}
				v.PageTitle = &title
				if v.Access == "ok" {
					page := r.PageID
					v.Page = &page
				}
			}
		}
		v.EmailAllowed, v.EmailOffBy = emailAllowed(tenant)
		out[i] = v
	}
	if len(lost) > 0 {
		if err := store.SetTodoLost(ctx, s.opt.Store.Q(), user, lost, now); err != nil {
			s.log.Warn("could not mark to-dos whose space a person cannot read", "error", err)
		}
	}
	if len(found) > 0 {
		if err := store.ClearTodoLost(ctx, s.opt.Store.Q(), user, found); err != nil {
			s.log.Warn("could not clear the mark of to-dos whose space a person can read again", "error", err)
		}
	}
	return out
}

// todoGate holds one person's changes to todoWritesPerMinute a minute; it answers 429 and returns false when they are over.
func (s *server) todoGate(c *call) bool {
	if wait, ok := s.todoWrites.TakeN(c.user().ID, 1); !ok {
		c.w.Header().Set("Retry-After", retrySeconds(wait))
		writeError(c.w, http.StatusTooManyRequests, "rate_limited", "Changing to-dos too often; wait a moment.")
		return false
	}
	return true
}

func todoNotFound(c *call) { writeError(c.w, http.StatusNotFound, "not_found", "No such to-do.") }

// scopedTenant is the one organisation the caller's session is limited to by its single sign-on ("" when it is not).
func scopedTenant(c *call) string { return auth.ScopedTo(c.p) }

// todoInScope says whether a to-do may be seen by this session: any for a session that is not limited to one
// organisation, else only one on a page of that organisation's spaces.
func (s *server) todoInScope(c *call, r store.Todo) bool {
	only := scopedTenant(c)
	if only == "" {
		return true
	}
	if !r.HasPage() {
		return false
	}
	in, ok, err := s.spaces.ReadableSpace(c.r.Context(), c.user().ID, r.SpaceID)
	return err == nil && ok && in.TenantID == only
}

// todoFail answers an error of the store for a write.
func (s *server) todoFail(c *call, err error) {
	switch {
	case errors.Is(err, store.ErrTodosFull):
		limit := int64(store.TodoMaxOpen)
		writeJSON(c.w, http.StatusConflict, errorBody{Error: "todos_full", Message: "You have as many open to-dos as there can be: finish or delete some.", Limit: &limit})
	case errors.Is(err, store.ErrNotFound):
		todoNotFound(c)
	case errors.Is(err, store.ErrTodoID):
		// The same words for one that has not the form of an id as for another person's.
		writeError(c.w, http.StatusBadRequest, "invalid", "That id cannot be used for a new to-do.")
	case errors.Is(err, store.ErrInvalidCursor):
		writeError(c.w, http.StatusBadRequest, "invalid", "That cursor is not one this list gave.")
	default:
		s.fail(c.w, err)
	}
}

// todoChanged answers 409 todo_changed with the row as it is now.
func (s *server) todoChanged(c *call, cur store.Todo) {
	views := s.todoViews(c, []store.Todo{cur})
	writeJSON(c.w, http.StatusConflict, struct {
		errorBody
		Todo todoJSON `json:"todo"`
	}{errorBody{Error: "todo_changed", Message: "This to-do was changed by something else; this is how it is now.", Request: localapi.RequestNumber(c.w)}, views[0]})
}

// listTodos is GET /api/todos.
func (s *server) listTodos(c *call) {
	q := c.r.URL.Query()
	done := false
	switch q.Get("state") {
	case "", "open":
	case "done":
		done = true
	default:
		writeError(c.w, http.StatusBadRequest, "invalid", `State is "open" or "done".`)
		return
	}
	limit, ok := listLimit(c, 50, store.TodoPage)
	if !ok {
		return
	}
	tenant, empty, ok := s.todoTenantFilter(c, q.Get("tenant"))
	if !ok {
		return
	}
	if empty {
		writeJSON(c.w, http.StatusOK, withFields(map[string]any{"items": []todoJSON{}, "next": nil, "asOf": todoAsOf(s.now())}, s.siteTodoEmail(c)))
		return
	}
	asOf := s.now()
	rows, err := store.ListTodos(c.r.Context(), s.opt.Store.Q(), c.user().ID, done, q.Get("cursor"), limit+1, tenant)
	if err != nil {
		s.todoFail(c, err)
		return
	}
	var next any
	if len(rows) > limit {
		rows = rows[:limit]
		next = store.TodoCursor(rows[len(rows)-1], done)
	}
	writeJSON(c.w, http.StatusOK, withFields(map[string]any{"items": s.todoViews(c, rows), "next": next, "asOf": todoAsOf(asOf)}, s.siteTodoEmail(c)))
}

// todoAsOf is the time a list was read, to the millisecond, as the rows have their changes: a phone says later which list
// it has, and what changed since is told by it.
func todoAsOf(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// siteTodoEmail is todos.email in effect for the site, which judges a to-do with no page.
func (s *server) siteTodoEmail(c *call) map[string]any {
	by := todos.EmailOffBy(c.r.Context(), s.settings, store.DefaultTenantID)
	return emailFields(map[string]any{}, by)
}

func withFields(m, extra map[string]any) map[string]any {
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// emailFields adds emailAllowed, and emailOffBy when it is false, to an answer.
func emailFields(m map[string]any, by string) map[string]any {
	m["emailAllowed"] = by == ""
	if by != "" {
		m["emailOffBy"] = by
	}
	return m
}

// todoTenantFilter is the organisation a list is limited to: the one asked for, which must be one the session can enter
// (the personal home, or one the person is an active member of whose gate is open to this session), and the one the
// session is limited to by its single sign-on. ok is false when it answered 404 not_found, the answer for an
// organisation that is none of the person's as for one that does not exist (the same as for an unreadable space); empty
// says that the two limits differ, so that nothing can be listed.
func (s *server) todoTenantFilter(c *call, asked string) (tenant string, empty, ok bool) {
	only := scopedTenant(c)
	switch {
	case only != "" && asked != "" && asked != only:
		return "", true, true
	case only != "":
		return only, false, true
	case asked == "" || asked == store.DefaultTenantID:
		return asked, false, true
	}
	if m, member := c.p.Access.Members[asked]; !member || m.State != authz.MemberActive || s.closed(c, asked) {
		writeError(c.w, http.StatusNotFound, "not_found", "No such organization.")
		return "", false, false
	}
	return asked, false, true
}

// todosDue is GET /api/todos/due.
func (s *server) todosDue(c *call) {
	before, err := time.Parse(time.RFC3339, c.r.URL.Query().Get("before"))
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Before is a time in RFC 3339.")
		return
	}
	// The count is of what the list shows as open and readable: a row whose space the person can no longer read (or
	// cannot enter in this session) is not counted. At most TodoDueMax are read.
	tenant, empty, _ := s.todoTenantFilter(c, "")
	n := 0
	if !empty {
		rows, err := store.DueTodosOf(c.r.Context(), s.opt.Store.Q(), c.user().ID, before, tenant, store.TodoDueMax)
		if err != nil {
			s.todoFail(c, err)
			return
		}
		for _, v := range s.todoViews(c, rows) {
			if v.Access == "ok" || v.Access == "gone" {
				n++
			}
		}
	}
	writeJSON(c.w, http.StatusOK, map[string]int{"count": n})
}

// todoReq is the body of a change. A field that is absent is not changed; RemindAt may be null (no reminder).
type todoReq struct {
	Title    *string         `json:"title"`
	RemindAt json.RawMessage `json:"remindAt"`
	TZ       *string         `json:"tz"`
	Email    *bool           `json:"email"`
	Done     *bool           `json:"done"`
	Rev      *int64          `json:"rev"`
	Repeat   json.RawMessage `json:"repeat"`
	// Passed says that the time is known to have passed: an earlier state is put back, and does not fire.
	Passed bool `json:"passed"`
	// RRule is refused: a rule is given as Repeat.
	RRule json.RawMessage `json:"rrule"`
}

func (s *server) readTodoReq(c *call) (todoReq, bool) {
	var req todoReq
	ok := s.readTodoBody(c, &req, &req)
	return req, ok
}

// readTodoBody reads a body into v, which holds req.
func (s *server) readTodoBody(c *call, v any, req *todoReq) bool {
	if !s.readJSONMax(c.w, c.r, v, false, todoBodyLimit) {
		return false
	}
	if len(req.RRule) > 0 {
		writeError(c.w, http.StatusBadRequest, "invalid", "A rule is given as repeat.")
		return false
	}
	return true
}

// validTodoTitle says whether a title is one line of at most TodoMaxTitle characters (after trimming).
func validTodoTitle(t string) bool {
	return utf8.ValidString(t) && utf8.RuneCountInString(t) <= store.TodoMaxTitle && !strings.ContainsFunc(t, unicode.IsControl)
}

// remindAtOf reads a body's remindAt: set is false when it is absent; at is zero for null.
func remindAtOf(raw json.RawMessage) (at time.Time, set bool, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return time.Time{}, false, nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return time.Time{}, true, nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return time.Time{}, true, errors.New("remindAt is a time in RFC 3339, or null.")
	}
	t, err := time.Parse(time.RFC3339, str)
	if err != nil {
		return time.Time{}, true, errors.New("remindAt is a time in RFC 3339 with an offset, or null.")
	}
	return t, true, nil
}

// applyTodoReq makes the row that results from a change to cur (whose fields are all the row's now): it validates the
// body (an error is for a 400) and keeps the row's next firing true to its time and its state: a time set (or one that is
// not done and in the future again) fires at that minute; done and no time fire nothing; setting a time on a done row
// reopens it. One that repeats goes on to its next time when it is finished, and while it is overdue it fires at the later
// times of its rule. A to-do with no page has a title.
func (s *server) applyTodoReq(req todoReq, cur store.Todo, now time.Time) (store.Todo, error) {
	next := cur
	next.Updated = now
	if req.Title != nil {
		t := strings.TrimSpace(*req.Title)
		if !validTodoTitle(t) {
			return cur, errors.New("A title is at most 200 characters on one line.")
		}
		next.Title = t
	}
	if !next.HasPage() && next.Title == "" {
		return cur, errors.New("A to-do with no page has a title of 1 to 200 characters.")
	}
	at, set, err := remindAtOf(req.RemindAt)
	if err != nil {
		return cur, err
	}
	if req.TZ != nil {
		if !validZone(*req.TZ) {
			return cur, errors.New("tz is an IANA time zone, such as Europe/Paris.")
		}
		next.TZ = *req.TZ
	}
	reopen := false
	switch {
	case set && at.IsZero():
		next.RemindAt, next.NextFire, next.MailAt, next.RRule = time.Time{}, time.Time{}, time.Time{}, ""
	case set:
		if req.TZ == nil || *req.TZ == "" {
			return cur, errors.New("tz is required with remindAt.")
		}
		from := now.Add(-time.Minute)
		if req.Passed {
			from = now.AddDate(-todoMaxAheadYears, 0, 0)
		}
		if at.Before(from) || at.After(now.AddDate(todoMaxAheadYears, 0, 0)) {
			return cur, errors.New("remindAt is from one minute ago to five years ahead.")
		}
		next.RemindAt = at.UTC().Truncate(time.Minute)
		next.NextFire, next.MailAt = next.RemindAt, time.Time{} // a new time takes a pending email of the old one away
		if req.Passed && next.RemindAt.Before(now) {
			next.NextFire = time.Time{}
		}
		reopen = true
	}
	zone := todos.Zone(next.TZ)
	if set && len(req.Repeat) == 0 {
		// A time alone is for this one time of the rule.
		next.RRule = repeat.Stored(repeat.Parse(next.RRule).Move(todos.Zone(cur.TZ), cur.RemindAt, zone, next.RemindAt))
	}
	if len(req.Repeat) > 0 {
		rule, err := repeat.Read(req.Repeat, next.RemindAt, zone, req.Passed)
		if err != nil {
			return cur, err
		}
		next.RRule = repeat.Stored(rule)
	}
	rule := repeat.Parse(next.RRule)
	if req.Email != nil {
		if *req.Email {
			next.Channels |= store.TodoChannelEmail
		} else {
			next.Channels &^= store.TodoChannelEmail
		}
	}
	switch {
	case req.Done != nil && *req.Done:
		next.DoneAt, next.NextFire, next.MailAt = now, time.Time{}, time.Time{}
		if onward, at, ok := rule.Finish(zone, next.RemindAt, now); ok && cur.DoneAt.IsZero() {
			rule = onward
			next.DoneAt, next.RemindAt, next.RRule = time.Time{}, at.UTC(), repeat.Stored(rule)
			next.NextFire = next.RemindAt
		}
	case req.Done != nil && !*req.Done, reopen && !cur.DoneAt.IsZero() && req.Done == nil:
		next.DoneAt = time.Time{}
		if !set && !next.RemindAt.IsZero() && next.RemindAt.After(now) {
			// Reopened with its time still ahead: it fires then (its earlier firing was before it was done, or never was).
			next.NextFire = next.RemindAt
		}
	}
	if (set || req.TZ != nil || len(req.Repeat) > 0 || req.Done != nil) && !next.NextFire.Equal(next.RemindAt) {
		// Its own time has fired, or does not: what is left is the later times of the rule.
		at, _ := rule.After(zone, next.RemindAt, now)
		next.NextFire = at.UTC()
	}
	if !next.DoneAt.IsZero() {
		next.NextFire = time.Time{}
	}
	return next, nil
}

func validZone(tz string) bool {
	if tz == "" || tz == "Local" || len(tz) > 64 {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

// createTodo is POST /api/todos: a to-do with no page, made once for the id the device gave it. One that is there already is
// 200 with it as it is now, and nothing more: no write, no limit, no wake.
func (s *server) createTodo(c *call) {
	if scopedTenant(c) != "" {
		// Unreachable (the route is not one a limited session may use); kept so that a change there cannot make a row nobody sees.
		todoNotFound(c)
		return
	}
	var body struct {
		todoReq
		// ID is the id the person's device gave the to-do, so that it can send it again after a lost answer.
		ID *string `json:"id"`
	}
	if !s.readTodoBody(c, &body, &body.todoReq) {
		return
	}
	req, now := body.todoReq, s.now().UTC().Truncate(time.Millisecond)
	id := store.NewTodoID(now)
	if body.ID != nil {
		id = *body.ID
		// One that is there is answered before anything is judged: its time may have passed since it was first sent.
		if cur, err := store.GetTodo(c.r.Context(), s.opt.Store.Q(), c.user().ID, id); err == nil {
			writeJSON(c.w, http.StatusOK, s.todoViews(c, []store.Todo{cur})[0])
			return
		} else if !errors.Is(err, store.ErrNotFound) {
			s.todoFail(c, err)
			return
		}
	}
	if !s.todoGate(c) {
		return
	}
	if !store.ValidTodoID(id) {
		s.todoFail(c, store.ErrTodoID)
		return
	}
	if req.Rev != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "A new to-do has no revision.")
		return
	}
	row := store.Todo{ID: id, UserID: c.user().ID, Channels: store.TodoChannelApp | store.TodoChannelEmail, Rev: 1, Created: now, Updated: now}
	if req.Title == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "A to-do has a title of 1 to 200 characters.")
		return
	}
	next, err := s.applyTodoReq(req, row, now)
	if err != nil {
		writeError(c.w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	saved, made, err := store.AddTodo(c.r.Context(), s.opt.Store.Q(), next)
	if err != nil {
		s.todoFail(c, err)
		return
	}
	status := http.StatusOK
	if made {
		status = http.StatusCreated
		s.opt.Todos.Wake(saved.NextFire)
	}
	writeJSON(c.w, status, s.todoViews(c, []store.Todo{saved})[0])
}

// changeTodo applies a body to a row that is read again until the change is made against the row as it is: with a rev
// in the body, a row at another revision is 409 todo_changed; without one the last write wins. next is the row as it
// was saved; false when it answered an error.
func (s *server) changeTodo(c *call, read func() (store.Todo, error), req todoReq) (store.Todo, bool) {
	ctx := c.r.Context()
	for range 4 {
		cur, err := read()
		if err != nil {
			s.todoFail(c, err)
			return store.Todo{}, false
		}
		if req.Rev != nil && *req.Rev != cur.Rev {
			s.todoChanged(c, cur)
			return store.Todo{}, false
		}
		next, err := s.applyTodoReq(req, cur, s.now().UTC().Truncate(time.Millisecond))
		if err != nil {
			writeError(c.w, http.StatusBadRequest, "invalid", err.Error())
			return store.Todo{}, false
		}
		saved, err := store.SaveTodo(ctx, s.opt.Store.Q(), cur, next)
		if errors.Is(err, store.ErrTodoChanged) {
			if req.Rev != nil {
				if now, gerr := read(); gerr == nil {
					s.todoChanged(c, now)
					return store.Todo{}, false
				}
			}
			continue
		}
		if err != nil {
			s.todoFail(c, err)
			return store.Todo{}, false
		}
		s.opt.Todos.Wake(saved.NextFire)
		return saved, true
	}
	writeError(c.w, http.StatusConflict, "todo_changed", "This to-do keeps changing; try again.")
	return store.Todo{}, false
}

// patchTodo is PATCH /api/todos/{id}.
func (s *server) patchTodo(c *call) {
	if !s.todoGate(c) {
		return
	}
	req, ok := s.readTodoReq(c)
	if !ok {
		return
	}
	id, user := c.r.PathValue("id"), c.user().ID
	read := func() (store.Todo, error) {
		r, err := store.GetTodo(c.r.Context(), s.opt.Store.Q(), user, id)
		if err == nil && !s.todoInScope(c, r) {
			return store.Todo{}, store.ErrNotFound
		}
		return r, err
	}
	saved, ok := s.changeTodo(c, read, req)
	if !ok {
		return
	}
	writeJSON(c.w, http.StatusOK, s.todoViews(c, []store.Todo{saved})[0])
}

// deleteTodo is DELETE /api/todos/{id}.
func (s *server) deleteTodo(c *call) {
	if !s.todoGate(c) {
		return
	}
	id, user := c.r.PathValue("id"), c.user().ID
	r, err := store.GetTodo(c.r.Context(), s.opt.Store.Q(), user, id)
	if err == nil && !s.todoInScope(c, r) {
		err = store.ErrNotFound
	}
	if err == nil {
		err = store.DeleteTodo(c.r.Context(), s.opt.Store.Q(), user, id)
	}
	if err != nil {
		s.todoFail(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}

// todosEmail is POST /api/todos/email.
func (s *server) todosEmail(c *call) {
	if !s.todoGate(c) {
		return
	}
	var req struct {
		Email *bool `json:"email"`
	}
	if !s.readJSONMax(c.w, c.r, &req, false, todoBodyLimit) {
		return
	}
	if req.Email == nil {
		writeError(c.w, http.StatusBadRequest, "invalid", "Email is true or false.")
		return
	}
	n, err := store.SetTodosEmail(c.r.Context(), s.opt.Store.Q(), c.user().ID, *req.Email, s.now().UTC())
	if err != nil {
		s.todoFail(c, err)
		return
	}
	writeJSON(c.w, http.StatusOK, map[string]int64{"changed": n})
}

// pageTodoPage reads the page the route names from the index of the space the route opened: false (and 404) when the
// space's index has no such page.
func (s *server) pageTodoTitle(c *call, page string) (title string, ok bool) {
	sum, found, err := c.sp.Space.PageSummary(page)
	if err != nil {
		s.fail(c.w, err)
		return "", false
	}
	if !found {
		writeError(c.w, http.StatusNotFound, "not_found", "No such page.")
		return "", false
	}
	if title = sum.Title; title == "" {
		title = sum.Label
	}
	return title, true
}

// getPageTodo is GET /api/spaces/{space}/pages/{id}/todo.
func (s *server) getPageTodo(c *call) {
	row, err := store.GetPageTodo(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.sp.Info.ID, c.r.PathValue("id"))
	// emailAllowed is asked of the page's organisation also when there is no to-do yet, so that the picker knows.
	by := todos.EmailOffBy(c.r.Context(), s.settings, c.sp.Info.TenantID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(c.w, http.StatusOK, emailFields(map[string]any{"todo": nil}, by))
		return
	}
	if err != nil {
		s.todoFail(c, err)
		return
	}
	writeJSON(c.w, http.StatusOK, emailFields(map[string]any{"todo": s.todoViews(c, []store.Todo{row})[0]}, by))
}

// putPageTodo is PUT /api/spaces/{space}/pages/{id}/todo: the caller's to-do on the page, made or changed.
func (s *server) putPageTodo(c *call) {
	if !s.todoGate(c) {
		return
	}
	req, ok := s.readTodoReq(c)
	if !ok {
		return
	}
	space, page, user := c.sp.Info.ID, c.r.PathValue("id"), c.user().ID
	ctx := c.r.Context()
	title, ok := s.pageTodoTitle(c, page)
	if !ok {
		return
	}
	read := func() (store.Todo, error) { return store.GetPageTodo(ctx, s.opt.Store.Q(), user, space, page) }
	for range 3 {
		_, err := read()
		if err == nil {
			saved, ok := s.changeTodo(c, read, req)
			if ok {
				writeJSON(c.w, http.StatusOK, s.todoViews(c, []store.Todo{saved})[0])
			}
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			s.todoFail(c, err)
			return
		}
		if req.Rev != nil {
			// A revision of a row that is not there.
			todoNotFound(c)
			return
		}
		now := s.now().UTC().Truncate(time.Millisecond)
		row := store.Todo{ID: store.NewTodoID(now), UserID: user, SpaceID: space, PageID: page, PageTitle: title, Channels: store.TodoChannelApp | store.TodoChannelEmail, Rev: 1, Created: now, Updated: now}
		next, err := s.applyTodoReq(req, row, now)
		if err != nil {
			writeError(c.w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		switch err := store.InsertTodo(ctx, s.opt.Store.Q(), next); {
		case err == nil:
			s.opt.Todos.Wake(next.NextFire)
			writeJSON(c.w, http.StatusOK, s.todoViews(c, []store.Todo{next})[0])
			return
		case errors.Is(err, store.ErrTodoExists):
			continue // made meanwhile: change that one
		default:
			s.todoFail(c, err)
			return
		}
	}
	writeError(c.w, http.StatusConflict, "todo_changed", "This to-do keeps changing; try again.")
}

// deletePageTodo is DELETE /api/spaces/{space}/pages/{id}/todo.
func (s *server) deletePageTodo(c *call) {
	if !s.todoGate(c) {
		return
	}
	if err := store.DeletePageTodo(c.r.Context(), s.opt.Store.Q(), c.user().ID, c.sp.Info.ID, c.r.PathValue("id")); err != nil {
		s.todoFail(c, err)
		return
	}
	c.w.WriteHeader(http.StatusNoContent)
}
