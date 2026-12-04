package api_test

import (
	"testing"

	"petalbook.app/server/internal/page"
	"petalbook.app/server/internal/space"
)

// seedParity puts the same pages, folders, a type, a tag colour, a pin and a
// file in a space, by the space's own methods, and keeps what the hosts make
// differently (ids, revs, commits) in vars.
func seedParity(t *testing.T, sp *space.Space, vars map[string]string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	by := space.Author{}
	b, err := sp.Create(by, space.CreateInput{Folder: "Notes/Sub", Meta: page.Meta{{Key: "title", Value: "Beta"}, {Key: "status", Value: "done"}}, Body: "beta\n"})
	must(err)
	a, err := sp.Create(by, space.CreateInput{Folder: "Notes", Meta: page.Meta{{Key: "title", Value: "Alpha"}, {Key: "tags", Value: []any{"x", "y"}}, {Key: "status", Value: "open"}},
		Body: "alpha links [Beta](" + "Sub/Beta.md \"" + b.ID + "\") and #x\n"})
	must(err)
	must(sp.Flush())
	c, err := sp.Create(by, space.CreateInput{Folder: "Notes", Meta: page.Meta{{Key: "title", Value: "Gamma"}, {Key: "tags", Value: []any{"x"}}, {Key: "status", Value: "open"}}, Body: "gamma\n"})
	must(err)
	d, err := sp.Create(by, space.CreateInput{Folder: "Other", Meta: page.Meta{{Key: "title", Value: "Delta"}}, Body: "delta\n"})
	must(err)
	must(sp.SetTagColor(by, "x", "red"))
	_, err = sp.PutType(by, "task", "", space.TypeInput{Title: "Task", Fields: []space.FieldInput{{Key: "status", Title: "Status", Kind: "select", Options: []string{"open", "done"}}}})
	must(err)
	_, err = sp.PinPage(by, "Notes", c.ID, "")
	must(err)
	_, err = sp.CreateFolder(by, "Empty")
	must(err)
	_, err = sp.PutTemplate(by, "weekly", "", page.Meta{{Key: "title", Value: "Week"}}, "week body\n")
	must(err)
	asset, err := sp.PutAsset(by, a.ID, "note.txt", []byte("a file\n"))
	must(err)
	a2, err := sp.Save(by, a.ID, a.Rev, page.Meta{{Key: "title", Value: "Alpha"}, {Key: "tags", Value: []any{"x", "y"}}, {Key: "status", Value: "open"}}, "alpha, saved again\n")
	must(err)
	must(sp.Flush())
	vars["a"], vars["b"], vars["c"], vars["d"], vars["a1rev"], vars["arev"], vars["brev"], vars["crev"], vars["drev"], vars["asset"] = a2.ID, b.ID, c.ID, d.ID, a.Rev, a2.Rev, b.Rev, c.Rev, d.Rev, asset.Rel
}

func TestEngineReadsAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	pair.each(func(sp *space.Space, vars map[string]string) { seedParity(t, sp, vars) })
	const sp = "/api/spaces/default"
	get := func(name, path string, headers ...string) parityStep {
		return parityStep{name: name, method: "GET", path: sp + path, headers: headers}
	}
	pair.run(t, []parityStep{
		get("list", "/pages?sort=title"),
		get("list a folder", "/pages?folder=Notes&sort=title"),
		get("list with a tag", "/pages?tag=x&sort=title&props=1"),
		get("list in a page's size", "/pages?sort=title&limit=2"),
		get("list by text", "/pages?q=alpha"),
		get("list with bodies", "/pages?folder=Notes&sort=title&body=1"),
		get("list with pins first", "/pages?folder=Notes&sort=title&pins=first"),
		get("list with a filter", `/pages?sort=title&filter=[{"key":"status","op":"in","values":["open"]}]`),
		get("list recursively", "/pages?folder=Notes&recursive=true&sort=title"),
		get("list by day", "/pages?updatedFrom=2000-01-01&createdTo=2999-12-31&sort=title"),
		get("a bad limit", "/pages?limit=abc"),
		get("limit zero", "/pages?limit=0"),
		get("a bad recursive", "/pages?recursive=maybe"),
		get("a bad folder", "/pages?folder=../x"),
		get("a bad day", "/pages?updatedFrom=yesterday"),
		get("a bad filter", "/pages?filter=nope"),
		get("a bad pins", "/pages?pins=last"),
		get("pins without a folder", "/pages?pins=first"),
		get("a bad body", "/pages?body=2"),
		get("too many bodies", "/pages?body=1&limit=1000"),
		get("too many tags", "/pages?tag=a&tag=b&tag=c&tag=d&tag=e&tag=f&tag=g&tag=h&tag=i&tag=j&tag=k"),
		get("a cursor that is not one", "/pages?cursor=zzz"),
		get("a cursor of pins that is not one", "/pages?folder=Notes&pins=first&cursor=zzz"),
		{name: "first of two", method: "GET", path: sp + "/pages?sort=title&limit=1", capture: map[string]string{"cur": "next"}},
		get("second of two", "/pages?sort=title&limit=1&cursor={cur}"),

		get("groups", "/pages/groups?folder=Notes&key=status"),
		get("groups of a tag", "/pages/groups?tag=x&key=status&recursive=true"),
		get("groups with a filter", `/pages/groups?folder=Notes&key=status&filter=[{"key":"status","op":"in","values":["open"]}]`),
		get("groups without a key", "/pages/groups?folder=Notes"),
		get("groups without a scope", "/pages/groups?key=status"),
		get("groups with a bad recursive", "/pages/groups?folder=Notes&key=status&recursive=2"),
		get("groups with a bad folder", "/pages/groups?folder=../x&key=status"),
		get("groups with a bad filter", "/pages/groups?folder=Notes&key=status&filter=x"),
		get("groups of too many tags", "/pages/groups?key=status&tag=a&tag=b&tag=c&tag=d&tag=e&tag=f&tag=g&tag=h&tag=i&tag=j&tag=k"),

		get("views of a folder", "/views?folder=Notes"),
		get("views of a tag", "/views?tag=x"),
		get("views of a bad folder", "/views?folder=../x"),

		get("backlinks", "/pages/{a}/backlinks"),
		get("backlinks of a page with none", "/pages/{b}/backlinks"),
		get("backlinks of a bad id", "/pages/nope/backlinks"),
		get("backlinks of a missing page", "/pages/0123456789abcdef0123456789/backlinks"),
		get("backlinks with a bad cursor", "/pages/{a}/backlinks?cursor=zzz"),
		get("links", "/pages/{a}/links"),
		get("links of a bad id", "/pages/nope/links"),
		get("links of a missing page", "/pages/0123456789abcdef0123456789/links"),

		get("tree", "/tree"),
		get("tenant", "/tenant"),
		get("tags", "/tags"),
		get("types", "/types"),
		get("appearance", "/appearance"),
		get("sources", "/sources"),
		get("templates", "/templates"),
		get("a template", "/templates/weekly"),
		get("a missing template", "/templates/nothing"),
		get("checks", "/checks"),
		get("checks of a kind", "/checks?kind=no_id"),
		get("checks with a bad cursor", "/checks?cursor=zzz"),

		{name: "history", method: "GET", path: sp + "/pages/{a}/history", capture: map[string]string{"first": "items.0.commit", "last": "items.1.commit"}},
		get("history in a page's size", "/pages/{a}/history?limit=1"),
		get("history with a bad limit", "/pages/{a}/history?limit=0"),
		get("history with another bad limit", "/pages/{a}/history?limit=x"),
		get("history of a bad id", "/pages/nope/history"),
		get("history of a missing page", "/pages/0123456789abcdef0123456789/history"),
		get("a version", "/pages/{a}/versions/{last}"),
		get("the newest version", "/pages/{a}/versions/{first}"),
		get("a version that is not one", "/pages/{a}/versions/nothing"),
		get("a version of a bad id", "/pages/nope/versions/{first}"),

		get("a file", "/files/{asset}"),
		get("a file kept in the browser", "/files/{asset}", "If-None-Match", "*"),
		get("a missing file", "/files/assets/nothing.txt"),
		get("a file outside", "/files/../x"),

		get("another space", "/pages", "X-Unused", "1"),
		{name: "a space that is not there", method: "GET", path: "/api/spaces/elsewhere/pages"},
		{name: "a space that is not there, a tree", method: "GET", path: "/api/spaces/elsewhere/tree"},
		get("a token on a space route", "/tree", "Authorization", "Bearer x"),
		get("a view as a person on a read", "/tree", "PetalBook-View-As", "v1"),
		{name: "a write is not a read", method: "DELETE", path: sp + "/tree"},
	})
}
