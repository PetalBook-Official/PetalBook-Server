package api_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// restPage reads a page the way the app does.
func (e *mcpEnv) restPage(t *testing.T, id string) map[string]any {
	t.Helper()
	return e.tm.owner.do("GET", spacePath(e.sid)+"/pages/"+id, nil).want(t, 200, "").body
}

func TestMCPCreate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		out := e.w.tool("page_create", e.args("folder", "Tang/Late", "title", " 暮雪 ", "subtitle", "s", "source", []string{"李", " 李 ", "书"}, "tags", []string{"玉兰", " 玉兰 ", "", "雪"},
			"type", "poem", "props", map[string]any{"status": "draft", "n": 12, "ratio": 1.5, "list": []any{"a", 2}}, "body", "黄昏\n")).ok(t)
		pg := out.page(t)
		if out.out["replayed"] != false || pg["title"] != "暮雪" || pg["path"] != "Tang/Late/暮雪.md" || pg["folder"] != "Tang/Late" || pg["type"] != "poem" ||
			fmt.Sprint(pg["tags"]) != "[玉兰 雪]" || pg["space"] != e.sid || pg["rev"] == "" || pg["excerpt"] != "黄昏" {
			t.Fatalf("%v", pg)
		}
		// The file has what was sent, in the order the header is written in.
		rp := e.restPage(t, pg["id"].(string))
		h := rp["header"].(string)
		order := []string{"id:", "title:", "subtitle:", "source:", "tags:", "created:", "type:"}
		last := -1
		for _, k := range order {
			i := strings.Index(h, k)
			if i < 0 || i < last && k != "created:" {
				t.Fatalf("%q in %q after %d", k, h, last)
			}
			if i > last {
				last = i
			}
		}
		// (`n` is quoted: a YAML 1.1 reader takes it for false.)
		for _, k := range []string{"status: draft", `"n": 12`, "ratio: 1.5", "list: [a, 2]"} {
			if !strings.Contains(h, k) {
				t.Fatalf("%q is not in %q", k, h)
			}
		}
		if rp["body"] != "黄昏\n" {
			t.Fatalf("%v", rp["body"])
		}
		// The cover is an argument of its own, as in page_update.
		cv := e.w.tool("page_create", e.args("title", "封面", "cover", " https://example.com/c.png ")).ok(t).page(t)
		if h := e.restPage(t, cv["id"].(string))["header"].(string); !strings.Contains(h, "cover: https://example.com/c.png\n") {
			t.Fatalf("no cover in %q", h)
		}
		e.w.tool("page_create", e.args("props", map[string]any{"cover": "x.png"})).refused(t, "invalid")
		e.w.tool("page_create", e.args("cover", "a.png\nb.png")).refused(t, "invalid")
		// Nothing but a title and the like is needed.
		bare := e.w.tool("page_create", e.args()).ok(t).page(t)
		if bare["untitled"] != true || bare["path"] == "" {
			t.Fatalf("%v", bare)
		}
		// Refusals: the header fields that are not built in, the body, the template.
		e.w.tool("page_create", e.args("props", map[string]any{"title": "x"})).refused(t, "invalid")
		e.w.tool("page_create", e.args("props", map[string]any{"id": "x"})).refused(t, "invalid")
		e.w.tool("page_create", e.args("props", map[string]any{"publish": true})).refused(t, "invalid")
		if r := e.w.tool("page_create", e.args("props", []any{1})); r.rpcErr == nil || r.rpcErr["code"] != float64(-32602) {
			t.Fatalf("%s", r.r.raw)
		}
		e.w.tool("page_create", e.args("tz", 900)).refused(t, "invalid")
		e.w.tool("page_create", e.args("tags", []string{"a\nb"})).refused(t, "invalid")
		e.w.tool("page_create", e.args("folder", "../x")).refused(t, "invalid")
		if r := e.w.tool("page_create", e.args("template", "no such template")); !r.isErr {
			t.Fatalf("%s", r.r.raw)
		}
		over := strings.Repeat("x", 1<<20+1)
		d := e.w.tool("page_create", e.args("body", over)).refused(t, "too_large").out["details"].(map[string]any)
		if d["limitBytes"] != float64(1<<20) || d["sizeBytes"] != float64(1<<20+1) {
			t.Fatalf("%v", d)
		}
		e.w.tool("page_create", e.args("title", "Exactly a mebibyte", "body", over[:1<<20])).ok(t)

		// A retry with the same requestId is the same page; another credential's is not.
		first := e.w.tool("page_create", e.args("title", "Once", "requestId", "r-1")).ok(t)
		again := e.w.tool("page_create", e.args("title", "Once", "requestId", "r-1")).ok(t)
		if first.out["replayed"] != false || again.out["replayed"] != true || again.page(t)["id"] != first.page(t)["id"] {
			t.Fatalf("%s %s", first.r.raw, again.r.raw)
		}
		other := a.bearer(grant(t, a, e.tm.owner, "write", e.sid).access, "")
		if o := other.tool("page_create", e.args("title", "Once", "requestId", "r-1")).ok(t); o.out["replayed"] != false || o.page(t)["id"] == first.page(t)["id"] {
			t.Fatalf("%s", o.r.raw)
		}
		// A create that failed is not remembered: the retry makes it.
		e.w.tool("page_create", e.args("title", "Late", "tags", []string{"a\nb"}, "requestId", "r-2")).refused(t, "invalid")
		if r := e.w.tool("page_create", e.args("title", "Late", "requestId", "r-2")).ok(t); r.out["replayed"] != false {
			t.Fatal(r.r.raw)
		}
		e.w.tool("page_create", e.args("requestId", strings.Repeat("r", 101))).refused(t, "invalid")
		n := len(e.r.tool("pages_search", e.args("q", "Once")).ok(t).items(t))
		if n != 2 {
			t.Fatalf("%d pages named Once, want one for each credential", n)
		}
	})
}

