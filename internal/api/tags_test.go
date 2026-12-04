package api_test

import (
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

func tagURL(base, tag string, pages int) string {
	return base + "/tags?tag=" + url.QueryEscape(tag) + "&pages=" + strconv.Itoa(pages)
}

func tagMap(t *testing.T, c *client, base string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, it := range c.do("GET", base+"/tags", nil).want(t, 200, "").body["tags"].([]any) {
		m := it.(map[string]any)
		out[m["tag"].(string)] = m
	}
	return out
}

func favTargets(t *testing.T, c *client, base string) []string {
	t.Helper()
	var out []string
	for _, it := range c.do("GET", base+"/favorites", nil).want(t, 200, "").body["items"].([]any) {
		out = append(out, it.(map[string]any)["target"].(string))
	}
	return out
}

// Rename, merge and delete of tags over the API: the counts and colours, the
// confirmation of the count, who may do it, the favourites of a tag's views,
// and a draft that was stored before the rename.
func TestRenameMergeAndDeleteTags(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := spacePath(tm.sid)
		mk := func(title string, tags ...string) map[string]any {
			return tm.editor.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": title, "tags": tags}, "body": "x\n"}).want(t, 201, "").body
		}
		p1 := mk("甲", "旧", "留")
		mk("乙", "旧", "新")
		mk("丙", "旧")
		mk("丁", "留")
		tm.editor.do("PUT", base+"/tags/"+url.PathEscape("旧"), map[string]any{"color": "red"}).want(t, 200, "")
		tm.editor.do("PUT", base+"/tags/"+url.PathEscape("新"), map[string]any{"color": "blue"}).want(t, 200, "")
		rev := tm.owner.do("GET", base+"/views?tag="+url.QueryEscape("旧"), nil).want(t, 200, "").body["rev"]
		v := tm.owner.do("PUT", base+"/views", map[string]any{"tag": "旧", "baseRev": rev, "views": []any{map[string]any{"name": "旧视图", "layout": "list"}}}).want(t, 200, "")
		viewID := v.body["views"].([]any)[0].(map[string]any)["id"].(string)
		for _, c := range []*client{tm.owner, tm.viewer} {
			c.do("POST", base+"/favorites", map[string]any{"kind": "view", "target": "tag:旧#" + viewID}).want(t, 200, "")
		}

		tags := tagMap(t, tm.viewer, base)
		if tags["旧"]["pages"] != float64(3) || tags["旧"]["color"] != "red" || !rfc3339.MatchString(tags["旧"]["updated"].(string)) {
			t.Fatalf("%v", tags["旧"])
		}

		// Who: an editor may, a viewer may not, an outsider does not see the space.
		rename := func(c *client, body map[string]any) result { return c.do("POST", base+"/tags/rename", body) }
		rename(tm.viewer, map[string]any{"from": "旧", "to": "改名", "pages": 3}).want(t, 403, "no_permission")
		tm.viewer.do("DELETE", tagURL(base, "旧", 3), nil).want(t, 403, "no_permission")
		rename(tm.outsider, map[string]any{"from": "旧", "to": "改名", "pages": 3}).want(t, 404, "not_found")

		// What is refused.
		rename(tm.editor, map[string]any{"from": "旧", "to": "改名"}).want(t, 400, "invalid")                // no count
		rename(tm.editor, map[string]any{"from": "旧", "to": "旧", "pages": 3}).want(t, 400, "invalid")     // same
		rename(tm.editor, map[string]any{"from": "旧", "to": "  ", "pages": 3}).want(t, 400, "invalid")    // blank
		rename(tm.editor, map[string]any{"from": "没有", "to": "改名", "pages": 0}).want(t, 404, "not_found") // none
		r := rename(tm.editor, map[string]any{"from": "旧", "to": "改名", "pages": 2}).want(t, 409, "tag_changed")
		if r.body["current"].(map[string]any)["pages"] != float64(3) {
			t.Fatal(r.raw)
		}
		r = rename(tm.editor, map[string]any{"from": "旧", "to": "新", "pages": 3}).want(t, 409, "exists")
		if r.body["current"].(map[string]any)["pages"] != float64(1) {
			t.Fatal(r.raw)
		}
		if tagMap(t, tm.editor, base)["旧"]["pages"] != float64(3) {
			t.Fatal("a refusal changed something")
		}

		// A draft stored before the rename: not stale after it, and its commit keeps the new tag.
		pid := p1["id"].(string)
		purl := base + "/pages/" + pid
		tm.editor.do("PUT", purl+"/draft", map[string]any{"baseRev": p1["rev"], "meta": map[string]any{"title": "甲", "tags": []string{"旧", "留"}}, "body": "x\n\n草稿。\n"}).want(t, 200, "")

		// Rename.
		r = rename(tm.editor, map[string]any{"from": "旧", "to": "改名", "pages": 3}).want(t, 200, "")
		if r.body["pages"] != float64(3) || r.body["merged"] != false || r.body["color"] != "red" || r.body["views"] != float64(1) || len(r.body["skipped"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		tags = tagMap(t, tm.editor, base)
		if _, has := tags["旧"]; has || tags["改名"]["pages"] != float64(3) || tags["改名"]["color"] != "red" {
			t.Fatalf("%v", tags)
		}
		for _, c := range []*client{tm.owner, tm.viewer} {
			if got := favTargets(t, c, base); len(got) != 1 || got[0] != "tag:改名#"+viewID {
				t.Fatalf("favourites: %v", got)
			}
		}
		g := tm.editor.do("GET", purl, nil).want(t, 200, "")
		d := g.body["draft"].(map[string]any)
		if d["stale"] != false || d["baseRev"] != g.body["rev"] || strings.Join(strs(d["meta"].(map[string]any)["tags"]), ",") != "改名,留" {
			t.Fatalf("draft after the rename: %v", d)
		}
		tm.editor.do("POST", purl+"/commit", map[string]any{"version": d["version"]}).want(t, 200, "")
		b, err := os.ReadFile(filepath.Join(a.dir, "spaces", tm.sid, filepath.FromSlash(g.body["path"].(string))))
		if err != nil || !strings.Contains(string(b), "改名") || strings.Contains(string(b), "旧") || !strings.Contains(string(b), "草稿。") {
			t.Fatalf("%v\n%s", err, b)
		}

		// Merge: the target's colour wins, its pages with both end with one.
		r = rename(tm.editor, map[string]any{"from": "改名", "to": "新", "merge": true, "pages": 3}).want(t, 200, "")
		if r.body["merged"] != true || r.body["color"] != "blue" || r.body["views"] != float64(1) {
			t.Fatal(r.raw)
		}
		tags = tagMap(t, tm.editor, base)
		if tags["新"]["pages"] != float64(3) || tags["新"]["color"] != "blue" || len(tags) != 2 {
			t.Fatalf("%v", tags)
		}
		if got := favTargets(t, tm.owner, base); len(got) != 1 || got[0] != "tag:新#"+viewID {
			t.Fatalf("favourites after the merge: %v", got)
		}

		// Delete.
		tm.editor.do("DELETE", tagURL(base, "新", 2), nil).want(t, 409, "tag_changed")
		r = tm.editor.do("DELETE", tagURL(base, "新", 3), nil).want(t, 200, "")
		if r.body["tag"] != "新" || r.body["pages"] != float64(3) || len(r.body["skipped"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		if tags = tagMap(t, tm.editor, base); len(tags) != 1 || tags["留"]["pages"] != float64(2) {
			t.Fatalf("%v", tags)
		}
		tm.editor.do("DELETE", tagURL(base, "新", 0), nil).want(t, 404, "not_found")
		tm.editor.do("DELETE", base+"/tags?tag=x", nil).want(t, 400, "invalid")
	})
}

// Two renames one after the other (甲 to 乙, then 乙 back to 甲) move the
// favourites of the tag's views in the same order, so they end on the tag the
// views are on, even when the first one's move of the favourites is slow.
func TestFavouritesFollowTagRenamesInTheirOrder(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := spacePath(tm.sid)
		tm.editor.do("POST", base+"/pages", map[string]any{"meta": map[string]any{"title": "页", "tags": []string{"甲"}}, "body": "x\n"}).want(t, 201, "")
		rev := tm.owner.do("GET", base+"/views?tag="+url.QueryEscape("甲"), nil).want(t, 200, "").body["rev"]
		v := tm.owner.do("PUT", base+"/views", map[string]any{"tag": "甲", "baseRev": rev, "views": []any{map[string]any{"name": "视图", "layout": "list"}}}).want(t, 200, "")
		viewID := v.body["views"].([]any)[0].(map[string]any)["id"].(string)
		tm.owner.do("POST", base+"/favorites", map[string]any{"kind": "view", "target": "tag:甲#" + viewID}).want(t, 200, "")

		// The first rename's move of the favourites waits for the second
		// rename to be done, or for half a second if the second has to wait
		// for it.
		started, second := make(chan struct{}), make(chan struct{})
		defer api.SetTagFollowHook(tm.sid, func(from, _ string) {
			if from == "甲" {
				close(started)
				select {
				case <-second:
				case <-time.After(500 * time.Millisecond):
				}
			}
		})()
		first := make(chan int, 1)
		go func() {
			first <- tm.editor.do("POST", base+"/tags/rename", map[string]any{"from": "甲", "to": "乙", "pages": 1}).code
		}()
		<-started
		code := tm.editor.do("POST", base+"/tags/rename", map[string]any{"from": "乙", "to": "甲", "pages": 1}).code
		close(second)
		if c := <-first; c != 200 || code != 200 {
			t.Fatalf("%d %d", c, code)
		}
		if tags := tagMap(t, tm.editor, base); tags["甲"]["pages"] != float64(1) {
			t.Fatalf("%v", tags)
		}
		if got := favTargets(t, tm.owner, base); len(got) != 1 || got[0] != "tag:甲#"+viewID {
			t.Fatalf("favourites: %v", got)
		}
	})
}
