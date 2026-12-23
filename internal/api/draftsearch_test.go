package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/userstate"
	"petalbook.app/server/internal/store"
)

// A search also finds what only the person's own draft of a page says
// (docs/api.md, "Drafts: in search"). The person is answered "drafts"; nobody
// else's answer changes in any way.

// draftIDs are the ids of the pages in the "drafts" of an answer, sorted.
func draftIDs(v any) []string {
	out := []string{}
	l, _ := v.([]any)
	for _, p := range l {
		out = append(out, p.(map[string]any)["id"].(string))
	}
	slices.Sort(out)
	return out
}

func joinSorted(s ...string) string {
	slices.Sort(s)
	return strings.Join(s, " ")
}

// groupDrafts are the draft rows of every group of an answer of GET
// /api/search, by the space's id.
func groupDrafts(body map[string]any) map[string]string {
	out := map[string]string{}
	for _, g := range body["groups"].([]any) {
		m := g.(map[string]any)
		if ids := draftIDs(m["drafts"]); len(ids) > 0 {
			out[m["space"].(map[string]any)["id"].(string)] = strings.Join(ids, " ")
		}
	}
	return out
}

// draftSearches are the searches of a space and of every space, by a word only
// drafts have, by one files have too, and by titles only.
func draftSearches(sid string) []string {
	base := spacePath(sid) + "/pages?q="
	return []string{base + draftMark, base + draftMark + "&in=title", base + "needle", searchPath(draftMark, ""), searchPath("needle", "")}
}

func answers(t *testing.T, c *client, urls []string, extra ...string) []string {
	t.Helper()
	out := make([]string, len(urls))
	for i, u := range urls {
		out[i] = c.do("GET", u, nil, extra...).want(t, 200, "").raw
	}
	return out
}

func sameAnswers(t *testing.T, who string, urls, before, after []string) {
	t.Helper()
	for i, u := range urls {
		if before[i] != after[i] {
			t.Errorf("%s, %s: the answer changed with another's draft\n  %s\n  %s", who, u, before[i], after[i])
		}
	}
}

// filePages are two pages of a space, the second linking to the first.
func filePages(t *testing.T, c *client, sid string) (target, linker map[string]any) {
	t.Helper()
	create := func(title, body string) map[string]any {
		return c.do("POST", spacePath(sid)+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": body}).want(t, 201, "").body
	}
	target = create("Target", "needle target\n")
	linker = create("Linker", "needle linker\n")
	return target, linker
}

func putDraft(t *testing.T, c *client, sid string, p map[string]any, title, body string) {
	t.Helper()
	c.do("PUT", spacePath(sid)+"/pages/"+p["id"].(string)+"/draft", draftBody(p["rev"], title, body)).want(t, 200, "")
}

// The person's search has their drafts; a second member's, the space
// administrator's, a token's and MCP's answers are byte for byte what they
// were before the drafts.
func TestADraftSearchChangesNobodyElsesAnswers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		target, linker := filePages(t, tm.editor, tm.sid)
		_, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		token := a.bearer(secret, "") // the drafting person's own token
		urls := draftSearches(tm.sid)
		others := map[string]*client{"a viewer": tm.viewer, "the space's administrator": tm.owner, "the person's token": token}
		tools := func() []string {
			var out []string
			for _, q := range []string{draftMark, "needle"} {
				for _, r := range []toolRes{
					token.tool("pages_search", map[string]any{"space": tm.sid, "q": q}).ok(t),
					token.tool("pages_search_all", map[string]any{"q": q}).ok(t),
				} {
					raw, err := json.Marshal(r.out)
					if err != nil {
						t.Fatal(err)
					}
					out = append(out, string(raw))
				}
			}
			return out
		}
		before := map[string][]string{}
		for who, c := range others {
			before[who] = answers(t, c, urls)
		}
		mcpBefore := tools()

		putDraft(t, tm.editor, tm.sid, target, draftMark+" title", draftMark+" body\n")
		putDraft(t, tm.editor, tm.sid, linker, "Linker", draftMark+" needle\n")

		both := joinSorted(target["id"].(string), linker["id"].(string))
		r := tm.editor.do("GET", spacePath(tm.sid)+"/pages?q="+draftMark, nil).want(t, 200, "")
		if got := strings.Join(draftIDs(r.body["drafts"]), " "); got != both || len(r.body["items"].([]any)) != 0 {
			t.Errorf("the person's listing: %s", r.raw)
		}
		r = tm.editor.do("GET", searchPath(draftMark, ""), nil).want(t, 200, "")
		if got := groupDrafts(r.body); len(got) != 1 || got[tm.sid] != both {
			t.Errorf("the person's search of every space: %s", r.raw)
		}
		// A page whose file matches is an ordinary hit, once.
		r = tm.editor.do("GET", searchPath("needle", ""), nil).want(t, 200, "")
		if got := groupDrafts(r.body); len(got) != 0 {
			t.Errorf("pages the files match are in drafts: %s", r.raw)
		}

		for who, c := range others {
			sameAnswers(t, who, urls, before[who], answers(t, c, urls))
		}
		mcpAfter := tools()
		for i := range mcpBefore {
			if mcpBefore[i] != mcpAfter[i] {
				t.Errorf("MCP answer %d changed with the person's draft\n  %s\n  %s", i, mcpBefore[i], mcpAfter[i])
			}
		}
	})
}