func TestMCPUpdate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"folder": "Tang", "title": "Doc", "tags": []string{"a", "b"}, "props": map[string]any{"keep": "me", "n": 3}, "body": "黄昏 one\n黄昏 two\n"})
		id := pg["id"].(string)
		before := e.restPage(t, id)
		up := func(rev any, kv ...any) toolRes {
			return e.w.tool("page_update", e.args(append([]any{"id", id, "baseRev", rev}, kv...)...))
		}

		// Edits: in order, each text exactly once; the rest of the file byte for byte.
		r := up(before["rev"], "edits", []any{map[string]any{"old": "one", "new": "ONE"}, map[string]any{"old": "ONE\n", "new": "1\n"}}).ok(t).page(t)
		after := e.restPage(t, id)
		if after["body"] != "黄昏 1\n黄昏 two\n" || after["header"] != before["header"] || r["rev"] != after["rev"] || r["rev"] == before["rev"] {
			t.Fatalf("%v", after)
		}
		rev := r["rev"]
		// A text that is not there, or is there twice, or overlaps itself: nothing is written.
		nm := up(rev, "edits", []any{map[string]any{"old": "黄昏 1", "new": "x"}, map[string]any{"old": "missing", "new": "x"}}).refused(t, "edit_no_match")
		if nm.out["details"].(map[string]any)["index"] != float64(1) {
			t.Fatalf("%v", nm.out)
		}
		am := up(rev, "edits", []any{map[string]any{"old": "黄昏", "new": "x"}}).refused(t, "edit_ambiguous")
		if am.out["details"].(map[string]any)["index"] != float64(0) {
			t.Fatalf("%v", am.out)
		}
		up(rev, "title", "Doc2", "edits", []any{map[string]any{"old": "\n", "new": "x"}}).refused(t, "edit_ambiguous")
		if got := e.restPage(t, id); got["rev"] != rev || got["path"] != "Tang/Doc.md" {
			t.Fatal("something was written by an edit that failed")
		}
		// Overlapping occurrences are more than one.
		e.w.tool("page_update", e.args("id", id, "baseRev", rev, "body", "aaa\n")).ok(t)
		rev = e.restPage(t, id)["rev"]
		up(rev, "edits", []any{map[string]any{"old": "aa", "new": "b"}}).refused(t, "edit_ambiguous")
		// Line ends as the file has them.
		up(rev, "edits", []any{map[string]any{"old": "aaa\r\n", "new": "x\r\ny\r\n"}}).ok(t)
		if got := e.restPage(t, id)["body"]; got != "x\ny\n" {
			t.Fatalf("%q", got)
		}
		rev = e.restPage(t, id)["rev"]
		// What the call may not be.
		up(rev, "edits", []any{map[string]any{"old": "", "new": "x"}}).refused(t, "invalid")
		up(rev, "body", "x", "edits", []any{map[string]any{"old": "x", "new": "y"}}).refused(t, "invalid")
		many := make([]any, 51)
		for i := range many {
			many[i] = map[string]any{"old": "x", "new": "x"}
		}
		up(rev, "edits", many).refused(t, "invalid")
		up(rev).refused(t, "invalid")
		e.w.tool("page_update", e.args("id", id, "baseRev", "", "body", "x")).refused(t, "invalid")
		if r := e.w.tool("page_update", e.args("id", id, "body", "x")); r.rpcErr == nil {
			t.Fatalf("baseRev is required: %s", r.r.raw)
		}
		up(rev, "set", map[string]any{"title": "x"}).refused(t, "invalid")
		up(rev, "set", map[string]any{"n": 1}, "unset", []string{"n"}).refused(t, "invalid")
		up(rev, "unset", []string{"id"}).refused(t, "invalid")
		up(rev, "tags", []string{"a\nb"}).refused(t, "invalid")
		e.w.tool("page_update", e.args("id", "01JD3K8Q7Z", "baseRev", rev, "body", "x")).refused(t, "not_found")
		up(rev, "body", strings.Repeat("x", 1<<20+1)).refused(t, "too_large")
		up(rev, "edits", []any{map[string]any{"old": "x", "new": strings.Repeat("y", 1<<20)}}).refused(t, "too_large")

		// A change that leaves the file as it is writes nothing and answers the same rev.
		same := up(rev, "body", "x\ny\n", "title", "Doc", "tags", []string{"a", "b"}, "set", map[string]any{"keep": "me"}).ok(t).page(t)
		if same["rev"] != rev {
			t.Fatalf("%v", same)
		}
		// Fields: replaced when given, removed with "" and [], other fields set and unset; the rest as it was.
		r = up(rev, "subtitle", "sub", "source", []string{"src", "b"}, "type", "poem", "tags", []string{"b", "c"}, "set", map[string]any{"n": 4, "added": []any{1, "x"}, "keep": nil}, "unset", []string{"missing"}).ok(t).page(t)
		if r["subtitle"] != "sub" || fmt.Sprint(r["source"]) != "[src b]" || r["type"] != "poem" || fmt.Sprint(r["tags"]) != "[b c]" || r["props"].(map[string]any)["n"] != float64(4) {
			t.Fatalf("%v", r)
		}
		if _, ok := r["props"].(map[string]any)["keep"]; ok {
			t.Fatalf("keep was not removed: %v", r["props"])
		}
		h := e.restPage(t, id)["header"].(string)
		if !strings.Contains(h, "subtitle: sub") || !strings.Contains(h, "added:") || strings.Contains(h, "keep:") || strings.Index(h, "id:") > strings.Index(h, "title:") {
			t.Fatalf("%s", h)
		}
		rev = r["rev"]
		r = up(rev, "subtitle", "", "source", []string{}, "type", "", "tags", []string{}, "unset", []string{"added"}).ok(t).page(t)
		h = e.restPage(t, id)["header"].(string)
		for _, k := range []string{"subtitle", "source", "type", "tags", "added"} {
			if strings.Contains(h, k+":") {
				t.Errorf("%s is still in %q", k, h)
			}
		}
		if r["title"] != "Doc" || r["props"].(map[string]any)["n"] != float64(4) {
			t.Fatalf("%v", r)
		}
		rev = r["rev"]
		// A new title renames the file.
		r = up(rev, "title", "Renamed").ok(t).page(t)
		if r["path"] != "Tang/Renamed.md" || r["title"] != "Renamed" {
			t.Fatalf("%v", r)
		}
		rev = r["rev"]
		if got := e.r.tool("page_get", e.args("path", "Tang/Renamed.md")).ok(t).out["id"]; got != id {
			t.Fatal(got)
		}

		// A conflict says what there is now, without the body, and writes nothing.
		e.tm.owner.do("PUT", spacePath(e.sid)+"/pages/"+id, map[string]any{"baseRev": rev, "meta": map[string]any{"title": "Renamed"}, "body": "typed by hand\n"}).want(t, 200, "")
		c := up(rev, "body", "mine\n").refused(t, "conflict")
		cur := c.out["details"].(map[string]any)["current"].(map[string]any)
		now := e.restPage(t, id)
		if cur["rev"] != now["rev"] || cur["path"] != "Tang/Renamed.md" || cur["meta"].(map[string]any)["title"] != "Renamed" || strings.Contains(c.r.raw, "typed by hand") {
			t.Fatalf("%s", c.r.raw)
		}
		if got := e.restPage(t, id)["body"]; got != "typed by hand\n" {
			t.Fatal(got)
		}
		up(rev, "edits", []any{map[string]any{"old": "typed", "new": "x"}}).refused(t, "conflict")
		up(now["rev"], "edits", []any{map[string]any{"old": "typed", "new": "made"}}).ok(t)
	})
}

