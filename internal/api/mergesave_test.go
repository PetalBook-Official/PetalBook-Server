package api_test

import (
	"context"
	"testing"

	"petalbook.app/core/client/drafts"
	"petalbook.app/core/client/userstate"
	"petalbook.app/server/internal/store"
)

const mergePage = "one\n\ntwo\n\nthree\n"

// Two people who change different paragraphs of a page lose nothing; the same
// paragraph is a question. (Core's merge, through the server's routes.)
func TestSavesOfTwoPeopleAreMerged(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		first := a.setup("kazuha", pw)
		second := a.addUser("mio", pw, "member")
		sid := first.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		first.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "mio", "role": "editor"}).want(t, 201, "")
		// Each author's changes are a commit of their own, so the text the second
		// person starts from is in the history when the first has saved.
		p := second.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "T"}, "body": mergePage}).want(t, 201, "").body
		url := "/api/spaces/" + sid + "/pages/" + p["id"].(string)

		first.do("PUT", url, draftBody(p["rev"], "T", "one, changed\n\ntwo\n\nthree\n")).want(t, 200, "")
		// The other's draft, on the old rev, is shown merged.
		st := second.draft(url, p["rev"], "T", "one\n\ntwo\n\nthree, changed\n").want(t, 200, "")
		if st.body["stale"] != false {
			t.Fatal(st.raw)
		}
		g := second.do("GET", url, nil).want(t, 200, "")
		if d := g.body["draft"].(map[string]any); d["merged"] != true || d["body"] != "one, changed\n\ntwo\n\nthree, changed\n" || d["baseRev"] != g.body["rev"] {
			t.Fatal(g.raw)
		}
		r := second.do("PUT", url, draftBody(p["rev"], "T", "one\n\ntwo\n\nthree, changed\n")).want(t, 200, "")
		if r.body["merged"] != true || r.body["body"] != "one, changed\n\ntwo\n\nthree, changed\n" || r.body["textRev"] == r.body["rev"] {
			t.Fatal(r.raw)
		}
		// The same paragraph, from the first rev.
		c := second.do("PUT", url, draftBody(p["rev"], "T", "one, otherwise\n\ntwo\n\nthree\n")).want(t, 409, "conflict")
		if cur := c.body["current"].(map[string]any); cur["rev"] != r.body["rev"] {
			t.Fatal(c.raw)
		}
	})
}

// A draft that was being applied when the server stopped: the next start removes
// it when the file has its text, and otherwise holds it for its person, who can
// still choose it.
func TestADraftThatWasBeingAppliedIsSettledAtStart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ctx := context.Background()
		c := a.setup("kazuha", pw)
		written, wp := draftPage(t, c, "Written", mergePage)
		unwritten, up := draftPage(t, c, "Unwritten", mergePage)
		const text = "one, typed\n\ntwo\n\nthree\n"
		c.draft(written, wp["rev"], "Written", text).want(t, 200, "")
		c.draft(unwritten, up["rev"], "Unwritten", text).want(t, 200, "")
		// The server marked both, wrote the first and stopped.
		for _, page := range []map[string]any{wp, up} {
			var user, version, space string
			if err := a.st.Q().QueryRow(ctx, `SELECT space_id, user_id, version FROM drafts WHERE page_id = ?`, page["id"]).Scan(&space, &user, &version); err != nil {
				t.Fatal(err)
			}
			d := userstate.Draft{SpaceID: space, PageID: page["id"].(string), UserID: user, Version: version}
			if err := userstate.ApplyDraft(ctx, a.st.Q(), &d); err != nil {
				t.Fatal(err)
			}
		}
		c.do("PUT", written, draftBody(wp["rev"], "Written", text)).want(t, 200, "")

		started, err := drafts.New(ctx, a.st, a.mgr, drafts.Config{Now: a.clock.Now}, nil)
		if err != nil {
			t.Fatal(err)
		}
		started.Sweep(ctx)

		if g := c.do("GET", written, nil).want(t, 200, ""); g.body["draft"] != nil {
			t.Fatal(g.raw)
		}
		g := c.do("GET", unwritten, nil).want(t, 200, "")
		if d, _ := g.body["draft"].(map[string]any); d == nil || d["stale"] != true || g.body["body"] != mergePage {
			t.Fatal(g.raw)
		}
		held, err := store.ListHeldDrafts(ctx, a.st.Q())
		if err != nil || len(held) != 1 || held[0].PageID != up["id"] {
			t.Fatalf("%+v %v", held, err)
		}
		c.commit(unwritten).want(t, 409, "conflict")
		m := draftBody(up["rev"], "Unwritten", text)
		m["prev"], m["chosen"] = c.versions[unwritten], true
		if r := c.do("PUT", unwritten+"/draft", m).want(t, 200, ""); r.body["stale"] != false {
			t.Fatal(r.raw)
		}
	})
}
