package api_test

import (
	"os"
	"path/filepath"
	"testing"

	"petalbook.app/core/engine/space"
)

// The page and draft routes: a page read with and without a draft, saves and
// their conflicts, a draft's life (stored, replaced, refused, stale, held,
// committed, discarded), a draft based before a link rewrite, header changes,
// deletions of a page, of several and of a folder with the drafts they had,
// and the fixes of the check page.
func TestEnginePagesAndDraftsAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	const sp = "/api/spaces/default"
	send := func(name, method, path, body string, capture map[string]string, headers ...string) parityStep {
		return parityStep{name: name, method: method, path: sp + path, body: body, capture: capture, headers: headers}
	}
	get := func(name, path string, headers ...string) parityStep {
		return parityStep{name: name, method: "GET", path: sp + path, headers: headers}
	}
	pair.run(t, []parityStep{
		send("create a page", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Alpha","status":"open"},"body":"alpha\n"}`, map[string]string{"a": "id", "arev": "rev"}),
		send("create a page to link to", "POST", "/pages", `{"folder":"Notes/Sub","meta":{"title":"Beta"},"body":"beta\n"}`, map[string]string{"b": "id", "brev": "rev"}),
		send("create a page that links", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Links"},"body":"see [Beta](Sub/Beta.md)\n"}`, map[string]string{"l": "id", "lrev": "rev"}),

		get("a page", "/pages/{a}"),
		get("a page with a bad id", "/pages/nope"),
		get("a page that is not there", "/pages/0123456789abcdef0123456789"),
		get("a page in a view as a person", "/pages/{a}", "PetalBook-View-As", "v1"),
		get("a page with a token", "/pages/{a}", "Authorization", "Bearer x"),

		send("save from an old rev", "PUT", "/pages/{a}", `{"baseRev":"old","meta":{"title":"Alpha"},"body":"x\n"}`, nil),
		send("save without a body", "PUT", "/pages/{a}", `{"baseRev":"{arev}","meta":{"title":"Alpha"}}`, nil),
		send("save without a header", "PUT", "/pages/{a}", `{"baseRev":"{arev}","body":"x\n"}`, nil),
		send("save without a rev", "PUT", "/pages/{a}", `{"meta":{"title":"Alpha"},"body":"x\n"}`, nil),
		send("save that is not JSON", "PUT", "/pages/{a}", `{`, nil),
		send("save a page that is not there", "PUT", "/pages/0123456789abcdef0123456789", `{"baseRev":"x","meta":{"title":"N"},"body":"x\n"}`, nil),
		send("save a bad id", "PUT", "/pages/nope", `{"baseRev":"x","meta":{"title":"N"},"body":"x\n"}`, nil),
		send("save", "PUT", "/pages/{a}", `{"baseRev":"{arev}","meta":{"title":"Alpha","status":"open"},"body":"alpha, saved\n"}`, map[string]string{"arev2": "rev"}),

		send("store a draft", "PUT", "/pages/{a}/draft", `{"prev":"","baseRev":"{arev2}","meta":{"title":"Alpha","status":"open"},"body":"draft one\n"}`, map[string]string{"v1": "version"}),
		send("store a draft as if there were none", "PUT", "/pages/{a}/draft", `{"baseRev":"{arev2}","meta":{"title":"Alpha"},"body":"other\n"}`, nil),
		send("store a draft over another version", "PUT", "/pages/{a}/draft", `{"prev":"nope","baseRev":"{arev2}","meta":{"title":"Alpha"},"body":"other\n"}`, nil),
		send("replace the draft", "PUT", "/pages/{a}/draft", `{"prev":"{v1}","baseRev":"{arev2}","meta":{"title":"Alpha","status":"open"},"body":"draft two\n"}`, map[string]string{"v2": "version"}),
		get("a page with a draft", "/pages/{a}"),
		get("a page with a draft, in a view as a person", "/pages/{a}", "PetalBook-View-As", "v1"),
		send("a draft with a NUL", "PUT", "/pages/{a}/draft", `{"prev":"{v2}","baseRev":"{arev2}","meta":{"title":"Alpha"},"body":"a\u0000b"}`, nil),
		send("a draft without a rev", "PUT", "/pages/{a}/draft", `{"prev":"{v2}","meta":{"title":"Alpha"},"body":"x\n"}`, nil),
		send("a draft of a page that is not there", "PUT", "/pages/0123456789abcdef0123456789/draft", `{"baseRev":"x","meta":{"title":"N"},"body":"x\n"}`, nil),
		send("a draft with a token", "PUT", "/pages/{a}/draft", `{"baseRev":"x","meta":{"title":"N"},"body":"x\n"}`, nil, "Authorization", "Bearer x"),

		send("save while a draft is there", "PUT", "/pages/{a}", `{"baseRev":"{arev2}","meta":{"title":"Alpha","status":"open"},"body":"saved past the draft\n"}`, map[string]string{"arev3": "rev"}),
		get("the page and its stale draft", "/pages/{a}"),
		send("commit a stale draft", "POST", "/pages/{a}/commit", `{"version":"{v2}"}`, nil),
		get("the page and its held draft", "/pages/{a}"),
		send("discard the draft at a rev the file has left", "DELETE", "/pages/{a}/draft?version={v2}&rev={arev2}", ``, nil),
		send("discard another version", "DELETE", "/pages/{a}/draft?version=nope", ``, nil),
		send("discard the draft", "DELETE", "/pages/{a}/draft?version={v2}", ``, nil),
		send("discard it again", "DELETE", "/pages/{a}/draft?version={v2}", ``, nil),

		send("store a fresh draft", "PUT", "/pages/{a}/draft", `{"baseRev":"{arev3}","meta":{"title":"Alpha","status":"open"},"body":"to be committed\n"}`, map[string]string{"v3": "version"}),
		send("commit another version", "POST", "/pages/{a}/commit", `{"version":"nope"}`, nil),
		send("commit without a version", "POST", "/pages/{a}/commit", `{}`, nil),
		send("commit a page that is not there", "POST", "/pages/0123456789abcdef0123456789/commit", `{"version":"{v3}"}`, nil),
		send("commit the draft", "POST", "/pages/{a}/commit", `{"version":"{v3}"}`, map[string]string{"arev4": "rev"}),
		get("the page the draft made", "/pages/{a}"),
		send("commit it again", "POST", "/pages/{a}/commit", `{"version":"{v3}"}`, nil),
		send("discard the committed draft", "DELETE", "/pages/{a}/draft?version={v3}", ``, nil),
		send("discard a draft that is not there", "DELETE", "/pages/{a}/draft", ``, nil),

		send("store a draft of the page that links", "PUT", "/pages/{l}/draft", `{"baseRev":"{lrev}","meta":{"title":"Links"},"body":"see [Beta](Sub/Beta.md), and more\n"}`, map[string]string{"lv": "version"}),
		send("move the page it links to", "POST", "/pages/{b}/move", `{"folder":"Archive"}`, nil),
		{name: "the draft after the move", method: "GET", path: sp + "/pages/{l}", capture: map[string]string{"lrevm": "rev"}},
		send("commit the draft based before the move", "POST", "/pages/{l}/commit", `{"version":"{lv}"}`, map[string]string{"lrev2": "rev", "ltext": "textRev"}),
		get("the page after the commit", "/pages/{l}"),

		send("change a property", "PATCH", "/pages/{a}/props", `{"baseRev":"{arev4}","set":{"status":"done"}}`, map[string]string{"arev5": "rev"}),
		send("take a property out", "PATCH", "/pages/{a}/props", `{"baseRev":"{arev5}","unset":["status"]}`, map[string]string{"arev6": "rev"}),
		send("change a property from an old rev", "PATCH", "/pages/{a}/props", `{"baseRev":"{arev4}","set":{"status":"x"}}`, nil),
		send("change a property without a rev", "PATCH", "/pages/{a}/props", `{"set":{"status":"x"}}`, nil),
		send("change nothing", "PATCH", "/pages/{a}/props", `{"baseRev":"{arev6}"}`, nil),
		send("change the title to nothing", "PATCH", "/pages/{a}/props", `{"baseRev":"{arev6}","set":{"title":5}}`, nil),

		send("make a type", "PUT", "/types/task", `{"baseRev":"","title":"Task","fields":[{"key":"status","title":"Status","kind":"text"}]}`, nil),
		send("make the folder", "POST", "/folders", `{"path":"Typed"}`, nil),
		send("bind a folder", "PUT", "/folders/type", `{"folder":"Typed","type":"task"}`, nil),
		send("create a page with a field the type lacks", "POST", "/pages", `{"folder":"Typed","meta":{"title":"Odd","extra":"x"},"body":"odd\n"}`, map[string]string{"o": "id", "orev0": "rev"}),
		{name: "the checks", method: "GET", path: sp + "/checks?kind=not_in_type", capture: map[string]string{"opath": "items.0.path", "orev": "items.0.rev"}},
		send("fix from an old rev", "POST", "/checks/fix", `{"kind":"not_in_type","path":"{opath}","baseRev":"old"}`, nil),
		send("fix a kind that cannot be fixed", "POST", "/checks/fix", `{"kind":"duplicate_id","path":"{opath}","baseRev":"{orev}"}`, nil),
		send("fix without a path", "POST", "/checks/fix", `{"kind":"not_in_type","baseRev":"{orev}"}`, nil),
		send("fix a file that is not there", "POST", "/checks/fix", `{"kind":"not_in_type","path":"Nothing.md","baseRev":"{orev}"}`, nil),
		send("fix a field the type lacks", "POST", "/checks/fix", `{"kind":"not_in_type","path":"{opath}","baseRev":"{orev}"}`, map[string]string{"orev2": "rev"}),
	})

	// A file written beside the API, without an id.
	pair.each(func(sp *space.Space, _ map[string]string) {
		if err := os.WriteFile(filepath.Join(sp.Root(), "Loose.md"), []byte("---\ntitle: Loose\n---\nloose\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	pair.run(t, []parityStep{
		send("reindex", "POST", "/reindex", ``, nil),
		{name: "the file without an id", method: "GET", path: sp + "/checks?kind=no_id", capture: map[string]string{"nrev": "items.0.rev"}},
		send("give it an id from an old rev", "POST", "/checks/fix", `{"kind":"no_id","path":"Loose.md","baseRev":"old"}`, nil),
		send("give it an id", "POST", "/checks/fix", `{"kind":"no_id","path":"Loose.md","baseRev":"{nrev}"}`, map[string]string{"n": "id", "nrev2": "rev"}),

		send("store a draft of a page to delete", "PUT", "/pages/{a}/draft", `{"baseRev":"{arev6}","meta":{"title":"Alpha"},"body":"gone with it\n"}`, map[string]string{"d1": "version"}),
		send("delete a page", "DELETE", "/pages/{a}", ``, nil),
		get("the deleted page", "/pages/{a}"),
		send("delete it again", "DELETE", "/pages/{a}", ``, nil),
		send("delete a bad id", "DELETE", "/pages/nope", ``, nil),
		send("a draft of the deleted page", "PUT", "/pages/{a}/draft", `{"baseRev":"{arev6}","meta":{"title":"Alpha"},"body":"x\n"}`, nil),

		send("create one of several", "POST", "/pages", `{"folder":"Many","meta":{"title":"One"},"body":"1\n"}`, map[string]string{"m1": "id", "m1rev": "rev"}),
		send("create two of several", "POST", "/pages", `{"folder":"Many","meta":{"title":"Two"},"body":"2\n"}`, map[string]string{"m2": "id", "m2rev": "rev"}),
		send("move several", "POST", "/pages/batch", `{"op":"move","ids":["{m1}","{m2}"],"folder":"Moved"}`, nil),
		send("move several without a folder", "POST", "/pages/batch", `{"op":"move","ids":["{m1}"]}`, nil),
		send("move several to the top", "POST", "/pages/batch", `{"op":"move","ids":["{m2}"],"folder":""}`, nil),
		send("move one that is not there", "POST", "/pages/batch", `{"op":"move","ids":["0123456789abcdef0123456789"],"folder":"Moved"}`, nil),
		send("an op that is not one", "POST", "/pages/batch", `{"op":"copy","ids":["{m1}"]}`, nil),
		{name: "the page that was moved", method: "GET", path: sp + "/pages/{m1}", capture: map[string]string{"m1rev2": "rev"}},
		send("store a draft of one of several", "PUT", "/pages/{m1}/draft", `{"baseRev":"{m1rev2}","meta":{"title":"One"},"body":"mine\n"}`, map[string]string{"d2": "version"}),
		send("delete several", "POST", "/pages/batch", `{"op":"delete","ids":["{m1}","{m2}"]}`, nil),
		send("delete several that are gone", "POST", "/pages/batch", `{"op":"delete","ids":["{m1}"]}`, nil),
		get("one of the deleted", "/pages/{m1}"),

		send("create a page in a folder", "POST", "/pages", `{"folder":"Gone/Deep","meta":{"title":"Inside"},"body":"in\n"}`, map[string]string{"g": "id", "grev": "rev"}),
		send("store a draft in the folder", "PUT", "/pages/{g}/draft", `{"baseRev":"{grev}","meta":{"title":"Inside"},"body":"draft inside\n"}`, map[string]string{"d3": "version"}),
		send("delete a folder that holds pages", "DELETE", "/folders?path=Gone", ``, nil),
		send("delete a folder with a bad recursive", "DELETE", "/folders?path=Gone&recursive=maybe", ``, nil),
		send("delete a folder that is not there", "DELETE", "/folders?path=Nowhere&recursive=true", ``, nil),
		send("delete a folder and what it holds", "DELETE", "/folders?path=Gone&recursive=true", ``, nil),
		get("a page of the deleted folder", "/pages/{g}"),
		send("delete an empty folder", "DELETE", "/folders?path=Typed&recursive=true", ``, nil),
		get("the tree after", "/tree"),
		send("delete a folder in a view as a person", "DELETE", "/folders?path=Moved", ``, nil, "PetalBook-View-As", "v1"),
	})
}

// A search of the person's own drafts: in one space and in every space, by
// text and by title, with pages the files match too, and after a draft is
// committed or discarded.
func TestEngineSearchesDraftsAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	const sp = "/api/spaces/default"
	send := func(name, method, path, body string, capture map[string]string) parityStep {
		return parityStep{name: name, method: method, path: sp + path, body: body, capture: capture}
	}
	searches := func(when string, capture, everywhere map[string]string) []parityStep {
		return []parityStep{
			{name: when + ": a word only drafts have", method: "GET", path: sp + "/pages?q=quince", capture: capture},
			{name: when + ": the word, in titles", method: "GET", path: sp + "/pages?q=quince&in=title"},
			{name: when + ": a word files have", method: "GET", path: sp + "/pages?q=medlar"},
			{name: when + ": sorted", method: "GET", path: sp + "/pages?q=quince&sort=title"},
			{name: when + ": in a folder", method: "GET", path: sp + "/pages?q=quince&folder=Notes"},
			{name: when + ": every space", method: "GET", path: "/api/search?q=quince", capture: everywhere},
			{name: when + ": every space, a word files have", method: "GET", path: "/api/search?q=medlar"},
		}
	}
	pair.run(t, []parityStep{
		send("create a page", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Alpha"},"body":"medlar\n"}`, map[string]string{"a": "id", "arev": "rev"}),
		send("create another", "POST", "/pages", `{"meta":{"title":"Beta"},"body":"medlar\n"}`, map[string]string{"b": "id", "brev": "rev"}),
		send("draft the first", "PUT", "/pages/{a}/draft", `{"baseRev":"{arev}","meta":{"title":"Alpha quince"},"body":"medlar and quince\n"}`, map[string]string{"av": "version"}),
		send("draft the second", "PUT", "/pages/{b}/draft", `{"baseRev":"{brev}","meta":{"title":"Beta"},"body":"quince only\n"}`, map[string]string{"bv": "version"}),
	})
	pair.run(t, searches("with drafts", map[string]string{"hit1": "drafts.0.id", "hit2": "drafts.1.id"}, map[string]string{"hit3": "groups.0.drafts.0.id"}))
	pair.run(t, []parityStep{
		send("commit the first", "POST", "/pages/{a}/commit", `{"version":"{av}"}`, map[string]string{"arev2": "rev"}),
		send("discard the second", "DELETE", "/pages/{b}/draft?version={bv}", ``, nil),
	})
	pair.run(t, searches("after", nil, nil))
}