// A whole body sent with a baseRev that is behind only by the service's link
// rewrites gets the same rewrites, as a save in the app does: a link without
// an id does not keep the old path.
func TestMCPUpdateBodyIsRebasedOverLinkRewrites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		target := e.create(t, map[string]any{"folder": "Tang", "title": "Doc", "body": "x\n"})
		viaMCP := e.create(t, map[string]any{"title": "One", "body": "see [Doc](Tang/Doc.md)\n"})
		viaApp := e.create(t, map[string]any{"title": "Two", "body": "see [Doc](Tang/Doc.md)\n"})
		e.w.tool("page_move", e.args("id", target["id"], "folder", "Song")).ok(t)
		body := "see [Doc](Tang/Doc.md)\nmore\n"
		e.w.tool("page_update", e.args("id", viaMCP["id"], "baseRev", viaMCP["rev"], "body", body)).ok(t)
		e.tm.owner.do("PUT", spacePath(e.sid)+"/pages/"+viaApp["id"].(string), map[string]any{"baseRev": viaApp["rev"], "meta": map[string]any{"title": "Two"}, "body": body}).want(t, 200, "")
		got, want := e.restPage(t, viaMCP["id"].(string))["body"].(string), e.restPage(t, viaApp["id"].(string))["body"].(string)
		if got != want || !strings.Contains(got, "Song/Doc.md") || strings.Contains(got, "Tang/") {
			t.Fatalf("by MCP %q, by the app %q", got, want)
		}
	})
}

// A write by MCP does not touch the owner's draft: it is left, and shows as stale.
func TestMCPWriteLeavesTheDraftAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"title": "Doc", "body": "one\n"})
		id := pg["id"].(string)
		page := spacePath(e.sid) + "/pages/" + id
		e.tm.owner.do("PUT", page+"/draft", map[string]any{"baseRev": pg["rev"], "meta": map[string]any{"title": "Doc"}, "body": "typing, not saved yet\n"}).want(t, 200, "")
		e.w.tool("page_update", e.args("id", id, "baseRev", pg["rev"], "edits", []any{map[string]any{"old": "one", "new": "two"}})).ok(t)
		e.w.tool("page_tag", e.args("id", id, "add", []string{"x"})).ok(t)
		got := e.tm.owner.do("GET", page, nil).want(t, 200, "").body
		d, _ := got["draft"].(map[string]any)
		if got["body"] != "two\n" || d == nil || d["body"] != "typing, not saved yet\n" || d["stale"] != true {
			t.Fatalf("%v", got)
		}
		// A draft that says what the file now says has nothing to add, as after a save.
		e.tm.owner.do("PUT", page+"/draft", map[string]any{"baseRev": got["rev"], "meta": got["meta"], "body": "two\nthree\n", "prev": d["version"]}).want(t, 200, "")
		cur := e.w.tool("page_get", e.args("id", id)).ok(t).out["rev"]
		e.w.tool("page_update", e.args("id", id, "baseRev", cur, "body", "two\nthree\n")).ok(t)
		if d := e.tm.owner.do("GET", page, nil).want(t, 200, "").body["draft"]; d != nil {
			t.Fatalf("%v", d)
		}
	})
}

