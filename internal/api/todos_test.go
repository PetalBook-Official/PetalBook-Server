package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/todos/todostest"
	"petalbook.app/server/internal/store"
)

// To-dos with reminders (Core's docs/api.md, "To-dos"): a person's own list; nobody else's, no token, no view as, no scope.

func todoAt(a *acc, d time.Duration) string { return a.clock.Now().Add(d).UTC().Format(time.RFC3339) }

func todoItems(r result) []map[string]any {
	var out []map[string]any
	for _, it := range r.body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func TestTodosAreMadeListedChangedAndDeleted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		// Email is on unless the body says otherwise.
		first := c.do("POST", "/api/todos", map[string]any{"title": "  Pay the water bill  ", "remindAt": todoAt(a, time.Hour), "tz": "Europe/Paris"}).want(t, 201, "").body
		if first["title"] != "Pay the water bill" || first["email"] != true || first["emailAllowed"] != true || first["space"] != nil || first["page"] != nil ||
			first["access"] != "ok" || first["repeat"] != nil || first["done"] != nil || first["late"] != false || first["rev"] != float64(1) || first["tz"] != "Europe/Paris" {
			t.Fatalf("%v", first)
		}
		second := c.do("POST", "/api/todos", map[string]any{"title": "No time", "email": false}).want(t, 201, "").body
		if second["email"] != false || second["remindAt"] != nil {
			t.Fatalf("%v", second)
		}
		if r := c.do("GET", "/api/todos", nil).want(t, 200, ""); r.body["emailAllowed"] != true {
			t.Fatalf("the list says whether email may leave for a to-do with no page: %s", r.raw)
		}
		l := todoItems(c.do("GET", "/api/todos", nil).want(t, 200, ""))
		if len(l) != 2 || l[0]["id"] != first["id"] || l[1]["id"] != second["id"] {
			t.Fatalf("a reminder comes before one with no time: %v", l)
		}
		id := first["id"].(string)
		// A change with the revision it was read at; a second one with the same revision is refused with the row as it is.
		p := c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "Pay it", "rev": 1}).want(t, 200, "").body
		if p["title"] != "Pay it" || p["rev"] != float64(2) {
			t.Fatalf("%v", p)
		}
		r := c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "Other", "rev": 1}).want(t, 409, "todo_changed")
		if cur := r.body["todo"].(map[string]any); cur["title"] != "Pay it" || cur["rev"] != float64(2) {
			t.Fatalf("%v", r.body)
		}
		// Done moves it to the done list and stops its reminder; the count of what is due ignores it.
		before := "/api/todos/due?before=" + todoAt(a, 2*time.Hour)
		if n := c.do("GET", before, nil).want(t, 200, "").body["count"]; n != float64(1) {
			t.Fatalf("%v", n)
		}
		c.do("PATCH", "/api/todos/"+id, map[string]any{"done": true}).want(t, 200, "")
		if n := c.do("GET", before, nil).want(t, 200, "").body["count"]; n != float64(0) {
			t.Fatalf("%v", n)
		}
		if d := todoItems(c.do("GET", "/api/todos?state=done", nil).want(t, 200, "")); len(d) != 1 || d[0]["done"] == nil {
			t.Fatalf("%v", d)
		}
		if o := todoItems(c.do("GET", "/api/todos", nil).want(t, 200, "")); len(o) != 1 {
			t.Fatalf("%v", o)
		}
		c.do("DELETE", "/api/todos/"+id, nil).want(t, 204, "")
		c.do("DELETE", "/api/todos/"+id, nil).want(t, 404, "not_found")
		c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "x"}).want(t, 404, "not_found")
		// The email switch changes every row of the person.
		if n := c.do("POST", "/api/todos/email", map[string]any{"email": true}).want(t, 200, "").body["changed"]; n != float64(1) {
			t.Fatalf("%v", n)
		}
	})
}

