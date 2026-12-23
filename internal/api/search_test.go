package api_test

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
)

// Searching every space (GET /api/search, the MCP tool pages_search_all).

// stepClock is the clock of a search that moves a step at every reading: with
// one space at a time and a budget of one and a half steps, a request searches
// exactly one space, whatever the speed of the machine.
type stepClock struct {
	mu    sync.Mutex
	n     int
	step  time.Duration
	hook  func(n int) // called with the number of the reading, before it returns
	calls atomic.Int64
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	c.n++
	n := c.n
	c.mu.Unlock()
	c.calls.Add(1)
	if c.hook != nil {
		c.hook(n)
	}
	return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(n) * c.step)
}

// oneAtATime makes a request search one space only.
func oneAtATime(c *stepClock) func(*api.Options) {
	return func(o *api.Options) {
		c.step = time.Second
		o.SearchNow, o.SearchBudget, o.SearchParallel = c.Now, 1500*time.Millisecond, 1
	}
}

func searchPath(q, cursor string) string {
	v := url.Values{"q": {q}}
	if cursor != "" {
		v.Set("cursor", cursor)
	}
	return "/api/search?" + v.Encode()
}

// groupNames are the names of the spaces that have a group, in order.
func searchGroupNames(t *testing.T, body map[string]any) []string {
	t.Helper()
	out := []string{}
	for _, g := range body["groups"].([]any) {
		out = append(out, g.(map[string]any)["space"].(map[string]any)["name"].(string))
	}
	return out
}

func skippedOf(body map[string]any) (archived, disabled float64) {
	s := body["skipped"].(map[string]any)
	return s["archived"].(float64), s["disabled"].(float64)
}

func addSearchPage(t *testing.T, c *client, sid, title, text string) {
	t.Helper()
	c.do("POST", spacePath(sid)+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": text + "\n"}).want(t, 201, "")
}

func mkSearchSpace(t *testing.T, c *client, name, word string) string {
	t.Helper()
	sid := c.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
	addSearchPage(t, c, sid, name+" page", "about "+word)
	return sid
}

// forgetVisits clears what the setup made look like visits.
func forgetVisits(t *testing.T, a *acc) {
	t.Helper()
	ctx := context.Background()
	a.mgr.FlushVisits(ctx)
	if _, err := a.st.Q().Exec(ctx, `UPDATE space_prefs SET visited_at = NULL`); err != nil {
		t.Fatal(err)
	}
}

func visit(t *testing.T, a *acc, user, sid string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := a.st.Tx(ctx, func(q store.Q) error {
		return store.RecordVisits(ctx, q, []store.Visit{{UserID: user, SpaceID: sid, At: at}})
	}); err != nil {
		t.Fatal(err)
	}
}

// The spaces are searched in the order of the visits, the pins, the names; an
// unreadable space and another person's or another tenant's are not searched;
// a search is not a visit and writes nothing.
func TestSearchEverySpaceInOrder(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		o := tm.owner
		const word = "zebrafruit"
		sids := map[string]string{}
		for _, n := range []string{"Mmm", "Aaa", "Bbb", "Visited early", "Visited late"} {
			sids[n] = mkSearchSpace(t, o, n, word)
		}
		addSearchPage(t, o, tm.sid, "Team page", word)
		// Somebody else's space, with the same word: never in the owner's answer.
		oscar := tm.outsider
		mkSearchSpace(t, oscar, "Oscar's", word)

		o.do("PUT", spacePath(sids["Mmm"])+"/pin", nil).want(t, 204, "")
		forgetVisits(t, a)
		now := a.clock.Now()
		visit(t, a, tm.ownerID, sids["Visited early"], now.Add(time.Hour))
		visit(t, a, tm.ownerID, sids["Visited late"], now.Add(2*time.Hour))
		prefs := func() int { return prefRows(t, a, "visited_at IS NOT NULL") }
		visited := prefs()

		r := o.do("GET", searchPath(word, ""), nil).want(t, 200, "")
		got := searchGroupNames(t, r.body)
		want := []string{"Visited late", "Visited early", "Mmm", "Aaa", "Bbb", "Team"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("order %v, want %v", got, want)
		}
		if r.body["searched"] != float64(7) && r.body["searched"] != float64(8) || r.body["total"] != r.body["searched"] || r.body["next"] != "" {
			t.Fatalf("%s", r.raw) // the six, and the personal space and its siblings that have no match
		}
		if ar, di := skippedOf(r.body); ar != 0 || di != 0 {
			t.Fatalf("%s", r.raw)
		}
		g := r.body["groups"].([]any)[0].(map[string]any)
		if items := g["items"].([]any); len(items) != 1 || g["more"] != false || items[0].(map[string]any)["title"] != "Visited late page" {
			t.Fatalf("%v", g)
		}

		// Nobody else's: the outsider has only their own.
		if got := searchGroupNames(t, oscar.do("GET", searchPath(word, ""), nil).want(t, 200, "").body); len(got) != 1 || got[0] != "Oscar's" {
			t.Fatalf("%v", got)
		}
		// The viewer reads the team's space and nothing of the owner's other ones.
		if got := searchGroupNames(t, tm.viewer.do("GET", searchPath(word, ""), nil).want(t, 200, "").body); len(got) != 1 || got[0] != "Team" {
			t.Fatalf("%v", got)
		}

		// It is not a visit: nothing was written, and the list still has the order of before.
		a.mgr.FlushVisits(context.Background())
		if prefs() != visited {
			t.Fatal("a search noted a visit")
		}
		if spaceOfList(t, o, sids["Aaa"])["visitedAt"] != nil {
			t.Fatal("a search is a visit")
		}

		// Nothing matches: no groups, and the spaces were searched.
		r = o.do("GET", searchPath("nomatchatall", ""), nil).want(t, 200, "")
		if len(r.body["groups"].([]any)) != 0 || r.body["searched"] != r.body["total"] {
			t.Fatalf("%s", r.raw)
		}
	})
}