func TestMCPMoveAndTag(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"folder": "Tang", "title": "Doc", "tags": []string{"b", "a", "c"}, "props": map[string]any{"keep": "me"}, "body": "text\n"})
		id := pg["id"].(string)
		linker := e.create(t, map[string]any{"title": "Links", "body": "see [Doc](Tang/Doc.md)\n"})
		mv := func(kv ...any) toolRes { return e.w.tool("page_move", e.args(append([]any{"id", id}, kv...)...)) }

		moved := mv("folder", "Song/New").ok(t).page(t)
		if moved["path"] != "Song/New/Doc.md" || moved["folder"] != "Song/New" || moved["rev"] != pg["rev"] {
			t.Fatalf("%v", moved)
		}
		// The links follow.
		if got := e.restPage(t, linker["id"].(string))["body"]; !strings.Contains(got.(string), "Song/New/Doc.md") {
			t.Fatalf("%v", got)
		}
		if got := mv("folder", "").ok(t).page(t)["path"]; got != "Doc.md" {
			t.Fatal(got)
		}
		// baseRev: the page as read, or a conflict.
		rev := e.restPage(t, id)["rev"]
		mv("folder", "Tang", "baseRev", rev).ok(t)
		e.tm.owner.do("PUT", spacePath(e.sid)+"/pages/"+id, map[string]any{"baseRev": rev, "meta": e.restPage(t, id)["meta"], "body": "changed\n"}).want(t, 200, "")
		c := mv("folder", "Song", "baseRev", rev).refused(t, "conflict")
		if c.out["details"].(map[string]any)["current"].(map[string]any)["path"] != "Tang/Doc.md" {
			t.Fatalf("%v", c.out)
		}
		if got := e.restPage(t, id)["path"]; got != "Tang/Doc.md" {
			t.Fatal(got)
		}
		mv("folder", "Song").ok(t) // without baseRev it moves what is there
		mv("folder", "../x").refused(t, "invalid")
		e.w.tool("page_move", e.args("id", "01JD3K8Q7Z", "folder", "x")).refused(t, "not_found")
		if r := mv(); r.rpcErr == nil {
			t.Fatalf("folder is required: %s", r.r.raw)
		}

		// Tags: kept in order, new ones at the end, everything else as it was.
		hdr := e.restPage(t, id)["header"].(string)
		tag := func(kv ...any) toolRes { return e.w.tool("page_tag", e.args(append([]any{"id", id}, kv...)...)) }
		r := tag("add", []string{"d", "a", " e "}, "remove", []string{"b", "nope"}).ok(t).page(t)
		if fmt.Sprint(r["tags"]) != "[a c d e]" {
			t.Fatalf("%v", r["tags"])
		}
		now := e.restPage(t, id)
		if !strings.Contains(now["header"].(string), "keep: me") || now["body"] != "changed\n" || !strings.HasPrefix(now["header"].(string), strings.SplitN(hdr, "tags:", 2)[0]) {
			t.Fatalf("%q\n%q", hdr, now["header"])
		}
		// Adding what is there, removing what is not: nothing changes, the rev is the same.
		if same := tag("add", []string{"a"}, "remove", []string{"zzz"}).ok(t).page(t); same["rev"] != now["rev"] {
			t.Fatalf("%v", same)
		}
		// baseRev.
		tag("add", []string{"f"}, "baseRev", now["rev"]).ok(t)
		tag("add", []string{"g"}, "baseRev", now["rev"]).refused(t, "conflict")
		if got := e.r.tool("page_get", e.args("id", id)).ok(t).out["meta"].(map[string]any)["tags"]; fmt.Sprint(got) != "[a c d e f]" {
			t.Fatal(got)
		}
		tag("remove", []string{"a", "c", "d", "e", "f"}).ok(t)
		if got := e.restPage(t, id)["header"].(string); strings.Contains(got, "tags") {
			t.Fatalf("%q", got)
		}
		tag().refused(t, "invalid")
		tag("add", []string{"x"}, "remove", []string{"x"}).refused(t, "invalid")
		tag("add", []string{"a\nb"}).refused(t, "invalid")
		tag("add", []string{strings.Repeat("t", 1000)}).refused(t, "invalid")
		many := make([]string, 51)
		for i := range many {
			many[i] = fmt.Sprint("t", i)
		}
		tag("add", many).refused(t, "invalid")
		tag("remove", many).refused(t, "invalid")
		e.w.tool("page_tag", e.args("id", "01JD3K8Q7Z", "add", []string{"x"})).refused(t, "not_found")
	})
}

// A replay of a requestId is checked as a new call is: an owner who has been
// demoted or removed since gets the refusal, not the page.
func TestMCPCreateReplayChecksPermissionAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		_, es := mkToken(t, e.tm.editor, "write", nil, e.sid)
		ed := a.bearer(es, "")
		args := e.args("title", "Once", "requestId", "r-1")
		first := ed.tool("page_create", args).ok(t)
		if again := ed.tool("page_create", args).ok(t); again.out["replayed"] != true || again.page(t)["id"] != first.page(t)["id"] {
			t.Fatalf("%s", again.r.raw)
		}
		e.tm.owner.do("PATCH", spacePath(e.sid)+"/members/"+e.tm.editorID, map[string]any{"role": "viewer"}).want(t, 200, "")
		ed.tool("page_create", args).refused(t, "no_permission")
		e.tm.owner.do("DELETE", spacePath(e.sid)+"/members/"+e.tm.editorID, nil).want(t, 204, "")
		ed.tool("page_create", args).refused(t, "not_found")
	})
}