func TestATodoIsMadeOnceForTheIDTheDeviceGaveIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		me := mustUserID(t, a, "kazuha")
		const id = "0199aabbccdd000001"
		body := map[string]any{"id": id, "title": "Water", "remindAt": todoAt(a, time.Hour), "tz": "UTC"}
		if r := c.do("POST", "/api/todos", body).want(t, 201, ""); r.body["id"] != id {
			t.Fatalf("%s", r.raw)
		}
		c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "Changed elsewhere", "rev": 1}).want(t, 200, "")
		// Sent again when its time has passed and the list is full: it is there, as it is now.
		for i := 1; i < store.TodoMaxOpen; i++ {
			now := a.clock.Now()
			if err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: fmt.Sprintf("FILL%06d", i), UserID: me, Title: "t", Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		a.clock.Advance(3 * time.Hour)
		// Nor does it count as a change.
		for range 125 {
			if r := c.do("POST", "/api/todos", body).want(t, 200, ""); r.body["title"] != "Changed elsewhere" || r.body["rev"] != float64(2) {
				t.Fatalf("%s", r.raw)
			}
		}
		c.do("POST", "/api/todos", map[string]any{"title": "one too many"}).want(t, 409, "todos_full")
		// Deleted, it can be made again under its id.
		c.do("DELETE", "/api/todos/"+id, nil).want(t, 204, "")
		c.do("POST", "/api/todos", map[string]any{"id": id, "title": "Water"}).want(t, 201, "")
		// Another person's id gets the answer of one that is none, and tells nothing of the to-do.
		other := a.addUser("mika", pw, "member")
		taken := other.do("POST", "/api/todos", map[string]any{"id": id, "title": "x"}).want(t, 400, "invalid")
		none := other.do("POST", "/api/todos", map[string]any{"id": "X", "title": "x"}).want(t, 400, "invalid")
		if taken.body["message"] != none.body["message"] {
			t.Fatalf("%s %s", taken.raw, none.raw)
		}
	})
}

func TestTodosRefuseWhatIsNotATodo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		bad := []map[string]any{
			{}, {"title": ""}, {"title": "   "}, {"title": strings.Repeat("a", 201)}, {"title": "two\nlines"},
			{"title": "x", "remindAt": todoAt(a, time.Hour)},                       // no tz
			{"title": "x", "remindAt": todoAt(a, time.Hour), "tz": "Mars/Olympus"}, // no such zone
			{"title": "x", "remindAt": "tomorrow", "tz": "UTC"},                    // not a time
			{"title": "x", "remindAt": todoAt(a, -time.Hour), "tz": "UTC"},         // in the past
			{"title": "x", "remindAt": todoAt(a, 6*365*24*time.Hour), "tz": "UTC"}, // beyond five years
			{"title": "x", "repeat": map[string]any{"unit": "day", "every": 1}},    // no time
			{"title": "x", "rrule": "FREQ=DAILY"},                                  // given as repeat
			{"title": "x", "rev": 1},                                               // not for a new one
		}
		for i, b := range bad {
			if r := c.do("POST", "/api/todos", b); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("case %d %v: %d %s", i, b, r.code, r.raw)
			}
		}
		c.do("GET", "/api/todos?state=sometimes", nil).want(t, 400, "invalid")
		c.do("GET", "/api/todos?limit=0", nil).want(t, 400, "invalid")
		c.do("GET", "/api/todos?cursor=zzz", nil).want(t, 400, "invalid")
		c.do("GET", "/api/todos/due", nil).want(t, 400, "invalid")
		c.do("POST", "/api/todos/email", map[string]any{}).want(t, 400, "invalid")
		// A minute that has just gone by is still allowed, and its time is cut to the minute.
		r := c.do("POST", "/api/todos", map[string]any{"title": "x", "remindAt": a.clock.Now().Add(-30 * time.Second).Format(time.RFC3339), "tz": "UTC"}).want(t, 201, "")
		if r.body["remindAt"] == nil {
			t.Fatal(r.raw)
		}
	})
}

func TestTodosAreFullAtTheOpenLimit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		me := mustUserID(t, a, "kazuha")
		for i := 0; i < store.TodoMaxOpen; i++ {
			now := a.clock.Now()
			err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: fmt.Sprintf("FILL%06d", i), UserID: me, Title: "t", Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: now, Updated: now})
			if err != nil {
				t.Fatal(err)
			}
		}
		r := c.do("POST", "/api/todos", map[string]any{"title": "one too many"}).want(t, 409, "todos_full")
		if r.body["limit"] != float64(store.TodoMaxOpen) {
			t.Fatalf("%s", r.raw)
		}
	})
}

