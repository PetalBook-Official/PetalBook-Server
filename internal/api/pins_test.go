package api_test

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pageIDs(items any) []string {
	var out []string
	for _, it := range items.([]any) {
		out = append(out, it.(map[string]any)["id"].(string))
	}
	return out
}

// Pins over the API: the pinned section comes first on the first page only,
// every page leaves the pinned ones out of its rows, the flag shows wherever
// the page is listed, and the writes are checked.
func TestFolderPinsListingFlagAndWrites(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := spacePath(tm.sid)
		var ids []string
		for i := 0; i < 7; i++ {
			p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "文案", "meta": map[string]any{"title": fmt.Sprintf("P%d", i), "tags": []string{"t"}}, "body": "x\n"}).want(t, 201, "").body
			ids = append(ids, p["id"].(string))
		}
		other := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "别处", "meta": map[string]any{"title": "O"}, "body": "x\n"}).want(t, 201, "").body["id"].(string)
		pin := func(c *client, body map[string]any) result { return c.do("POST", base+"/folders/pins", body) }

		// Who.
		pin(tm.viewer, map[string]any{"folder": "文案", "pin": ids[0]}).want(t, 403, "no_permission")
		pin(tm.outsider, map[string]any{"folder": "文案", "pin": ids[0]}).want(t, 404, "not_found")
		tm.viewer.do("PUT", base+"/folders/pins", map[string]any{"folder": "文案", "baseRev": "x", "pins": []string{}}).want(t, 403, "no_permission")

		// What is refused.
		pin(tm.editor, map[string]any{"folder": "文案", "pin": other}).want(t, 400, "invalid")
		pin(tm.editor, map[string]any{"folder": "文案", "pin": "nope"}).want(t, 400, "invalid")
		pin(tm.editor, map[string]any{"folder": "没有", "pin": ids[0]}).want(t, 404, "not_found")
		pin(tm.editor, map[string]any{"folder": "文案"}).want(t, 400, "invalid")
		pin(tm.editor, map[string]any{"folder": "文案", "pin": ids[0], "unpin": ids[1]}).want(t, 400, "invalid")

		// Pin three, the last one ahead of the first.
		pin(tm.editor, map[string]any{"folder": "文案", "pin": ids[5]}).want(t, 200, "")
		pin(tm.editor, map[string]any{"folder": "文案", "pin": ids[3]}).want(t, 200, "")
		r := pin(tm.editor, map[string]any{"folder": "文案", "pin": ids[6], "before": ids[5]}).want(t, 200, "")
		want := []string{ids[6], ids[5], ids[3]}
		if got := strs(r.body["pins"]); strings.Join(got, ",") != strings.Join(want, ",") || r.body["folder"] != "文案" || r.body["rev"] == "" {
			t.Fatal(r.raw)
		}
		rev := r.body["rev"].(string)
		// Again: nothing changes.
		if r2 := pin(tm.editor, map[string]any{"folder": "文案", "pin": ids[5]}).want(t, 200, ""); r2.body["rev"] != rev {
			t.Fatal(r2.raw)
		}

		// The first page of the listing has the pinned section and leaves them out of the rows; so does every page after it.
		list := func(c *client, q string) map[string]any {
			return c.do("GET", base+"/pages?folder="+url.QueryEscape("文案")+q, nil).want(t, 200, "").body
		}
		first := list(tm.viewer, "&pins=first&limit=2&sort=title")
		if got := pageIDs(first["pinned"]); strings.Join(got, ",") != strings.Join(want, ",") || first["pinsRev"] != rev {
			t.Fatal(first)
		}
		for _, it := range first["pinned"].([]any) {
			if it.(map[string]any)["pinned"] != true {
				t.Fatalf("a pinned row without the flag: %v", it)
			}
		}
		seen := map[string]bool{}
		cur := first
		pages := 0
		for {
			pages++
			for _, id := range pageIDs(cur["items"]) {
				for _, p := range want {
					if id == p {
						t.Fatalf("a pinned page is in the rows: %v", cur)
					}
				}
				seen[id] = true
			}
			next, _ := cur["next"].(string)
			if next == "" {
				break
			}
			cur = list(tm.viewer, "&pins=first&limit=2&sort=title&cursor="+url.QueryEscape(next))
			if _, has := cur["pinned"]; has {
				t.Fatal("a later page has the pinned section")
			}
			if pages > 10 {
				t.Fatal("no end")
			}
		}
		if len(seen) != 4 {
			t.Fatalf("the rows of all pages are %v, want the 4 that are not pinned", seen)
		}

		// Without pins=first, the pinned page is in its place with the flag.
		plain := list(tm.viewer, "")
		if len(pageIDs(plain["items"])) != 7 {
			t.Fatal(plain)
		}
		if _, has := plain["pinned"]; has {
			t.Fatal("a pinned section nobody asked for")
		}
		flags := map[string]bool{}
		for _, it := range plain["items"].([]any) {
			m := it.(map[string]any)
			flags[m["id"].(string)], _ = m["pinned"].(bool)
		}
		if !flags[ids[5]] || flags[ids[0]] {
			t.Fatalf("%v", flags)
		}
		// In a tag listing too, and on the page.
		tl := tm.viewer.do("GET", base+"/pages?tag=t", nil).want(t, 200, "").body
		n := 0
		for _, it := range tl["items"].([]any) {
			if it.(map[string]any)["pinned"] == true {
				n++
			}
		}
		if n != 3 {
			t.Fatalf("%d flagged in the tag listing", n)
		}
		if g := tm.viewer.do("GET", base+"/pages/"+ids[3], nil).want(t, 200, ""); g.body["pinned"] != true {
			t.Fatal(g.raw)
		}
		if g := tm.viewer.do("GET", base+"/pages/"+ids[0], nil).want(t, 200, ""); g.body["pinned"] != nil {
			t.Fatal(g.raw)
		}

		// pins=first is for a folder's own listing only.
		for _, q := range []string{"&pins=first&q=x", "&pins=first&tag=t", "&pins=first&recursive=true", "&pins=first&updatedFrom=2020-01-01",
			"&pins=first&filter=" + url.QueryEscape(`[{"key":"status","op":"eq","values":["a"]}]`), "&pins=other"} {
			tm.viewer.do("GET", base+"/pages?folder="+url.QueryEscape("文案")+q, nil).want(t, 400, "invalid")
		}
		// Properties are fine (a typed folder's table asks for them); only the rows carry them.
		withProps := list(tm.viewer, "&pins=first&props=1")
		if _, has := withProps["pinned"].([]any)[0].(map[string]any)["props"]; has {
			t.Fatal("a pinned summary with props")
		}
		tm.viewer.do("GET", base+"/pages?pins=first", nil).want(t, 400, "invalid")
		tm.viewer.do("GET", base+"/pages?tag=t&pins=first", nil).want(t, 400, "invalid")

		// Reorder: a stale rev is refused with how the pins are now.
		put := func(c *client, rev string, pins []string) result {
			return c.do("PUT", base+"/folders/pins", map[string]any{"folder": "文案", "baseRev": rev, "pins": pins})
		}
		r = put(tm.editor, rev, []string{ids[3], ids[6], ids[5]}).want(t, 200, "")
		if strings.Join(strs(r.body["pins"]), ",") != strings.Join([]string{ids[3], ids[6], ids[5]}, ",") {
			t.Fatal(r.raw)
		}
		r = put(tm.editor, rev, []string{ids[5], ids[6], ids[3]}).want(t, 409, "conflict")
		cur2 := r.body["current"].(map[string]any)
		if len(strs(cur2["pins"])) != 3 || cur2["rev"] != r.body["current"].(map[string]any)["rev"] || cur2["rev"] == rev {
			t.Fatal(r.raw)
		}
		put(tm.editor, cur2["rev"].(string), []string{ids[3]}).want(t, 400, "invalid")

		// The limit.
		for i := 0; i < 20; i++ {
			p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "多", "meta": map[string]any{"title": fmt.Sprintf("M%d", i)}, "body": "x\n"}).want(t, 201, "").body
			pin(tm.editor, map[string]any{"folder": "多", "pin": p["id"]}).want(t, 200, "")
		}
		p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "多", "meta": map[string]any{"title": "M20"}, "body": "x\n"}).want(t, 201, "").body
		r = pin(tm.editor, map[string]any{"folder": "多", "pin": p["id"]}).want(t, 409, "pin_limit")
		if r.body["current"].(map[string]any)["max"] != float64(20) {
			t.Fatal(r.raw)
		}

		// Unpin.
		r = pin(tm.editor, map[string]any{"folder": "文案", "unpin": ids[3]}).want(t, 200, "")
		if strings.Join(strs(r.body["pins"]), ",") != strings.Join([]string{ids[6], ids[5]}, ",") {
			t.Fatal(r.raw)
		}
		pin(tm.editor, map[string]any{"folder": "文案", "unpin": ids[3]}).want(t, 200, "")
	})
}