// What each tool may do follows the owner now, narrowed by the credential.
func TestMCPPermissions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		e := newMCP(t, a)
		mine := e.tm.owner.personalSpace()
		pg := e.create(t, map[string]any{"title": "Doc", "body": "text\n"})
		id := pg["id"].(string)
		a.flush(e.sid)
		commit := e.w.tool("page_history", e.args("id", id)).ok(t).items(t)[0]["commit"]
		// One call of every tool, in a space.
		calls := func(sid string) map[string]map[string]any {
			return map[string]map[string]any{
				"folders_list": {"space": sid},
				"tags_list":    {"space": sid},
				"types_list":   {"space": sid},
				"pages_search": {"space": sid, "q": "text"},
				"pages_query":  {"space": sid},
				"page_get":     {"space": sid, "id": id},
				"page_history": {"space": sid, "id": id},
				"page_version": {"space": sid, "id": id, "commit": commit},
				"page_create":  {"space": sid, "title": "New"},
				"page_update":  {"space": sid, "id": id, "baseRev": pg["rev"], "body": "x\n"},
				"page_move":    {"space": sid, "id": id, "folder": "Tang"},
				"page_tag":     {"space": sid, "id": id, "add": []string{"x"}},
			}
		}
		if len(calls("")) != 12 { // spaces_list takes no space
			t.Fatal("a tool is not covered")
		}
		isWrite := map[string]bool{"page_create": true, "page_update": true, "page_move": true, "page_tag": true}

		// A read token and a read grant: every write tool is refused as such, and nothing is written.
		for who, c := range map[string]*client{"token": e.r, "grant": a.bearer(grant(t, a, e.tm.owner, "read", e.sid).access, "")} {
			for name, args := range calls(e.sid) {
				if isWrite[name] {
					c.tool(name, args).refused(t, "token_scope")
				} else if r := c.tool(name, args); r.isErr {
					t.Errorf("%s %s: %s", who, name, r.r.raw)
				}
			}
		}
		if got := e.restPage(t, id); got["rev"] != pg["rev"] || got["path"] != "Doc.md" {
			t.Fatal("a refused tool wrote")
		}
		// A space the credential does not name, however much the owner may do there.
		_, mineWrite := mkToken(t, e.tm.owner, "write", nil, mine)
		other := a.bearer(mineWrite, "")
		for name, args := range calls(e.sid) {
			other.tool(name, args).refused(t, "token_scope")
			e.w.tool(name, calls(mine)[name]).refused(t, "token_scope")
		}
		// The space has to be named, and a space that is not one is refused as one.
		e.w.tool("folders_list", nil).refused(t, "invalid")
		e.w.tool("folders_list", map[string]any{"space": "01JD3K8Q7Z"}).refused(t, "token_scope")
		// The administrator's own way into spaces is not a token's.
		_, as := mkToken(t, admin, "write", nil, admin.personalSpace())
		a.bearer(as, "").tool("folders_list", e.args()).refused(t, "token_scope")

		// A write token of an owner who is a viewer reads, and no write is let through.
		_, vs := mkToken(t, e.tm.viewer, "write", nil, e.sid)
		v := a.bearer(vs, "")
		for name, args := range calls(e.sid) {
			if isWrite[name] {
				v.tool(name, args).refused(t, "no_permission")
			} else if r := v.tool(name, args); r.isErr {
				t.Errorf("viewer %s: %s", name, r.r.raw)
			}
		}
		// Demoted: from the next call. Removed: the space is gone.
		_, es := mkToken(t, e.tm.editor, "write", nil, e.sid)
		ed := a.bearer(es, "")
		ed.tool("page_tag", calls(e.sid)["page_tag"]).ok(t)
		e.tm.owner.do("PATCH", spacePath(e.sid)+"/members/"+e.tm.editorID, map[string]any{"role": "viewer"}).want(t, 200, "")
		ed.tool("page_tag", calls(e.sid)["page_tag"]).refused(t, "no_permission")
		ed.tool("page_get", calls(e.sid)["page_get"]).ok(t)
		e.tm.owner.do("DELETE", spacePath(e.sid)+"/members/"+e.tm.editorID, nil).want(t, 204, "")
		for name, args := range calls(e.sid) {
			ed.tool(name, args).refused(t, "not_found")
		}
		// A space an administrator switched off.
		admin.do("POST", "/api/admin/spaces/"+e.sid+"/disable", nil).want(t, 204, "")
		for name, args := range calls(e.sid) {
			e.w.tool(name, args).refused(t, "space_disabled")
		}
		admin.do("POST", "/api/admin/spaces/"+e.sid+"/enable", nil).want(t, 204, "")
		e.w.tool("page_get", calls(e.sid)["page_get"]).ok(t)
	})
}

func TestMCPFollowsTheSwitchesAndTheAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		e := newMCP(t, a)
		g := a.bearer(grant(t, a, e.tm.owner, "write", e.sid).access, "")
		e.w.tool("spaces_list", nil).ok(t)
		g.tool("spaces_list", nil).ok(t)
		// The switch of MCP (thirdParty.access): /mcp is refused to either kind of credential, with feature_off. It is
		// the bound tenant's, so it is known once the caller is. (Off and locked for every organisation, /mcp is not
		// there at all: 404, see TestMCPServedUnlessOffAndLockedEverywhere.)
		admin.do("PUT", "/api/admin/settings/thirdParty.access", map[string]any{"value": "off", "lower": map[string]any{"mode": "allow"}}).want(t, 200, "")
		for _, c := range []*client{e.w, g} {
			c.tool("spaces_list", nil).http(t, 403, "feature_off")
		}
		a.newClient("").tool("spaces_list", nil).http(t, 401, "unauthenticated")
		e.w.do("GET", spacePath(e.sid)+"/tree", nil).want(t, 200, "") // the API is still there
		admin.switchFeature("thirdParty.access", true).want(t, 200, "")
		e.w.tool("spaces_list", nil).ok(t)
		// The switch of tokens: API tokens are refused, a grant is not.
		admin.switchFeature("tokens.access", false).want(t, 200, "")
		e.w.tool("spaces_list", nil).http(t, 403, "feature_off")
		g.tool("spaces_list", nil).ok(t)
		admin.switchFeature("tokens.access", true).want(t, 200, "")
		// A token revoked, an account disabled.
		list := e.tm.owner.do("GET", "/api/account/tokens", nil).want(t, 200, "").body["tokens"].([]any)
		admin.do("PATCH", "/api/users/"+e.tm.ownerID, map[string]any{"disabled": true}).want(t, 200, "")
		e.w.tool("spaces_list", nil).http(t, 401, "token_owner_disabled")
		g.tool("spaces_list", nil).http(t, 401, "token_owner_disabled")
		admin.do("PATCH", "/api/users/"+e.tm.ownerID, map[string]any{"disabled": false}).want(t, 200, "")
		e.w.tool("spaces_list", nil).ok(t)
		e.tm.owner.do("POST", "/api/login", map[string]any{"identifier": "olive", "password": pw}).want(t, 200, "")
		e.tm.owner.do("DELETE", "/api/account/tokens/"+list[0].(map[string]any)["id"].(string), nil).want(t, 204, "")
		revoked := 0
		for _, c := range []*client{e.w, e.r} {
			if r := c.tool("spaces_list", nil); r.r.code == 401 && r.r.body["error"] == "token_revoked" {
				revoked++
			}
		}
		if revoked != 1 {
			t.Fatalf("%d tokens revoked", revoked)
		}
	})
}

// Authentication costs no query once a credential is known.
func TestMCPCostsNoQueryPerCall(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		e.w.tool("spaces_list", nil).ok(t)
		if _, err := a.st.Q().Exec(context.Background(), `DELETE FROM api_tokens`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 20; i++ {
			e.w.tool("spaces_list", nil).ok(t)
			e.w.tool("folders_list", e.args()).ok(t)
		}
		a.clock.Advance(40 * time.Second)
		e.w.tool("spaces_list", nil).http(t, 401, "token_invalid") // read again
	})
}