func TestTodosOfAPageAreThePersonsOwnAndReadable(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		other := a.addUser("mika", pw, "member")
		sid := c.personalSpace()
		page := addPage(t, c, sid, "Water bill", "body")
		path := "/api/spaces/" + sid + "/pages/" + page + "/todo"
		// The picker learns whether email may leave before the first to-do is made.
		if r := c.do("GET", path, nil).want(t, 200, ""); r.body["todo"] != nil || r.body["emailAllowed"] != true {
			t.Fatalf("%s", r.raw)
		}
		// A body with no title and no email choice: the page's own title, email on.
		put := c.do("PUT", path, map[string]any{"remindAt": todoAt(a, time.Hour), "tz": "Asia/Shanghai"}).want(t, 200, "").body
		if put["email"] != true || put["pageTitle"] != "Water bill" || put["page"] != page || put["access"] != "ok" || put["space"].(map[string]any)["id"] != sid {
			t.Fatalf("%v", put)
		}
		// A second PUT changes that one rather than making another.
		again := c.do("PUT", path, map[string]any{"email": false, "rev": put["rev"]}).want(t, 200, "").body
		if again["id"] != put["id"] || again["email"] != false || again["rev"] != float64(2) {
			t.Fatalf("%v", again)
		}
		c.do("PUT", path, map[string]any{"email": true, "rev": 1}).want(t, 409, "todo_changed")
		if g := c.do("GET", path, nil).want(t, 200, "").body["todo"].(map[string]any); g["id"] != put["id"] {
			t.Fatalf("%v", g)
		}
		if n := len(todoItems(c.do("GET", "/api/todos", nil).want(t, 200, ""))); n != 1 {
			t.Fatalf("%d", n)
		}
		// Another person cannot read the space, so cannot name its page: the same answer as for a missing one.
		other.do("GET", path, nil).want(t, 404, "not_found")
		other.do("PUT", path, map[string]any{}, "Content-Type", "application/json").want(t, 404, "not_found")
		other.do("DELETE", path, nil).want(t, 404, "not_found")
		c.do("GET", "/api/spaces/"+sid+"/pages/"+fakeID+"/todo", nil).want(t, 200, "")
		c.do("PUT", "/api/spaces/"+sid+"/pages/"+fakeID+"/todo", map[string]any{}).want(t, 404, "not_found")
		// Neither lists nor changes the other's rows by id.
		other.do("PATCH", "/api/todos/"+put["id"].(string), map[string]any{"title": "mine"}).want(t, 404, "not_found")
		other.do("DELETE", "/api/todos/"+put["id"].(string), nil).want(t, 404, "not_found")
		if n := len(todoItems(other.do("GET", "/api/todos", nil).want(t, 200, ""))); n != 0 {
			t.Fatalf("%d", n)
		}
		c.do("DELETE", path, nil).want(t, 204, "")
		c.do("DELETE", path, nil).want(t, 404, "not_found")
		// A to-do of a page keeps its page when its title is changed to an empty one: the page's is shown.
	})
}

func TestTodosAreOnlyForTheSignedInPersonNotATokenAViewOrAScope(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sid := f.root.personalSpace()
		page := addPage(t, f.root, sid, "P", "b")
		pageTodo := "/api/spaces/" + sid + "/pages/" + page + "/todo"
		secret := f.root.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "write", "spaces": []string{sid}}).want(t, 201, "").body["secret"].(string)
		bearer := a.newClient("")
		for _, rt := range [][2]string{{"GET", "/api/todos"}, {"POST", "/api/todos"}, {"GET", "/api/todos/due?before=2030-01-01T00:00:00Z"}, {"POST", "/api/todos/email"},
			{"PATCH", "/api/todos/x"}, {"DELETE", "/api/todos/x"}, {"GET", pageTodo}, {"PUT", pageTodo}, {"DELETE", pageTodo}} {
			bearer.do(rt[0], rt[1], map[string]any{}, "Authorization", "Bearer "+secret).want(t, 403, "token_scope")
			f.root.do(rt[0], rt[1], map[string]any{}, "PetalBook-Scope", "tenant:"+f.tenB).want(t, 400, "invalid")
			a.newClient("").do(rt[0], rt[1], map[string]any{}).want(t, 401, "")
		}
		// A view as another person is read only: the reads are the viewer's own, the changes are refused.
		for _, rt := range [][2]string{{"POST", "/api/todos"}, {"POST", "/api/todos/email"}, {"PATCH", "/api/todos/x"}, {"DELETE", "/api/todos/x"}, {"PUT", pageTodo}, {"DELETE", pageTodo}} {
			f.root.do(rt[0], rt[1], map[string]any{}, "PetalBook-View-As", "x").want(t, 403, "view_as_read_only")
		}
	})
}