// An administrator's view as the person is answered the same with and without
// the person's drafts.
func TestAViewAsAPersonSearchesNoDraft(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewAsFx(t, a)
		target, linker := filePages(t, f.memA, f.spaceA)
		as := []string{viewAsHeader, f.start(t, f.root, f.userA)}
		var urls []string
		for _, u := range draftSearches(f.spaceA) {
			if !strings.HasPrefix(u, "/api/search") { // not a route of a view
				urls = append(urls, u)
			}
		}
		before := answers(t, f.root, urls, as...)
		putDraft(t, f.memA, f.spaceA, target, draftMark+" title", draftMark+" body\n")
		putDraft(t, f.memA, f.spaceA, linker, "Linker", draftMark+" needle\n")
		if r := f.memA.do("GET", spacePath(f.spaceA)+"/pages?q="+draftMark, nil).want(t, 200, ""); len(draftIDs(r.body["drafts"])) != 2 {
			t.Errorf("the person's own: %s", r.raw)
		}
		sameAnswers(t, "a view as the person", urls, before, answers(t, f.root, urls, as...))
	})
}

// insertDraft puts a draft in the state database beside the API: of a page that
// need not exist, stored at the time given.
func insertDraft(t *testing.T, a *acc, sid, page, user, body string, at time.Time) {
	t.Helper()
	if _, err := userstate.PutDraft(context.Background(), a.st.Q(), userstate.Draft{SpaceID: sid, PageID: page, UserID: user,
		BaseRev: "r", Meta: `{"title":"T"}`, Body: body, Created: at, Updated: at, Due: at.Add(24 * time.Hour)}, "", time.Minute, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func fillerID(i int) string { return fmt.Sprintf("%026d", i) }

// A space the person lost is not searched and its drafts use none of the
// limits; given back, their drafts in it are found again.
func TestDraftSearchFollowsAccess(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		away := tm.owner.do("POST", "/api/spaces", map[string]any{"name": "Away"}).want(t, 201, "").body["id"].(string)
		members := "/api/spaces/" + away + "/members"
		give := func() {
			tm.owner.do("POST", members, map[string]any{"username": "edith", "role": "editor"}).want(t, 201, "")
		}
		take := func() { tm.owner.do("DELETE", members+"/"+tm.editorID, nil).want(t, 204, "") }
		give()
		kept, _ := filePages(t, tm.editor, tm.sid)
		lost, _ := filePages(t, tm.editor, away)
		putDraft(t, tm.editor, tm.sid, kept, "Target", draftMark+"\n")
		putDraft(t, tm.editor, away, lost, "Target", draftMark+"\n")
		both := map[string]string{tm.sid: kept["id"].(string), away: lost["id"].(string)}
		check := func(when string, want map[string]string) {
			t.Helper()
			r := tm.editor.do("GET", searchPath(draftMark, ""), nil).want(t, 200, "")
			if got := groupDrafts(r.body); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s: %v, want %v: %s", when, got, want, r.raw)
			}
		}
		check("a member of both", both)
		take()
		check("access removed", map[string]string{tm.sid: kept["id"].(string)})
		give()
		check("access given back", both)

		// More newer drafts than a search reads, and more newer text than it
		// reads, in the space that is then taken away.
		later := a.clock.Now().Add(time.Hour)
		for i := range 200 {
			insertDraft(t, a, away, fillerID(i), tm.editorID, "filler\n", later)
		}
		insertDraft(t, a, away, fillerID(200), tm.editorID, strings.Repeat("x", 2<<20-100), later.Add(time.Minute))
		take()
		check("many newer drafts in a space the person cannot read", map[string]string{tm.sid: kept["id"].(string)})
		give()
		// The same drafts do use the limits while the person can read them.
		check("many newer drafts in a readable space", map[string]string{})
	})
}