func tagItems(t *testing.T, e *mcpEnv) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, it := range e.r.tool("tags_list", e.args()).ok(t).out["items"].([]any) {
		m := it.(map[string]any)
		out[m["tag"].(string)] = m
	}
	return out
}

func TestMCPTagRenameAndMerge(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		p1 := e.create(t, map[string]any{"title": "甲", "tags": []string{"旧", "留"}})
		e.create(t, map[string]any{"title": "乙", "tags": []string{"旧", "新"}})
		e.create(t, map[string]any{"title": "丙", "tags": []string{"旧"}})
		e.tm.owner.do("PUT", spacePath(e.sid)+"/tags/"+"旧", map[string]any{"color": "red"}).want(t, 200, "")
		e.tm.owner.do("PUT", spacePath(e.sid)+"/tags/"+"新", map[string]any{"color": "blue"}).want(t, 200, "")

		// What the listing says now: the count to confirm, the colour and the time.
		tags := tagItems(t, e)
		if tags["旧"]["pages"] != float64(3) || tags["旧"]["color"] != "red" || tags["旧"]["updated"] == "" {
			t.Fatalf("%v", tags["旧"])
		}

		// A read credential neither is offered the tools nor can call them.
		for _, n := range []string{"tag_rename", "tag_merge"} {
			if toolNames(t, e.r)[n] || !toolNames(t, e.w)[n] {
				t.Errorf("%s: offered to a read credential, or not to a write one", n)
			}
		}
		if r := e.r.tool("tag_rename", e.args("from", "旧", "to", "x", "pages", 3)); !r.isErr && r.rpcErr == nil {
			t.Fatalf("a read credential renamed a tag: %s", r.r.raw)
		}

		// The count guard, and the refusals that write nothing.
		c := e.w.tool("tag_rename", e.args("from", "旧", "to", "改名", "pages", 2)).refused(t, "tag_changed")
		if c.out["details"].(map[string]any)["current"].(map[string]any)["pages"] != float64(3) {
			t.Fatalf("%v", c.out)
		}
		x := e.w.tool("tag_rename", e.args("from", "旧", "to", "新", "pages", 3)).refused(t, "exists")
		if x.out["details"].(map[string]any)["current"].(map[string]any)["pages"] != float64(1) {
			t.Fatalf("%v", x.out)
		}
		e.w.tool("tag_rename", e.args("from", "旧", "to", "  ", "pages", 3)).refused(t, "invalid")
		e.w.tool("tag_rename", e.args("from", "旧", "to", "旧", "pages", 3)).refused(t, "invalid")
		e.w.tool("tag_rename", e.args("from", "没有", "to", "改名", "pages", 0)).refused(t, "not_found")
		if r := e.w.tool("tag_rename", e.args("from", "旧", "to", "改名")); r.rpcErr == nil && !r.isErr {
			t.Fatalf("pages is required: %s", r.r.raw)
		}
		if tagItems(t, e)["旧"]["pages"] != float64(3) {
			t.Fatal("a refusal changed something")
		}

		r := e.w.tool("tag_rename", e.args("from", "旧", "to", "改名", "pages", 3)).ok(t)
		if r.out["pages"] != float64(3) || r.out["merged"] != false || r.out["color"] != "red" {
			t.Fatalf("%v", r.out)
		}
		tags = tagItems(t, e)
		if _, has := tags["旧"]; has || tags["改名"]["pages"] != float64(3) || tags["改名"]["color"] != "red" {
			t.Fatalf("%v", tags)
		}
		if got := e.restPage(t, p1["id"].(string))["meta"].(map[string]any)["tags"]; fmt.Sprint(got) != "[改名 留]" {
			t.Fatalf("%v", got)
		}

		m := e.w.tool("tag_merge", e.args("from", "改名", "into", "新", "pages", 3)).ok(t)
		if m.out["merged"] != true || m.out["color"] != "blue" || m.out["pages"] != float64(3) {
			t.Fatalf("%v", m.out)
		}
		tags = tagItems(t, e)
		if tags["新"]["pages"] != float64(3) || tags["新"]["color"] != "blue" || len(tags) != 2 {
			t.Fatalf("%v", tags)
		}
		e.w.tool("tag_merge", e.args("from", "改名", "into", "新", "pages", 0)).refused(t, "not_found")
	})
}

// Every tool says what it does to what it changes: a tool that only reads is
// read only and idempotent; one that writes is not read only; a merge is
// destructive, because the two tags cannot be told apart afterwards.
func TestMCPToolHints(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		type hint struct{ readOnly, destructive, idempotent bool }
		want := map[string]hint{}
		for _, n := range readTools {
			want[n] = hint{true, false, true}
		}
		for _, n := range []string{"page_create", "page_update", "page_move", "page_tag"} {
			want[n] = hint{false, false, false}
		}
		want["tag_rename"] = hint{false, false, true}
		want["tag_merge"] = hint{false, true, true}
		want["folder_pin"] = hint{false, false, true}
		want["folder_unpin"] = hint{false, false, true}
		r := e.w.rpc("tools/list", nil).want(t, 200, "")
		got := 0
		for _, x := range r.body["result"].(map[string]any)["tools"].([]any) {
			tl := x.(map[string]any)
			an, _ := tl["annotations"].(map[string]any)
			h := hint{an["readOnlyHint"] == true, an["destructiveHint"] == true, an["idempotentHint"] == true}
			w, ok := want[tl["name"].(string)]
			if !ok {
				t.Errorf("a tool with no expected hints: %s", tl["name"])
				continue
			}
			got++
			if h != w {
				t.Errorf("%s: hints %+v, want %+v", tl["name"], h, w)
			}
			if an["openWorldHint"] != false && an["openWorldHint"] != nil {
				t.Errorf("%s: open world", tl["name"])
			}
		}
		if got != len(want) {
			t.Errorf("%d tools listed, %d expected", got, len(want))
		}
	})
}