func TestTodoChangesAreHeldTo120AMinute(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		id := c.do("POST", "/api/todos", map[string]any{"title": "x"}).want(t, 201, "").body["id"].(string)
		limited := 0
		for i := 0; i < 130; i++ {
			r := c.do("PATCH", "/api/todos/"+id, map[string]any{"title": fmt.Sprint("n", i)})
			if r.code == 429 {
				limited++
				if r.body["error"] != "rate_limited" || r.resp.Header.Get("Retry-After") == "" {
					t.Fatalf("%s", r.raw)
				}
			}
		}
		if limited < 5 || limited > 15 {
			t.Fatalf("%d refused", limited)
		}
		// Reading is not counted.
		c.do("GET", "/api/todos", nil).want(t, 200, "")
		a.clock.Advance(time.Minute)
		c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "again"}).want(t, 200, "")
	})
}

func TestTodosOfAPageTheSpaceNoLongerLetsThePersonReadAreShownLostAndKept(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		sid := f.memB.personalSpace()
		page := addPage(t, f.memB, sid, "Plan", "b")
		path := "/api/spaces/" + sid + "/pages/" + page + "/todo"
		made := f.memB.do("PUT", path, map[string]any{}).want(t, 200, "").body
		// The space's own organisation: the person's personal space is theirs alone. A to-do of another's space they
		// lose access to is made by a row of the store that names it.
		other := f.admB
		spB := other.personalSpace()
		now := a.clock.Now()
		if err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: "LOSTROW001", UserID: mustUserID(t, a, "mem-b"), SpaceID: spB, PageID: "P1", PageTitle: "Secret", Title: "", Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		items := todoItems(f.memB.do("GET", "/api/todos", nil).want(t, 200, ""))
		var lost map[string]any
		for _, it := range items {
			if it["id"] == "LOSTROW001" {
				lost = it
			}
		}
		if lost == nil || lost["access"] != "lost" || lost["space"] != nil || lost["page"] != nil || lost["pageTitle"] != nil || strings.Contains(fmt.Sprint(lost), "Secret") {
			t.Fatalf("%v", items)
		}
		row, err := store.GetTodo(context.Background(), a.st.Q(), mustUserID(t, a, "mem-b"), "LOSTROW001")
		if err != nil || row.LostAt.IsZero() {
			t.Fatalf("%+v %v", row, err)
		}
		_ = made
		// It can still be deleted (a lost row is the person's to clear).
		f.memB.do("DELETE", "/api/todos/LOSTROW001", nil).want(t, 204, "")
	})
}

func TestTodosOfASessionForOneOrganisationAreThatOrganisationsAndNoPageIsNone(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		now := a.clock.Now()
		if err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: "NOPAGE0001", UserID: vera, Title: "mine", Channels: store.TodoChannelApp, TZ: "UTC", Rev: 1, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		whole := f.signInAs(t, "vera")
		if n := len(todoItems(whole.do("GET", "/api/todos", nil).want(t, 200, ""))); n != 1 {
			t.Fatalf("a whole session lists %d", n)
		}
		c := a.newClient("")
		idp.signIn2(t, c, "acme-sso", "vera", nil)
		c.do("POST", "/api/todos", map[string]any{"title": "x"}).want(t, 403, "session_scoped")
		c.do("POST", "/api/todos/email", map[string]any{"email": true}).want(t, 403, "session_scoped")
		// The list and the count show no to-do without a page, and none by id either.
		if n := len(todoItems(c.do("GET", "/api/todos", nil).want(t, 200, ""))); n != 0 {
			t.Fatalf("%d", n)
		}
		if n := c.do("GET", "/api/todos/due?before=2030-01-01T00:00:00Z", nil).want(t, 200, "").body["count"]; n != float64(0) {
			t.Fatalf("%v", n)
		}
		c.do("PATCH", "/api/todos/NOPAGE0001", map[string]any{"title": "x"}).want(t, 404, "not_found")
		c.do("DELETE", "/api/todos/NOPAGE0001", nil).want(t, 404, "not_found")
		if n := len(todoItems(c.do("GET", "/api/todos?tenant="+f.tenC, nil).want(t, 200, ""))); n != 0 {
			t.Fatalf("%d", n)
		}
	})
}