// A folder whose pins were written by hand, more of them than a folder may
// gain over the API, can still be put in order: the limit is on adding a pin,
// and a reorder adds none.
func TestFolderWithMorePinsThanTheLimitCanBeReordered(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := spacePath(tm.sid)
		var ids []string
		for i := 0; i < 25; i++ {
			p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "手写", "meta": map[string]any{"title": fmt.Sprintf("H%d", i)}, "body": "x\n"}).want(t, 201, "").body
			ids = append(ids, p["id"].(string))
		}
		file := filepath.Join(a.dir, "spaces", tm.sid, ".petalbook", "space.yml")
		old, err := os.ReadFile(file)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if strings.Contains(string(old), "folders:") {
			t.Fatalf("the space has folder entries already:\n%s", old)
		}
		yml := string(old) + "folders:\n  手写:\n    pins:\n"
		for _, id := range ids {
			yml += "      - " + id + "\n"
		}
		if err := os.WriteFile(file, []byte(yml), 0o644); err != nil {
			t.Fatal(err)
		}
		first := tm.editor.do("GET", base+"/pages?folder="+url.QueryEscape("手写")+"&pins=first", nil).want(t, 200, "").body
		if got := pageIDs(first["pinned"]); len(got) != 25 {
			t.Fatalf("%d pinned", len(got))
		}
		rev := first["pinsRev"].(string)
		reversed := make([]string, len(ids))
		for i, id := range ids {
			reversed[len(ids)-1-i] = id
		}
		r := tm.editor.do("PUT", base+"/folders/pins", map[string]any{"folder": "手写", "baseRev": rev, "pins": reversed}).want(t, 200, "")
		if strings.Join(strs(r.body["pins"]), ",") != strings.Join(reversed, ",") {
			t.Fatal(r.raw)
		}
		// Adding one is still held to the limit.
		p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "手写", "meta": map[string]any{"title": "new"}, "body": "x\n"}).want(t, 201, "").body
		tm.editor.do("POST", base+"/folders/pins", map[string]any{"folder": "手写", "pin": p["id"]}).want(t, 409, "pin_limit")
	})
}