// Pinning pages in a folder through MCP: the tools need write, the listing with
// pinsFirst has the pinned section first and leaves those pages out of the
// rows, and the refusals are the API's.
func TestMCPFolderPins(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		var ids []string
		for _, title := range []string{"甲", "乙", "丙", "丁"} {
			ids = append(ids, e.create(t, map[string]any{"title": title, "folder": "文案"})["id"].(string))
		}
		other := e.create(t, map[string]any{"title": "别", "folder": "别处"})["id"].(string)

		for _, n := range []string{"folder_pin", "folder_unpin"} {
			if toolNames(t, e.r)[n] || !toolNames(t, e.w)[n] {
				t.Errorf("%s: offered to a read credential, or not to a write one", n)
			}
		}
		if r := e.r.tool("folder_pin", e.args("folder", "文案", "id", ids[0])); !r.isErr && r.rpcErr == nil {
			t.Fatalf("a read credential pinned a page: %s", r.r.raw)
		}

		e.w.tool("folder_pin", e.args("folder", "文案", "id", other)).refused(t, "invalid")
		e.w.tool("folder_pin", e.args("folder", "没有", "id", ids[0])).refused(t, "not_found")
		e.w.tool("folder_pin", e.args("folder", "文案", "id", ids[0])).ok(t)
		e.w.tool("folder_pin", e.args("folder", "文案", "id", ids[2])).ok(t)
		r := e.w.tool("folder_pin", e.args("folder", "文案", "id", ids[3], "before", ids[0])).ok(t)
		if got := strs(r.out["pins"]); strings.Join(got, ",") != strings.Join([]string{ids[3], ids[0], ids[2]}, ",") || r.out["rev"] == "" {
			t.Fatalf("%v", r.out)
		}
		// The same call again changes nothing.
		if r2 := e.w.tool("folder_pin", e.args("folder", "文案", "id", ids[3], "before", ids[0])).ok(t); r2.out["rev"] != r.out["rev"] {
			t.Fatalf("%v", r2.out)
		}

		q := e.r.tool("pages_query", e.args("folder", "文案", "pinsFirst", true, "sort", "title")).ok(t)
		if got := pageIDs(q.out["pinned"]); strings.Join(got, ",") != strings.Join([]string{ids[3], ids[0], ids[2]}, ",") || q.out["pinsRev"] != r.out["rev"] {
			t.Fatalf("%v", q.out)
		}
		for _, it := range q.out["pinned"].([]any) {
			if it.(map[string]any)["pinned"] != true {
				t.Fatalf("%v", it)
			}
		}
		if got := pageIDs(q.out["items"]); strings.Join(got, ",") != ids[1] {
			t.Fatalf("rows %v, want only the page that is not pinned", got)
		}
		// Without pinsFirst the page is in its place, flagged.
		plain := e.r.tool("pages_query", e.args("folder", "文案")).ok(t)
		n := 0
		for _, it := range plain.out["items"].([]any) {
			if it.(map[string]any)["pinned"] == true {
				n++
			}
		}
		if n != 3 || plain.out["pinned"] != nil {
			t.Fatalf("%v", plain.out)
		}
		// pinsFirst is for a folder's own listing.
		e.r.tool("pages_query", e.args("pinsFirst", true)).refused(t, "invalid")
		e.r.tool("pages_query", e.args("folder", "文案", "pinsFirst", true, "tag", []string{"x"})).refused(t, "invalid")

		u := e.w.tool("folder_unpin", e.args("folder", "文案", "id", ids[0])).ok(t)
		if got := strs(u.out["pins"]); strings.Join(got, ",") != strings.Join([]string{ids[3], ids[2]}, ",") {
			t.Fatalf("%v", u.out)
		}
		e.w.tool("folder_unpin", e.args("folder", "文案", "id", ids[0])).ok(t)

		// The limit.
		for i := 0; i < 20; i++ {
			id := e.create(t, map[string]any{"title": "多", "folder": "多"})["id"].(string)
			e.w.tool("folder_pin", e.args("folder", "多", "id", id)).ok(t)
		}
		id := e.create(t, map[string]any{"title": "多", "folder": "多"})["id"].(string)
		x := e.w.tool("folder_pin", e.args("folder", "多", "id", id)).refused(t, "pin_limit")
		if x.out["details"].(map[string]any)["current"].(map[string]any)["max"] != float64(20) {
			t.Fatalf("%v", x.out)
		}
	})
}

// pages_query with pinsFirst, paged: when the pins changed after the first
// page, the next call answers the first page again, with the pinned section as
// it is now and "restarted", so a walk never loses or repeats a page.
func TestMCPPinsFirstPagingStartsAgainWhenThePinsChanged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		var ids []string
		for _, title := range []string{"P0", "P1", "P2", "P3", "P4", "P5"} {
			ids = append(ids, e.create(t, map[string]any{"title": title, "folder": "翻页"})["id"].(string))
		}
		e.w.tool("folder_pin", e.args("folder", "翻页", "id", ids[0])).ok(t)
		q := func(more ...any) toolRes {
			return e.r.tool("pages_query", e.args(append([]any{"folder", "翻页", "pinsFirst", true, "sort", "title", "limit", 2}, more...)...)).ok(t)
		}
		first := q()
		next := first.out["next"].(string)
		if same := q("cursor", next); same.out["restarted"] != nil || same.out["pinned"] != nil {
			t.Fatalf("%v", same.out)
		}
		rev := e.w.tool("folder_pin", e.args("folder", "翻页", "id", ids[4])).ok(t).out["rev"]
		again := q("cursor", next)
		if again.out["restarted"] != true || again.out["pinsRev"] != rev {
			t.Fatalf("%v", again.out)
		}
		if got := pageIDs(again.out["pinned"]); strings.Join(got, ",") != ids[0]+","+ids[4] {
			t.Fatalf("pinned %v", got)
		}
		if got := pageIDs(again.out["items"]); strings.Join(got, ",") != ids[1] {
			t.Fatalf("items %v", got)
		}
	})
}