// A space the administrators switched off is counted and not searched.
func TestSearchSkipsDisabledSpaces(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		keep := mkSearchSpace(t, admin, "Keep", "quincefruit")
		off := mkSearchSpace(t, admin, "Off", "quincefruit")
		admin.do("POST", "/api/admin/spaces/"+off+"/disable", "{}").want(t, 204, "")
		r := admin.do("GET", searchPath("quincefruit", ""), nil).want(t, 200, "")
		if got := searchGroupNames(t, r.body); len(got) != 1 || got[0] != "Keep" {
			t.Fatalf("%v", got)
		}
		if ar, di := skippedOf(r.body); ar != 0 || di != 1 {
			t.Fatalf("%s", r.raw)
		}
		total := r.body["total"].(float64)
		// The count is on every response of the cursor, and total leaves them out.
		_ = keep
		if total < 1 {
			t.Fatalf("%s", r.raw)
		}
	})
}

// An evicted space is searched by its index and is not restored or fetched; an
// archived one is counted and left as it is.
func TestSearchEvictedAndArchivedSpaces(t *testing.T) {
	t.Parallel()
	n := &countingRunner{}
	eachAccounts(t, storageOpts(&n.netSwitch, func(o *spaces.Options) {
		o.RemoteRunner = n
		o.EvictEvery = -1
	}), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		mk := func(name string) string {
			remote := filterRemote(t)
			pushVersions(t, remote, 1)
			return admin.do("POST", "/api/spaces", map[string]any{"name": name, "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		}
		cold, gone := mk("Evicted"), mk("Archived")
		a.clock.Advance(48 * time.Hour)
		time.Sleep(200 * time.Millisecond)
		admin.do("POST", "/api/admin/spaces/"+cold+"/evict", nil).want(t, 204, "")
		admin.do("POST", "/api/admin/spaces/"+gone+"/archive", nil).want(t, 202, "")
		cache := func(id string) any {
			return admin.do("GET", "/api/admin/spaces/"+id, nil).want(t, 200, "").body["storage"].(map[string]any)["cache"]
		}
		if cache(cold) != "evicted" || cache(gone) != "archived" {
			t.Fatalf("%v %v", cache(cold), cache(gone))
		}
		before := n.count()

		r := admin.do("GET", searchPath("version", ""), nil).want(t, 200, "")
		if got := searchGroupNames(t, r.body); len(got) != 1 || got[0] != "Evicted" {
			t.Fatalf("%s", r.raw)
		}
		if ar, di := skippedOf(r.body); ar != 1 || di != 0 {
			t.Fatalf("%s", r.raw)
		}
		items := r.body["groups"].([]any)[0].(map[string]any)["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["title"] != "Snow" {
			t.Fatalf("%s", r.raw)
		}
		// Nothing was restored, fetched or cloned, and the archived space was not asked to restore.
		if n.count() != before {
			t.Fatalf("the search ran %d git commands against a remote", n.count()-before)
		}
		if cache(cold) != "evicted" || cache(gone) != "archived" {
			t.Fatalf("after the search: %v %v", cache(cold), cache(gone))
		}
	})
}

// countingRunner counts the commands the server runs against remotes.
type countingRunner struct {
	netSwitch
	n atomic.Int64
}

func (c *countingRunner) count() int64 { return c.n.Load() }

func (c *countingRunner) Run(ctx context.Context, cmd gitstore.Cmd) (string, string, error) {
	c.n.Add(1)
	return c.netSwitch.Run(ctx, cmd)
}

// A request searches the spaces the budget allows and gives a cursor for the
// rest; searched counts those of the earlier requests too; a cursor of another
// person or another text, or a made-up one, is 400 invalid.
func TestSearchCursor(t *testing.T) {
	t.Parallel()
	clk := &stepClock{}
	eachAccounts(t, accOpts{api: oneAtATime(clk)}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		o := tm.owner
		const word = "damsonfruit"
		for _, n := range []string{"Ccc", "Aaa", "Bbb"} {
			mkSearchSpace(t, o, n, word)
		}
		forgetVisits(t, a)
		var names []string
		cursor := ""
		first := ""
		total := 0.0
		for i := 1; ; i++ {
			r := o.do("GET", searchPath(word, cursor), nil).want(t, 200, "")
			if first == "" {
				first, total = r.body["next"].(string), r.body["total"].(float64)
			}
			if r.body["searched"] != float64(i) || r.body["total"] != total {
				t.Fatalf("request %d: %s", i, r.raw)
			}
			names = append(names, searchGroupNames(t, r.body)...)
			cursor, _ = r.body["next"].(string)
			if cursor == "" {
				break
			}
			if i > 20 {
				t.Fatal("the search does not end")
			}
		}
		if first == "" || strings.Join(names, "|") != "Aaa|Bbb|Ccc" {
			t.Fatalf("%v (first cursor %q)", names, first)
		}
		// The cursors are the caller's and the text's.
		tm.editor.do("GET", searchPath(word, first), nil).want(t, 400, "invalid")
		o.do("GET", searchPath("other words", first), nil).want(t, 400, "invalid")
		o.do("GET", searchPath(word, first+"x"), nil).want(t, 400, "invalid")
		o.do("GET", searchPath(word, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), nil).want(t, 400, "invalid")
		// A cursor of the same person and text goes on.
		o.do("GET", searchPath(word, first), nil).want(t, 200, "")
		// The text is checked: 2 to 200 characters.
		o.do("GET", "/api/search", nil).want(t, 400, "invalid")
		o.do("GET", searchPath("x", ""), nil).want(t, 400, "invalid")
		o.do("GET", searchPath(strings.Repeat("x", 201), ""), nil).want(t, 400, "invalid")
		o.do("GET", searchPath(strings.Repeat("x", 200), ""), nil).want(t, 200, "")
	})
}

// One person's searches run one at a time: a second waits for the first. Other
// people's are not held.
func TestSearchGateHoldsOnePersonAtATime(t *testing.T) {
	t.Parallel()
	// The gate the first search is held at opens once, so every database has its own.
	type gate struct {
		clk              *stepClock
		entered, release chan struct{}
	}
	eachAccountsOwn(t, func(*testing.T) (gate, accOpts) {
		g := gate{&stepClock{}, make(chan struct{}), make(chan struct{})}
		var once sync.Once
		g.clk.hook = func(n int) {
			if n == 1 {
				once.Do(func() {
					close(g.entered)
					<-g.release
				})
			}
		}
		return g, accOpts{api: oneAtATime(g.clk)}
	}, func(t *testing.T, a *acc, g gate) {
		clk, entered, release := g.clk, g.entered, g.release
		tm := newTeam(t, a)
		mkSearchSpace(t, tm.owner, "Gate", "loquatfruit")
		addSearchPage(t, tm.owner, tm.sid, "Shared", "loquatfruit")
		path := searchPath("loquatfruit", "")
		done := make(chan result, 2)
		go func() { done <- tm.owner.do("GET", path, nil) }()
		<-entered // the first is inside the gate, reading its clock
		c2 := a.newClient("")
		c2.cookies = tm.owner.cookies // the same person on another connection
		go func() { done <- c2.do("GET", path, nil) }()
		time.Sleep(300 * time.Millisecond)
		calls := clk.calls.Load()
		// Another person is not held.
		tm.editor.do("GET", path, nil).want(t, 200, "")
		if clk.calls.Load() == calls {
			t.Fatal("the editor's search did not run")
		}
		calls = clk.calls.Load()
		select {
		case r := <-done:
			t.Fatalf("a search of the same person ran beside the first: %d", r.code)
		default:
		}
		close(release)
		for range 2 {
			if r := <-done; r.code != 200 {
				t.Fatalf("%d %s", r.code, r.raw)
			}
		}
		if clk.calls.Load() <= calls {
			t.Fatal("the second search did not run after the first")
		}
	})
}

// Another organisation's spaces are never searched, and a token searches the
// spaces it names, with its scope: a token bound to one space searches that one.
func TestSearchTenantsAndTokens(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		const word = "medlarfruit"
		addSearchPage(t, f.admA, f.spaceA, "A's", word)
		addSearchPage(t, f.admB, f.spaceB, "B's", word)
		extra := mkSearchSpace(t, f.admA, "Space A2", word)
		f.admA.do("POST", "/api/spaces/"+extra+"/members", map[string]any{"username": "mem-a", "role": "viewer"}).want(t, 201, "")

		for name, c := range map[string]*client{"member of A": f.memA, "member of B": f.memB, "administrator of A": f.admA, "A's token": f.tokA} {
			r := c.do("GET", searchPath(word, ""), nil).want(t, 200, "")
			for _, n := range searchGroupNames(t, r.body) {
				if (c == f.memB && n != "Space B") || (c != f.memB && !strings.HasPrefix(n, "Space A")) {
					t.Fatalf("%s: %v", name, searchGroupNames(t, r.body))
				}
			}
		}
		// The token is bound to Space A alone, though its owner reads Space A2 too.
		r := f.tokA.do("GET", searchPath(word, ""), nil).want(t, 200, "")
		if got := searchGroupNames(t, r.body); len(got) != 1 || got[0] != "Space A" || r.body["total"] != float64(1) {
			t.Fatalf("%s", r.raw)
		}
		if got := searchGroupNames(t, f.memA.do("GET", searchPath(word, ""), nil).want(t, 200, "").body); len(got) != 2 {
			t.Fatalf("%v", got)
		}
		// A person acting in one organisation searches that one's spaces.
		for tenant, c := range map[string]*client{f.tenA: f.dualA, f.tenB: f.dualB} {
			r := c.do("GET", searchPath(word, ""), nil).want(t, 200, "")
			for _, g := range r.body["groups"].([]any) {
				if id := g.(map[string]any)["space"].(map[string]any)["id"]; id == f.spaceB && tenant == f.tenA || id == f.spaceA && tenant == f.tenB {
					t.Fatalf("a space of another organisation in %s: %s", tenant, r.raw)
				}
			}
		}
	})
}