// A request that goes on with a cursor searches the drafts of the spaces it
// reaches, and only those: newer drafts in a space already searched use none of
// its limits.
func TestDraftSearchWithACursor(t *testing.T) {
	t.Parallel()
	clk := &stepClock{}
	eachAccounts(t, accOpts{api: oneAtATime(clk)}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		want := map[string]string{}
		for _, name := range []string{"Aaa", "Bbb"} {
			sid := tm.owner.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
			p, _ := filePages(t, tm.owner, sid)
			putDraft(t, tm.owner, sid, p, "Target", draftMark+"\n")
			want[sid] = p["id"].(string)
		}
		// The drafts found, and the spaces they are in, in the order of the
		// requests; each request searches one space.
		all := func() (map[string]string, []string) {
			t.Helper()
			got, order, cursor := map[string]string{}, []string{}, ""
			for i := 0; ; i++ {
				r := tm.owner.do("GET", searchPath(draftMark, cursor), nil).want(t, 200, "")
				groups := groupDrafts(r.body)
				if len(groups) > 1 {
					t.Fatalf("one request searched more than one space: %s", r.raw)
				}
				for sid, ids := range groups {
					got[sid], order = ids, append(order, sid)
				}
				if cursor, _ = r.body["next"].(string); cursor == "" {
					return got, order
				}
				if i > 20 {
					t.Fatal("the search does not end")
				}
			}
		}
		got, order := all()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%v, want %v", got, want)
		}
		// Newer text in the first space that is all a request may read.
		const meta = `{"title":"T"}` // insertDraft's
		insertDraft(t, a, order[0], fillerID(0), tm.ownerID, strings.Repeat("x", 2<<20-len(meta)), a.clock.Now().Add(time.Hour))
		got, _ = all()
		if want := map[string]string{order[1]: want[order[1]]}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("with the first space's drafts at the limit: %v, want %v", got, want)
		}
	})
}

// queryRecorder keeps the text of the last query asked of it.
type queryRecorder struct {
	userstate.Q
	query string
}

func (r *queryRecorder) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.query = query
	return r.Q.Query(ctx, query, args...)
}

// The query that lists the sizes of a person's drafts goes by the drafts_user
// index, on PostgreSQL too once the table has many rows of others.
func TestDraftSizesGoByTheUsersIndex(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		tm := newTeam(t, a)
		at := a.clock.Now()
		for i := range 3 {
			insertDraft(t, a, tm.sid, fillerID(i), tm.editorID, "mine\n", at)
		}
		explain := "EXPLAIN QUERY PLAN "
		if a.st.Dialect() == store.Postgres {
			explain = "EXPLAIN "
			for i := range 3000 {
				insertDraft(t, a, tm.sid, fillerID(i), tm.ownerID, "theirs\n", at)
			}
			a.exec(t, "ANALYZE drafts")
		}
		rec := &queryRecorder{Q: a.st.Q()}
		sizes, err := userstate.UserDraftSizes(ctx, rec, tm.editorID)
		if err != nil || len(sizes) != 3 {
			t.Fatalf("%d sizes, %v", len(sizes), err)
		}
		rows, err := a.st.Q().Query(ctx, explain+rec.query, tm.editorID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var plan strings.Builder
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&plan, *vals[len(vals)-1].(*any))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan.String(), "drafts_user") {
			t.Errorf("the sizes are not read by drafts_user:\n%s", plan.String())
		}
	})
}

// Of 200 drafts of 1 MB a search reads the newest that fit in 2 MiB, passes
// over those that do not, and takes an older one that does.
func TestDraftSearchReadsNoMoreThanItsLimit(t *testing.T) {
	// Not parallel: it is timed.
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		mk := func(title string) map[string]any {
			return tm.editor.do("POST", spacePath(tm.sid)+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": "x\n"}).want(t, 201, "").body
		}
		newest, second, third, small := mk("Newest"), mk("Second"), mk("Third"), mk("Small")
		big := draftMark + " " + strings.Repeat("lorem ipsum ", 1_000_000/12)
		at := a.clock.Now()
		put := func(page, body string, age int) {
			insertDraft(t, a, tm.sid, page, tm.editorID, body, at.Add(-time.Duration(age)*time.Minute))
		}
		put(newest["id"].(string), big, 0)
		put(second["id"].(string), big, 1)
		put(third["id"].(string), big, 2)
		for i := range 196 {
			put(fillerID(i), big, 3+i)
		}
		put(small["id"].(string), draftMark+" small\n", 500)

		start := time.Now()
		r := tm.editor.do("GET", "/api/search?"+url.Values{"q": {draftMark}}.Encode(), nil).want(t, 200, "")
		took := time.Since(start)
		want := joinSorted(newest["id"].(string), second["id"].(string), small["id"].(string))
		if got := groupDrafts(r.body)[tm.sid]; got != want {
			t.Errorf("found %s, want %s", got, want)
		}
		if took > time.Minute {
			t.Errorf("the search took %v", took)
		}
	})
}