func TestEmailOffByNamesWhoTurnedEmailOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		c := f.memB
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		page := addPage(t, c, sid, "Plan", "b")
		path := "/api/spaces/" + sid + "/pages/" + page + "/todo"
		mine := c.do("POST", "/api/todos", map[string]any{"title": "x"}).want(t, 201, "").body
		paged := c.do("PUT", path, map[string]any{}).want(t, 200, "").body
		// On: no emailOffBy anywhere.
		for name, v := range map[string]map[string]any{"create": mine, "page": paged, "list": c.do("GET", "/api/todos", nil).want(t, 200, "").body, "get": c.do("GET", path, nil).want(t, 200, "").body} {
			if _, has := v["emailOffBy"]; has || v["emailAllowed"] != true {
				t.Errorf("%s: %v", name, v)
			}
		}
		// Off for the organisation: the page's to-do says so; the site's own (a to-do with no page) is still on.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/todos.email", map[string]any{"value": false}).want(t, 200, "")
		get := c.do("GET", path, nil).want(t, 200, "").body
		if get["emailAllowed"] != false || get["emailOffBy"] != "organization" || get["todo"].(map[string]any)["emailOffBy"] != "organization" {
			t.Fatalf("%v", get)
		}
		list := c.do("GET", "/api/todos", nil).want(t, 200, "").body
		if list["emailAllowed"] != true || list["emailOffBy"] != nil {
			t.Fatalf("%v", list)
		}
		for _, it := range list["items"].([]any) {
			m := it.(map[string]any)
			if m["space"] != nil && (m["emailAllowed"] != false || m["emailOffBy"] != "organization") || m["space"] == nil && m["emailOffBy"] != nil {
				t.Errorf("%v", m)
			}
		}
		// Off at the site: the site, whatever the organisation says.
		f.root.putSetting("todos.email", false).want(t, 200, "")
		get = c.do("GET", path, nil).want(t, 200, "").body
		list = c.do("GET", "/api/todos", nil).want(t, 200, "").body
		if get["emailOffBy"] != "site" || get["todo"].(map[string]any)["emailOffBy"] != "site" || list["emailAllowed"] != false || list["emailOffBy"] != "site" {
			t.Fatalf("%v\n%v", get, list)
		}
		for _, it := range list["items"].([]any) {
			if m := it.(map[string]any); m["emailOffBy"] != "site" {
				t.Errorf("%v", m)
			}
		}
	})
}

func TestTodoTenantFilterTakesOnlyOrganisationsThePersonCanEnterAndDueSkipsWhatIsUnreadable(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		c := f.memB
		c.do("GET", "/api/todos?tenant="+f.tenB, nil).want(t, 200, "")
		c.do("GET", "/api/todos?tenant="+store.DefaultTenantID, nil).want(t, 200, "")
		// Another person's organisation, and one that is none: the same answer.
		c.do("GET", "/api/todos?tenant="+f.tenA, nil).want(t, 404, "not_found")
		c.do("GET", "/api/todos?tenant="+fakeID, nil).want(t, 404, "not_found")
		// A to-do on a space the person cannot read is not counted as due.
		me := mustUserID(t, a, "mem-b")
		other := f.admB.personalSpace()
		now := a.clock.Now()
		if err := store.InsertTodo(context.Background(), a.st.Q(), store.Todo{ID: "UNREAD0001", UserID: me, SpaceID: other, PageID: "P1", Channels: store.TodoChannelApp, TZ: "UTC",
			RemindAt: now, NextFire: now, Rev: 1, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		c.do("POST", "/api/todos", map[string]any{"title": "mine", "remindAt": todoAt(a, time.Hour), "tz": "UTC"}).want(t, 201, "")
		if n := c.do("GET", "/api/todos/due?before="+todoAt(a, 2*time.Hour), nil).want(t, 200, "").body["count"]; n != float64(1) {
			t.Fatalf("%v", n)
		}
	})
}

// The requests a phone's engine answers too, with the same answers.
func TestTodosAnswerAsThoseOfADevice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		sid := c.do("POST", "/api/spaces", map[string]any{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		page := mkPage(t, c, sid, "Water bill", "x", nil)
		todostest.Run(t, todostest.Host{Space: sid, Page: page, Title: "Water bill", Now: a.clock.Now,
			Do: func(t *testing.T, method, path string, body any) (int, []byte) {
				r := c.do(method, path, body)
				return r.code, []byte(r.raw)
			}})
	})
}

