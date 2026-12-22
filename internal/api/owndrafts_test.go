package api_test

import (
	"context"
	"path"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/tokens"
)

// draftMark is in every text of the drafts these tests store, and in no file.
const draftMark = "zzdraftonly"

// draftedPages are two pages of a space, the second linking to the first, both
// with a draft of the client's person.
func draftedPages(t *testing.T, c *client, sid string) (target, linker map[string]any) {
	t.Helper()
	link := func(p map[string]any) string {
		return "[x](" + path.Base(p["path"].(string)) + " \"" + p["id"].(string) + "\")\n"
	}
	create := func(title, body string) map[string]any {
		return c.do("POST", spacePath(sid)+"/pages", map[string]any{"meta": map[string]any{"title": title}, "body": body}).want(t, 201, "").body
	}
	target = create("Target", "needle target\n")
	linker = create("Linker", "needle "+link(target))
	for _, d := range []struct {
		p    map[string]any
		body string
	}{{target, draftMark + " body\n"}, {linker, draftMark + " " + link(target)}} {
		c.do("PUT", spacePath(sid)+"/pages/"+d.p["id"].(string)+"/draft", draftBody(d.p["rev"], draftMark+" title", d.body)).want(t, 200, "")
	}
	return target, linker
}

// draftReads are the reads of a space that can answer with a draft, or with
// something derived from one.
func draftReads(sid, target, linker string) []string {
	base := spacePath(sid)
	return []string{
		base + "/pages/" + target,
		base + "/pages/" + linker + "/links",
		base + "/pages/" + target + "/backlinks",
		base + "/pages",
		base + "/pages?recent=1&body=1",
		base + "/pages?q=needle",
		base + "/pages?sort=title",
		base + "/tree",
		base + "/pages?q=" + draftMark,
		"/api/search?q=needle",
		"/api/search?q=" + draftMark,
	}
}

func noDraft(t *testing.T, c *client, urls []string, extra ...string) {
	t.Helper()
	for _, u := range urls {
		r := c.do("GET", u, nil, extra...).want(t, 200, "")
		if strings.Contains(r.raw, draftMark) || strings.Contains(r.raw, `"draft":`) || strings.Contains(r.raw, `"committed":`) || strings.Contains(r.raw, `"drafts":`) {
			t.Errorf("%s reads a draft: %s", u, r.raw)
		}
	}
}

// A token reads no draft, on the routes or through MCP; the person's own
// session reads theirs, and nobody else's does.
func TestATokenReadsNoDraft(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		target, linker := draftedPages(t, tm.editor, tm.sid)
		id, linkerID := target["id"].(string), linker["id"].(string)
		tm.editor.do("POST", spacePath(tm.sid)+"/favorites", map[string]any{"kind": "page", "target": id}).want(t, 200, "")
		urls := append(draftReads(tm.sid, id, linkerID), spacePath(tm.sid)+"/favorites")

		// The person's own.
		for _, u := range []string{spacePath(tm.sid) + "/pages/" + id, spacePath(tm.sid) + "/pages", spacePath(tm.sid) + "/pages?q=needle",
			spacePath(tm.sid) + "/pages/" + id + "/backlinks", spacePath(tm.sid) + "/pages/" + linkerID + "/links", spacePath(tm.sid) + "/favorites",
			spacePath(tm.sid) + "/pages?q=" + draftMark, "/api/search?q=" + draftMark} {
			if r := tm.editor.do("GET", u, nil).want(t, 200, ""); !strings.Contains(r.raw, draftMark) {
				t.Errorf("%s: the person's own draft is not there: %s", u, r.raw)
			}
		}
		noDraft(t, tm.owner, draftReads(tm.sid, id, linkerID))

		_, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		tk := a.bearer(secret, "")
		noDraft(t, tk, urls)
		for _, c := range []struct {
			tool string
			args map[string]any
		}{
			{"page_get", map[string]any{"space": tm.sid, "id": id}},
			{"page_backlinks", map[string]any{"space": tm.sid, "id": id}},
			{"pages_query", map[string]any{"space": tm.sid}},
			{"pages_search", map[string]any{"space": tm.sid, "q": "needle"}},
			{"pages_search_all", map[string]any{"q": "needle"}},
		} {
			if r := tk.tool(c.tool, c.args).ok(t); strings.Contains(r.r.raw, draftMark) {
				t.Errorf("%s reads a draft: %s", c.tool, r.r.raw)
			}
		}

		// A save through the token answers with the file, and the person keeps
		// their draft, now behind the file.
		saved := tk.do("PUT", spacePath(tm.sid)+"/pages/"+id, map[string]any{"baseRev": target["rev"], "meta": map[string]any{"title": "Target"}, "body": "by the token\n"}).want(t, 200, "")
		if strings.Contains(saved.raw, draftMark) {
			t.Errorf("a save through a token answers with the draft: %s", saved.raw)
		}
		d, _ := tm.editor.do("GET", spacePath(tm.sid)+"/pages/"+id, nil).want(t, 200, "").body["draft"].(map[string]any)
		if d == nil || d["body"] != draftMark+" body\n" || d["stale"] != true {
			t.Errorf("the draft after a save through a token: %v", d)
		}
	})
}

// The single-user server's person reads their draft; a token of theirs does not.
func TestATokenReadsNoDraftInSingleUserMode(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := api.NewTokens(tokens.Config{Store: f.opts.Store}, nil)
	_, secret, err := svc.Create(context.Background(), tokens.CreateParams{UserID: store.LocalUserID, Name: "cli", Access: "read", Spaces: []string{"default"}, ExpiresIn: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	h := api.New(api.Options{Store: f.opts.Store, Spaces: f.opts.Spaces, Drafts: f.opts.Drafts, Tokens: svc, Version: "test-1"})
	t.Cleanup(h.Close)
	f.h = h
	code, p, raw := f.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "Target"}, "body": "x\n"})
	if code != 201 {
		t.Fatal(raw)
	}
	url := base + "/pages/" + p["id"].(string)
	if code, _, raw := f.do("PUT", url+"/draft", draftBody(p["rev"], draftMark, draftMark+"\n")); code != 200 {
		t.Fatal(raw)
	}
	for _, u := range []string{url, base + "/pages", base + "/pages?q=" + draftMark, "/api/search?q=" + draftMark} {
		if code, _, raw := f.do("GET", u, nil); code != 200 || !strings.Contains(raw, draftMark) {
			t.Errorf("%s: the person's own draft is not there: %d %s", u, code, raw)
		}
		if code, _, raw := f.do("GET", u, nil, "Authorization", "Bearer "+secret); code != 200 || strings.Contains(raw, draftMark) {
			t.Errorf("%s with a token: %d %s", u, code, raw)
		}
	}
}

// An administrator's view as a person reads none of the person's drafts.
func TestAViewAsAPersonReadsNoDraft(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewAsFx(t, a)
		target, linker := draftedPages(t, f.memA, f.spaceA)
		as := []string{viewAsHeader, f.start(t, f.root, f.userA)}
		var urls []string
		for _, u := range draftReads(f.spaceA, target["id"].(string), linker["id"].(string)) {
			if !strings.HasPrefix(u, "/api/search") { // not a route of a view
				urls = append(urls, u)
			}
		}
		noDraft(t, f.root, urls, as...)
	})
}