// A walk through the pages of a listing with pins=first agrees with the pinned
// section its first page gave: when the pins change in between, the next page
// is 409 conflict with the rev they have now, so the client starts again from
// the first page instead of losing a page that was pinned meanwhile (in
// neither the section nor the rows) or showing one that was unpinned twice.
func TestPinsFirstPagingStartsAgainWhenThePinsChanged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		base := spacePath(tm.sid)
		var ids []string
		for i := 0; i < 6; i++ {
			p := tm.editor.do("POST", base+"/pages", map[string]any{"folder": "翻页", "meta": map[string]any{"title": fmt.Sprintf("P%d", i)}, "body": "x\n"}).want(t, 201, "").body
			ids = append(ids, p["id"].(string))
		}
		pin := func(body map[string]any) result {
			return tm.editor.do("POST", base+"/folders/pins", body).want(t, 200, "")
		}
		pin(map[string]any{"folder": "翻页", "pin": ids[0]})
		list := func(q string) result {
			return tm.viewer.do("GET", base+"/pages?folder="+url.QueryEscape("翻页")+"&pins=first&limit=2&sort=title"+q, nil)
		}
		first := list("").want(t, 200, "").body
		next := first["next"].(string)
		// Unchanged pins: the next page is there.
		list("&cursor="+url.QueryEscape(next)).want(t, 200, "")

		// Somebody pins a page that sorts onto a later page.
		now := pin(map[string]any{"folder": "翻页", "pin": ids[4]}).body["rev"]
		r := list("&cursor="+url.QueryEscape(next)).want(t, 409, "conflict")
		if cur, _ := r.body["current"].(map[string]any); cur == nil || cur["pinsRev"] != now {
			t.Fatal(r.raw)
		}
		// From the start again, the walk is whole: every page once, in the section or in the rows.
		again := list("").want(t, 200, "").body
		seen := map[string]int{}
		for _, id := range pageIDs(again["pinned"]) {
			seen[id]++
		}
		cur := again
		for n := 0; ; n++ {
			for _, id := range pageIDs(cur["items"]) {
				seen[id]++
			}
			nx, _ := cur["next"].(string)
			if nx == "" {
				break
			}
			if n > 10 {
				t.Fatal("no end")
			}
			cur = list("&cursor="+url.QueryEscape(nx)).want(t, 200, "").body
		}
		if len(seen) != 6 {
			t.Fatalf("%v", seen)
		}
		for id, n := range seen {
			if n != 1 {
				t.Fatalf("%s listed %d times", id, n)
			}
		}

		// An unpin in between is the same.
		next = again["next"].(string)
		pin(map[string]any{"folder": "翻页", "unpin": ids[0]})
		list("&cursor="+url.QueryEscape(next)).want(t, 409, "conflict")

		// A cursor of the listing without pins=first is not one of this listing.
		plain := tm.viewer.do("GET", base+"/pages?folder="+url.QueryEscape("翻页")+"&limit=2&sort=title", nil).want(t, 200, "").body
		list("&cursor="+url.QueryEscape(plain["next"].(string))).want(t, 400, "invalid")
	})
}
