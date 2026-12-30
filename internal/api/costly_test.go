package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// The routes that cost the most have an allowance of each person, spent before the body is read.
func TestCostlyRoutesHaveAnAllowanceOfEachPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := "/api/spaces/" + tm.sid
		over := func(r result) {
			t.Helper()
			if r.want(t, 429, "rate_limited"); r.resp.Header.Get("Retry-After") == "" {
				t.Fatal("no Retry-After")
			}
		}
		search := func(c *client) result { return c.do("GET", base+"/pages?q=words", nil) }
		for range api.SearchesBurst {
			search(tm.owner).want(t, 200, "")
		}
		over(search(tm.owner))
		// One allowance, in a space and in all of them.
		over(tm.owner.do("GET", "/api/search?q=words", nil))
		// A list is no search, and another person has their own.
		tm.owner.do("GET", base+"/pages", nil).want(t, 200, "")
		search(tm.editor).want(t, 200, "")
		a.clock.Advance(time.Second)
		search(tm.owner).want(t, 200, "")

		// A request that is refused for what it says has spent one too.
		batch := func(c *client) result {
			return c.do("POST", base+"/pages/batch", map[string]any{"op": "none", "ids": []string{}})
		}
		for range api.SpaceWorksBurst {
			batch(tm.owner).want(t, 400, "")
		}
		over(batch(tm.owner))
		batch(tm.editor).want(t, 400, "")

		upload := func() result {
			return tm.owner.do("POST", base+"/pages/none/assets", "x", "Content-Type", "application/octet-stream")
		}
		for range api.UploadsBurst {
			if r := upload(); r.code == 429 {
				t.Fatal(r.raw)
			}
		}
		over(upload())
		over(tm.owner.do("POST", base+"/import", "x", "Content-Type", "application/octet-stream"))
		// The body is taken in, as a browser that is still sending does not see the answer.
		rest := strings.NewReader(strings.Repeat("x", 3<<20))
		over(tm.owner.do("POST", base+"/import", rest, "Content-Type", "application/octet-stream"))
		if rest.Len() != 0 {
			t.Fatalf("%d bytes were not read", rest.Len())
		}
	})
}

// The tools of /mcp spend the same allowances.
func TestCostlyToolsSpendTheAllowanceOfThePerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		g := grant(t, a, tm.owner, "write", tm.sid)
		c := a.bearer(g.access, "")
		q := map[string]any{"space": tm.sid, "q": "words"}
		for range api.SearchesBurst - 1 {
			c.tool("pages_search", q).ok(t)
		}
		tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages?q=words", nil).want(t, 200, "")
		for _, name := range []string{"pages_search", "pages_search_all"} {
			r := c.tool(name, map[string]any{"space": tm.sid, "q": "words"})
			if name == "pages_search_all" {
				r = c.tool(name, map[string]any{"q": "words"})
			}
			if d, _ := r.out["details"].(map[string]any); !r.isErr || r.out["error"] != "rate_limited" || d["retryAfter"] == nil {
				t.Fatalf("%s: %s", name, r.r.raw)
			}
		}
		tm.owner.do("GET", "/api/spaces/"+tm.sid+"/pages?q=words", nil).want(t, 429, "rate_limited")
		c.tool("folders_list", map[string]any{"space": tm.sid}).ok(t)

		merge := map[string]any{"space": tm.sid, "from": "a", "into": "b", "pages": 1}
		for range api.SpaceWorksBurst {
			if r := c.tool("tag_merge", merge); r.out["error"] == "rate_limited" {
				t.Fatal(r.r.raw)
			}
		}
		if r := c.tool("tag_merge", merge); r.out["error"] != "rate_limited" {
			t.Fatal(r.r.raw)
		}
	})
}

// A route of the list that is renamed must not lose its allowance.
func TestCostlyRoutesAreRoutes(t *testing.T) {
	t.Parallel()
	there := map[string]bool{}
	for _, r := range api.Routes() {
		there[r.Method+" "+r.Pattern] = true
	}
	for _, r := range api.CostlyRoutes() {
		if !there[r] {
			t.Errorf("no route %s", r)
		}
	}
}