func TestATodoThatRepeatsFiresAtItsNextTimeAfterEachChange(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		daily := map[string]any{"unit": "day", "every": 1}
		made := c.do("POST", "/api/todos", map[string]any{"title": "x", "remindAt": todoAt(a, time.Hour), "tz": "UTC", "repeat": daily}).want(t, 201, "").body
		id := made["id"].(string)
		at := func(d time.Duration) time.Time { return a.clock.Now().Add(d).UTC().Truncate(time.Minute) }
		row := func() store.Todo {
			t.Helper()
			r, err := store.GetTodo(context.Background(), a.st.Q(), c.do("GET", "/api/session", nil).body["user"].(map[string]any)["id"].(string), id)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		fires := func(what string, want time.Time) {
			t.Helper()
			if got := row(); !got.NextFire.Equal(want) {
				t.Fatalf("%s: fires %v, not %v", what, got.NextFire, want)
			}
		}
		first := at(time.Hour)
		fires("made", first)
		// Every change is one of `updated`, also of one that moves on.
		seen := row().Updated
		change := func(b map[string]any) map[string]any {
			t.Helper()
			a.clock.Advance(time.Second)
			got := c.do("PATCH", "/api/todos/"+id, b).want(t, 200, "").body
			if now := row().Updated; !now.After(seen) {
				t.Fatalf("%v leaves updated at %v", b, now)
			} else {
				seen = now
			}
			return got
		}
		change(map[string]any{"title": "y"})
		fires("another title", first)
		if got := change(map[string]any{"done": true}); got["done"] != nil {
			t.Fatalf("%v", got)
		}
		fires("finished", first.AddDate(0, 0, 1))
		// Unfinished past its time it is overdue, and the next time of the rule still fires.
		a.clock.Advance(26 * time.Hour)
		if ok, err := store.ClaimTodo(context.Background(), a.st.Q(), id, row().NextFire, a.clock.Now(), store.TodoClaim{Fired: true}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		change(map[string]any{"repeat": map[string]any{"unit": "day", "every": 2}})
		fires("another rule, overdue", first.AddDate(0, 0, 3))
		change(map[string]any{"repeat": nil})
		fires("no rule, overdue", time.Time{})
		// Put back with a time that has passed: that one does not fire.
		change(map[string]any{"remindAt": first.Format(time.RFC3339), "tz": "UTC", "passed": true, "repeat": daily})
		fires("put back", first.AddDate(0, 0, 2))
		change(map[string]any{"remindAt": first.Format(time.RFC3339), "tz": "UTC", "passed": true, "repeat": nil})
		fires("put back without a rule", time.Time{})
		// Moved to an earlier time and not finished then, it does not remind at the time it was moved from.
		own := at(48 * time.Hour)
		change(map[string]any{"remindAt": own.Format(time.RFC3339), "tz": "UTC", "repeat": daily})
		soon := at(time.Hour)
		change(map[string]any{"remindAt": soon.Format(time.RFC3339), "tz": "UTC"})
		fires("moved", soon)
		a.clock.Advance(2 * time.Hour)
		change(map[string]any{"repeat": map[string]any{"unit": "day", "every": 1, "from": own.Format("2006-01-02T15:04"), "moved": own.Format("2006-01-02T15:04")}, "remindAt": soon.Format(time.RFC3339), "tz": "UTC", "passed": true})
		fires("moved, overdue", own.AddDate(0, 0, 1))
		change(map[string]any{"done": true})
		fires("moved, finished", own.AddDate(0, 0, 1))
	})
}

func TestTheListSaysWhenItWasRead(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		c := a.setup("kazuha", pw)
		id := c.do("POST", "/api/todos", map[string]any{"title": "x"}).want(t, 201, "").body["id"].(string)
		a.clock.Advance(20 * time.Millisecond)
		now := a.clock.Now()
		asOf := c.do("GET", "/api/todos", nil).want(t, 200, "").body["asOf"]
		if at, err := time.Parse("2006-01-02T15:04:05.000Z", fmt.Sprint(asOf)); err != nil || !at.Equal(now.Truncate(time.Millisecond)) {
			t.Fatalf("%v, at %v", asOf, now)
		}
		a.clock.Advance(20 * time.Millisecond)
		c.do("PATCH", "/api/todos/"+id, map[string]any{"title": "y"}).want(t, 200, "")
		if next := fmt.Sprint(c.do("GET", "/api/todos?state=done", nil).want(t, 200, "").body["asOf"]); next <= fmt.Sprint(asOf) {
			t.Fatalf("%s after %s", next, asOf)
		}
	})
}