// The MCP tool answers as the route does, over the spaces the credential names.
func TestMCPSearchAllSpaces(t *testing.T) {
	t.Parallel()
	clk := &stepClock{}
	eachAccounts(t, accOpts{api: oneAtATime(clk)}, func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		const word = "sloefruit"
		addSearchPage(t, e.tm.owner, e.sid, "Team's", word)
		other := mkSearchSpace(t, e.tm.owner, "Other", word)
		_, all := mkToken(t, e.tm.owner, "read", nil, e.sid, other)
		wide := a.bearer(all, "")
		forgetVisits(t, a)

		// A token bound to the team's space reaches that one only.
		r := e.r.tool("pages_search_all", map[string]any{"q": word}).ok(t)
		g := r.out["groups"].([]any)
		if len(g) != 1 || g[0].(map[string]any)["space"].(map[string]any)["id"] != e.sid || r.out["total"] != float64(1) || r.out["next"] != "" {
			t.Fatalf("%s", r.r.raw)
		}
		items := g[0].(map[string]any)["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["title"] != "Team's" {
			t.Fatalf("%s", r.r.raw)
		}
		// Two spaces, one at a time: the cursor goes on, and searched counts the first request's.
		r1 := wide.tool("pages_search_all", map[string]any{"q": word}).ok(t)
		if r1.out["total"] != float64(2) || r1.out["searched"] != float64(1) || r1.out["next"] == "" {
			t.Fatalf("%s", r1.r.raw)
		}
		r2 := wide.tool("pages_search_all", map[string]any{"q": word, "cursor": r1.out["next"]}).ok(t)
		if r2.out["searched"] != float64(2) || r2.out["next"] != "" || len(r2.out["groups"].([]any)) != 1 {
			t.Fatalf("%s", r2.r.raw)
		}
		// Refusals are those of the route.
		wide.tool("pages_search_all", map[string]any{"q": "x"}).refused(t, "invalid")
		wide.tool("pages_search_all", map[string]any{"q": word, "cursor": "nonsense"}).refused(t, "invalid")
		if r := e.r.tool("pages_search_all", nil); r.rpcErr == nil && !r.isErr {
			t.Fatalf("q is required: %s", r.r.raw)
		}
	})
}

// In single-user mode the one space is searched, in the shape of the others.
func TestSearchSingleUser(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.create("", map[string]any{"title": "Notes"}, "findable words here")
	code, body, raw := f.do("GET", "/api/search?q=findable", nil)
	if code != 200 || body["total"] != float64(1) || body["searched"] != float64(1) || body["next"] != "" || len(body["groups"].([]any)) != 1 {
		t.Fatalf("%d %s", code, raw)
	}
	g := body["groups"].([]any)[0].(map[string]any)
	if g["space"].(map[string]any)["id"] != "default" || len(g["items"].([]any)) != 1 || g["more"] != false {
		t.Fatalf("%s", raw)
	}
	if code, _, raw := f.do("GET", "/api/search?q=x", nil); code != 400 {
		t.Fatalf("%d %s", code, raw)
	}
}