// page_update carries a page's cover: a string sets it, "" removes it, and
// what is not the address of an image is refused as Core refuses it.
func TestMCPUpdateCover(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"folder": "Tang", "title": "Doc", "tags": []string{"a"}, "props": map[string]any{"keep": "me"}, "body": "text\n"})
		id := pg["id"].(string)
		if _, ok := pg["cover"]; ok {
			t.Fatalf("a page with no cover has one: %v", pg)
		}
		up := func(rev any, kv ...any) toolRes {
			return e.w.tool("page_update", e.args(append([]any{"id", id, "baseRev", rev}, kv...)...))
		}
		cover := func() any { return e.r.tool("page_get", e.args("id", id)).ok(t).out["meta"].(map[string]any)["cover"] }
		listed := func() map[string]any {
			for _, it := range e.r.tool("pages_query", e.args("folder", "Tang")).ok(t).items(t) {
				if it["id"] == id {
					return it
				}
			}
			t.Fatal("the page is not listed")
			return nil
		}

		// Set: an address under the space is in the item, the rest of the header stays.
		r := up(pg["rev"], "cover", " /images/one.png ").ok(t).page(t)
		if r["cover"] != "images/one.png" || cover() != "/images/one.png" {
			t.Fatalf("%v %v", r, cover())
		}
		if m := e.r.tool("page_get", e.args("id", id)).ok(t).out["meta"].(map[string]any); m["title"] != "Doc" || m["keep"] != "me" || fmt.Sprint(m["tags"]) != "[a]" {
			t.Fatalf("%v", m)
		}
		if it := listed(); it["cover"] != "images/one.png" {
			t.Fatalf("%v", it)
		}
		// Change.
		r = up(r["rev"], "cover", "../Song/two.webp").ok(t).page(t)
		if r["cover"] != "Song/two.webp" || cover() != "../Song/two.webp" {
			t.Fatalf("%v %v", r, cover())
		}
		// An external address is the page's cover, and never the summary's.
		r = up(r["rev"], "cover", "https://example.test/c.png").ok(t).page(t)
		if _, ok := r["cover"]; ok || cover() != "https://example.test/c.png" {
			t.Fatalf("%v %v", r, cover())
		}
		if _, ok := listed()["cover"]; ok {
			t.Fatal("an external cover is listed")
		}
		// Remove: the field is gone from the header, and removing none is no error.
		r = up(r["rev"], "cover", "").ok(t).page(t)
		if _, ok := r["cover"]; ok || cover() != nil {
			t.Fatalf("%v %v", r, cover())
		}
		if h := e.restPage(t, id)["header"].(string); strings.Contains(h, "cover") {
			t.Fatalf("%q", h)
		}
		up(r["rev"], "cover", "").ok(t)
		rev := e.restPage(t, id)["rev"]

		// What is not an address of an image comes back as invalid, and nothing is written.
		up(rev, "cover", "a.png\nb.png").refused(t, "invalid")
		up(rev, "cover", strings.Repeat("x", 2049)).refused(t, "invalid")
		// A value that is not text is refused by the tool's schema, as every other field's wrong type is.
		if r := up(rev, "cover", 5); r.rpcErr == nil || r.rpcErr["code"] != float64(-32602) {
			t.Fatalf("%s", r.r.raw)
		}
		// cover is a built-in header field: set does not take it.
		refused := up(rev, "set", map[string]any{"cover": "x.png"}).refused(t, "invalid")
		if !strings.Contains(fmt.Sprint(refused.out["message"]), "cover argument") {
			t.Fatalf("no hint: %v", refused.out)
		}
		up(rev, "unset", []string{"cover"}).refused(t, "invalid")
		if got := e.restPage(t, id); got["rev"] != rev || cover() != nil {
			t.Fatal("a refused update wrote")
		}
		// A read credential cannot set it.
		e.r.tool("page_update", e.args("id", id, "baseRev", rev, "cover", "x.png")).refused(t, "token_scope")
		if cover() != nil {
			t.Fatal("a read token wrote")
		}
		// A cover alone is a change; the call that changes nothing is still refused.
		up(rev).refused(t, "invalid")
	})
}

// page_tag keeps what it does not change: a non-text item of a hand-written
// tags list stays, and a single string stays a string while it is the only item.
func TestMCPTagKeepsOtherItemsAndTheForm(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		e := newMCP(t, a)
		pg := e.create(t, map[string]any{"title": "Doc", "body": "x\n"})
		id := pg["id"].(string)
		file := filepath.Join(a.dir, "spaces", e.sid, filepath.FromSlash(pg["path"].(string)))
		write := func(tags string) {
			t.Helper()
			if err := os.WriteFile(file, []byte("---\nid: "+id+"\ntitle: Doc\ntags: "+tags+"\n---\nx\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		header := func() string { return e.restPage(t, id)["header"].(string) }
		tag := func(kv ...any) { t.Helper(); e.w.tool("page_tag", e.args(append([]any{"id", id}, kv...)...)).ok(t) }

		// A map in the list stays, whichever tag is added or removed.
		write("[a, {k: v}, b]")
		tag("add", []string{"c"}, "remove", []string{"a"})
		if h := header(); !strings.Contains(h, "k: v") || !strings.Contains(h, "b") || !strings.Contains(h, "c") || strings.Contains(h, "- a") {
			t.Fatalf("%q", h)
		}
		// A single string stays a string when it is unchanged and the one item.
		write("x")
		tag("remove", []string{"zzz"})
		if h := header(); !strings.Contains(h, "tags: x\n") {
			t.Fatalf("%q", h)
		}
		// Removing it and adding one gives a list; adding to it too.
		tag("add", []string{"y"})
		if h := header(); strings.Contains(h, "tags: x\n") || !strings.Contains(h, "x") || !strings.Contains(h, "y") {
			t.Fatalf("%q", h)
		}
		// Removing a tag next to a non-text item keeps the field.
		write("[a, {n: 7}]")
		tag("remove", []string{"a"})
		if h := header(); !strings.Contains(h, "tags") || !strings.Contains(h, ": 7") {
			t.Fatalf("%q", h)
		}
	})
}
