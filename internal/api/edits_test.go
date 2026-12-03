package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
)

// A change saved is a request that changed content and succeeded: a page made,
// saved or moved, through the web or MCP. A draft, a read and a refused request
// are not.
func TestEditsAreCountedPerChangeSaved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		ctx := context.Background()
		f := newLimitFx(t, a)
		edits := func() int64 {
			t.Helper()
			if err := a.h.FlushUsage(ctx); err != nil {
				t.Fatal(err)
			}
			return dayRows(t, a, f.tenA)[store.UsageKeyEdits]
		}
		base := edits()
		id := f.cookA.do("POST", f.pagesA, map[string]any{"meta": map[string]any{"title": "P"}, "body": "x\n"}).want(t, 201, "").body["id"].(string)
		if got := edits() - base; got != 1 {
			t.Fatalf("a page made: %d, want 1", got)
		}
		page := f.cookA.do("GET", f.pagesA+"/"+id, nil).want(t, 200, "").body
		f.cookA.do("PUT", f.pagesA+"/"+id, map[string]any{"meta": page["meta"], "body": "y\n", "baseRev": page["rev"]}).want(t, 200, "")
		if got := edits() - base; got != 2 {
			t.Fatalf("a page saved: %d, want 2", got)
		}
		// A folder's properties (its style, its type) are changes saved.
		f.cookA.do("POST", f.pagesA, map[string]any{"meta": map[string]any{"title": "In a folder"}, "body": "x\n", "folder": "Work"}).want(t, 201, "")
		base++
		f.cookA.do("PUT", spacePath(f.sidA)+"/folders/style", map[string]any{"folder": "Work", "icon": "book-open", "color": "teal"}).want(t, 200, "")
		f.cookA.do("PUT", spacePath(f.sidA)+"/folders/type", map[string]any{"folder": "Work", "type": ""}).want(t, 200, "")
		if got := edits() - base; got != 4 {
			t.Fatalf("a folder's style and type: %d, want 4", got)
		}
		base += 2
		// A draft, a read, and a refused write are not changes saved.
		f.cookA.do("PUT", f.pagesA+"/"+id+"/draft", map[string]any{"meta": page["meta"], "body": "z\n", "baseRev": page["rev"]}).want(t, 200, "")
		f.cookA.do("GET", f.pagesA, nil).want(t, 200, "")
		f.cookA.do("PUT", f.pagesA+"/"+id, map[string]any{"meta": page["meta"], "body": "w\n", "baseRev": "stale"}).want(t, 409, "")
		f.cookA.do("POST", f.pagesA+"/nope/move", map[string]any{"folder": "x"}).want(t, 404, "")
		if got := edits() - base; got != 2 {
			t.Fatalf("a draft, a read and refused requests counted: %d, want 2", got)
		}
		// A write tool of MCP counts when it succeeds; a replay of a create does not,
		// and a tool that is refused does not.
		_, wsecret := mkToken(t, f.cookA, "write", nil, f.sidA)
		tw := a.bearer(wsecret, "")
		args := map[string]any{"space": f.sidA, "title": "By MCP", "requestId": "r-1"}
		tw.tool("page_create", args).ok(t)
		tw.tool("page_create", args).ok(t)
		tw.tool("page_update", map[string]any{"space": f.sidA, "id": "01JD3K8Q7Z", "baseRev": "0000", "body": "x"}).refused(t, "not_found")
		if got := edits() - base; got != 3 {
			t.Fatalf("one MCP create, played twice: %d, want 3 in all", got)
		}
		// A tag renamed through MCP is one change saved, a refused one is none.
		tw.tool("page_create", map[string]any{"space": f.sidA, "title": "Tagged", "tags": []string{"t1"}}).ok(t)
		base = edits() - 1 // the create above is counted: it is not what this checks
		tw.tool("tag_rename", map[string]any{"space": f.sidA, "from": "t1", "to": "t2", "pages": 2}).refused(t, "tag_changed")
		if got := edits() - base; got != 1 {
			t.Fatalf("a refused tag_rename counted: %d, want 1", got)
		}
		tw.tool("tag_rename", map[string]any{"space": f.sidA, "from": "t1", "to": "t2", "pages": 1}).ok(t)
		if got := edits() - base; got != 2 {
			t.Fatalf("a tag renamed through MCP: %d, want 2", got)
		}
		// The server's day has the sum of the tenants'.
		rows, err := store.ListSiteUsageDaily(ctx, a.st.Q(), "2000-01-01", "2100-01-01")
		if err != nil {
			t.Fatal(err)
		}
		var site int64
		for _, r := range rows {
			if r.Key == store.UsageKeyEdits {
				site += r.Value
			}
		}
		if site < 2 {
			t.Fatalf("the server's edits %d", site)
		}
	})
}
