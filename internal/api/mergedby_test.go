package api_test

import (
	"fmt"
	"strings"
	"testing"
)

const mergedByPage = "one\n\ntwo\n\nthree\n\nfour\n"

// mergedNames is "name/id" of mergedBy in an answer, in its order; an answer
// never has an author's address.
func mergedNames(t *testing.T, raw string, v map[string]any) string {
	t.Helper()
	if strings.Contains(raw, "users.petalbook") || strings.Contains(raw, "@") {
		t.Fatalf("an address in %s", raw)
	}
	list, _ := v["mergedBy"].([]any)
	var out []string
	for _, p := range list {
		m := p.(map[string]any)
		id, _ := m["id"].(string)
		if m["at"] == "" {
			t.Fatal(raw)
		}
		out = append(out, fmt.Sprintf("%s/%s", m["name"], id))
	}
	return strings.Join(out, " ")
}

// A merged save names who changed the page, as the history does; what the
// server applied says it again to whoever asks once more.
func TestAMergedSaveNamesWhoChangedThePage(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		ann := a.setup("kazuha", pw)
		bo, cy := a.addUser("mio", pw, "member"), a.addUser("rin", pw, "member")
		sid := ann.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		for _, u := range []string{"mio", "rin"} {
			ann.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": u, "role": "editor"}).want(t, 201, "")
		}
		boID, cyID := mustUserID(t, a, "mio"), mustUserID(t, a, "rin")
		p := ann.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "T"}, "body": mergedByPage}).want(t, 201, "").body
		url := "/api/spaces/" + sid + "/pages/" + p["id"].(string)

		one := bo.do("PUT", url, draftBody(p["rev"], "T", "one\n\ntwo, b\n\nthree\n\nfour\n")).want(t, 200, "")
		cy.do("PUT", url, draftBody(one.body["rev"], "T", "one\n\ntwo, b\n\nthree, c\n\nfour\n")).want(t, 200, "")
		history := ann.do("GET", url+"/history", nil).want(t, 200, "").raw

		ann.draft(url, p["rev"], "T", "one, a\n\ntwo\n\nthree\n\nfour\n").want(t, 200, "")
		version := ann.versions[url]
		done := ann.commit(url).want(t, 200, "")
		names := mergedNames(t, done.raw, done.body)
		got := strings.Fields(strings.NewReplacer("/"+boID, "", "/"+cyID, "").Replace(names))
		if done.body["merged"] != true || !strings.HasSuffix(names, "/"+boID) || !strings.Contains(names, "/"+cyID+" ") || len(got) != 2 || done.body["mergedSelf"] != nil || done.body["mergedAt"] == nil {
			t.Fatalf("%q %s", names, done.raw)
		}
		for _, name := range got {
			if !strings.Contains(history+ann.do("GET", url+"/history", nil).raw, `"author":"`+name+`"`) {
				t.Fatalf("%q is no name of the history", name)
			}
		}
		// The answer was lost: the same, in the refusal and on the page.
		again := ann.do("POST", url+"/commit", map[string]any{"version": version}).want(t, 409, "conflict")
		page := ann.do("GET", url, nil).want(t, 200, "")
		for _, r := range []result{again, page} {
			c, _ := r.body["committed"].(map[string]any)
			if c == nil || mergedNames(t, r.raw, c) != names || c["mergedAt"] != done.body["mergedAt"] {
				t.Fatalf("want %q in %s", names, r.raw)
			}
		}

		// A person who is deleted stays in the history by name, and has no account to point to.
		ann.do("DELETE", "/api/users/"+boID, nil).want(t, 200, "")
		page = ann.do("GET", url, nil).want(t, 200, "")
		after := mergedNames(t, page.raw, page.body["committed"].(map[string]any))
		if after != strings.Replace(names, "/"+boID, "/", 1) {
			t.Fatalf("before %q, after %q", names, after)
		}
	})
}

// A view as a person is told nothing of what was merged into their draft.
func TestAViewAsAPersonSaysNothingOfAMerge(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newViewAsFx(t, a)
		sid := f.memA.do("POST", "/api/spaces", map[string]any{"name": "Two"}).want(t, 201, "").body["id"].(string)
		f.memA.do("POST", spacePath(sid)+"/members", map[string]any{"username": "adm-a", "role": "editor"}).want(t, 201, "")
		p := newPage(t, f.memA, sid, "Merged")
		url := spacePath(sid) + "/pages/" + p["id"].(string)
		start := f.memA.do("PUT", url, draftBody(p["rev"], "Merged", mergedByPage)).want(t, 200, "")
		f.admA.do("PUT", url, draftBody(start.body["rev"], "Merged", "one\n\ntwo, b\n\nthree\n\nfour\n")).want(t, 200, "")
		// start is in the history once another person has saved after it.
		f.memA.draft(url, start.body["rev"], "Merged", "one, a\n\ntwo\n\nthree\n\nfour\n").want(t, 200, "")
		done := f.memA.commit(url).want(t, 200, "")
		if done.body["merged"] != true {
			t.Fatal(done.raw)
		}
		as := []string{viewAsHeader, f.start(t, f.root, f.userA)}
		seen := f.root.do("GET", url, nil, as...).want(t, 200, "")
		if strings.Contains(seen.raw, "merged") || strings.Contains(seen.raw, "committed") {
			t.Fatal(seen.raw)
		}
		f.root.do("PUT", url, draftBody(start.body["rev"], "Merged", "x\n"), as...).want(t, 403, "view_as_read_only")
	})
}
