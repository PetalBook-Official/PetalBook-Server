package api_test

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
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

// parityZip is a zip of the files, in the order given.
func parityZip(t *testing.T, files map[string]string, order []string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range order {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(files[name])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestEngineWritesAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	const sp = "/api/spaces/default"
	octet := []string{"Content-Type", "application/octet-stream"}
	send := func(name, method, path, body string, capture map[string]string, headers ...string) parityStep {
		return parityStep{name: name, method: method, path: sp + path, body: body, capture: capture, headers: headers}
	}
	zipped := parityZip(t, map[string]string{"one.md": "# One\n\nfirst\n", "dir/two.md": "# Two\n\nsecond\n", "notes.txt": "skipped"}, []string{"one.md", "dir/two.md", "notes.txt"})
	pair.run(t, []parityStep{
		send("create a page", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Alpha","tags":["x"],"status":"open"},"body":"alpha\n"}`, map[string]string{"a": "id", "arev": "rev"}),
		send("create another", "POST", "/pages", `{"folder":"Notes/Sub","meta":{"title":"Beta","status":"done"},"body":"beta\n"}`, map[string]string{"b": "id", "brev": "rev"}),
		send("create in the inbox", "POST", "/pages", `{"folder":"Inbox","meta":{"title":"Quick"},"body":"quick\n"}`, map[string]string{"q": "id", "qrev": "rev"}),
		send("create without a template", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Bare"},"body":"","template":""}`, map[string]string{"p1": "id", "p1rev": "rev"}),
		send("create with a bad tz", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Tz"},"tz":9999}`, nil),
		send("create with no body", "POST", "/pages", ``, map[string]string{"p2": "id", "p2rev": "rev", "p2path": "path"}),
		send("create with a bad folder", "POST", "/pages", `{"folder":"../x","meta":{"title":"Bad"}}`, nil),
		send("create with a template that is not there", "POST", "/pages", `{"folder":"Notes","meta":{"title":"T"},"template":"nothing"}`, nil),
		send("create with unknown fields", "POST", "/pages", `{"nope":1}`, map[string]string{"p3": "id", "p3rev": "rev", "p3path": "path"}),
		send("create with a form type", "POST", "/pages", `a=b`, nil, "Content-Type", "application/x-www-form-urlencoded"),
		send("create twice the same", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Alpha"},"body":"again\n"}`, map[string]string{"p4": "id", "p4rev": "rev"}),
		send("move a page", "POST", "/pages/{b}/move", `{"folder":"Archive"}`, nil),
		send("move a page to a bad folder", "POST", "/pages/{b}/move", `{"folder":"../x"}`, nil),
		send("move a page that is not there", "POST", "/pages/0123456789abcdef0123456789/move", `{"folder":"Archive"}`, nil),
		send("move a page with a bad id", "POST", "/pages/nope/move", `{"folder":"Archive"}`, nil),
		send("create a folder", "POST", "/folders", `{"path":"New/Deep"}`, nil),
		send("create a folder again", "POST", "/folders", `{"path":"New/Deep"}`, nil),
		send("create a bad folder", "POST", "/folders", `{"path":"../x"}`, nil),
		send("create a folder with no path", "POST", "/folders", `{}`, nil),

		send("pin a page", "POST", "/folders/pins", `{"folder":"Notes","pin":"{a}"}`, map[string]string{"prev": "rev"}),
		send("pin a page before another", "POST", "/folders/pins", `{"folder":"Notes","pin":"{a}","before":"{a}"}`, nil),
		send("pin with nothing to pin", "POST", "/folders/pins", `{"folder":"Notes"}`, nil),
		send("pin and unpin", "POST", "/folders/pins", `{"folder":"Notes","pin":"{a}","unpin":"{a}"}`, nil),
		send("unpin with before", "POST", "/folders/pins", `{"folder":"Notes","unpin":"{a}","before":"{a}"}`, nil),
		send("pin a page that is not in the folder", "POST", "/folders/pins", `{"folder":"Elsewhere","pin":"{a}"}`, nil),
		send("order the pins", "PUT", "/folders/pins", `{"folder":"Notes","baseRev":"{prev}","pins":["{a}"]}`, map[string]string{"prev": "rev"}),
		send("order the pins from an old rev", "PUT", "/folders/pins", `{"folder":"Notes","baseRev":"old","pins":["{a}"]}`, nil),
		send("unpin a page", "POST", "/folders/pins", `{"folder":"Notes","unpin":"{a}"}`, nil),

		send("colour a tag", "PUT", "/tags/x", `{"color":"red"}`, nil),
		send("colour a tag in hex", "PUT", "/tags/x", `{"color":"#AABBCC"}`, nil),
		send("colour a tag badly", "PUT", "/tags/x", `{"color":5}`, nil),
		send("colour a tag with an empty colour", "PUT", "/tags/x", `{"color":""}`, nil),
		send("take a tag's colour away", "PUT", "/tags/x", `{"color":null}`, nil),
		send("colour a tag with no body", "PUT", "/tags/x", `{}`, nil),
		send("delete a tag", "DELETE", "/tags?tag=x&pages=1", ``, nil),
		send("delete a tag with a wrong count", "DELETE", "/tags?tag=x&pages=5", ``, nil),
		send("delete a tag with no count", "DELETE", "/tags?tag=x", ``, nil),

		send("make a type", "PUT", "/types/task", `{"baseRev":"","title":"Task","icon":"check","color":"blue","fields":[{"key":"status","title":"Status","kind":"select","options":["open","done"]},{"key":"due","title":"Due","kind":"date"}]}`, map[string]string{"trev": "rev"}),
		send("change a type from an old rev", "PUT", "/types/task", `{"baseRev":"old","title":"Task"}`, nil),
		send("make a type with a bad field", "PUT", "/types/bad", `{"baseRev":"","title":"Bad","fields":[{"key":"","title":"x","kind":"nope"}]}`, nil),
		send("rename a field", "POST", "/types/task/rename-field", `{"baseRev":"{trev}","from":"due","to":"deadline"}`, nil),
		send("rename a field of a type that is not there", "POST", "/types/none/rename-field", `{"baseRev":"x","from":"a","to":"b"}`, nil),
		send("bind a folder", "PUT", "/folders/type", `{"folder":"Notes","type":"task"}`, nil),
		send("bind a folder to a type that is not there", "PUT", "/folders/type", `{"folder":"Notes","type":"none"}`, nil),
		send("unbind a folder", "PUT", "/folders/type", `{"folder":"Notes","type":""}`, nil),
		send("delete a type from an old rev", "DELETE", "/types/task?baseRev=old", ``, nil),
		send("delete a type that is not there", "DELETE", "/types/none?baseRev=x", ``, nil),
		{name: "the types now", method: "GET", path: sp + "/types", capture: map[string]string{"trev2": "types.0.rev"}},
		send("delete a type", "DELETE", "/types/task?baseRev={trev2}", ``, nil),

		send("style a folder", "PUT", "/folders/style", `{"folder":"Notes","icon":"star","color":"red"}`, nil),
		send("style a folder badly", "PUT", "/folders/style", `{"folder":"Notes","icon":"nope","color":"none"}`, nil),
		send("the appearance now", "GET", "/appearance", ``, nil),
		send("choose the source presets", "PUT", "/sources/presets", `{"presets":["  a ","b","a",""]}`, nil),
		send("the presets now", "GET", "/appearance", ``, nil),
		send("the sources", "GET", "/sources", ``, nil),
		send("take the presets away", "PUT", "/sources/presets", `{"presets":null}`, nil),
		send("the presets after", "GET", "/appearance", ``, nil),
		send("presets that are too many", "PUT", "/sources/presets", `{"presets":["`+strings.Repeat("a", 300)+`"]}`, nil),

		send("make a template", "PUT", "/templates/weekly", `{"baseRev":"","meta":{"title":"Week of {{date}}","tags":["w"]},"body":"week\n"}`, map[string]string{"wrev": "rev"}),
		send("make a template from an old rev", "PUT", "/templates/weekly", `{"baseRev":"old","body":"x"}`, nil),
		send("make a template with a bad name", "PUT", "/templates/..", `{"baseRev":"","body":"x"}`, nil),
		send("set the template of a folder", "PUT", "/templates/defaults", `{"folder":"Notes","template":"weekly"}`, nil),
		send("set the template of a folder to one that is not there", "PUT", "/templates/defaults", `{"folder":"Notes","template":"nothing"}`, nil),
		send("set the quick-note template", "PUT", "/templates/defaults", `{"quickNote":"weekly"}`, nil),
		send("set neither", "PUT", "/templates/defaults", `{}`, nil),
		send("set both", "PUT", "/templates/defaults", `{"folder":"Notes","template":"weekly","quickNote":"weekly"}`, nil),
		send("the templates now", "GET", "/templates", ``, nil),
		send("create a page from the folder's template", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Gamma"},"tz":60}`, map[string]string{"p5": "id", "p5rev": "rev"}),
		send("create a quick note from its template", "POST", "/pages", `{"folder":"Inbox","meta":{"title":"Quick two"},"tz":-300}`, map[string]string{"p6": "id", "p6rev": "rev"}),
		send("delete a template from an old rev", "DELETE", "/templates/weekly?baseRev=old", ``, nil),
		send("delete a template that is not there", "DELETE", "/templates/nothing?baseRev=x", ``, nil),
		send("delete a template", "DELETE", "/templates/weekly?baseRev={wrev}", ``, nil),

		{name: "views", method: "GET", path: sp + "/views?folder=Notes", capture: map[string]string{"vrev": "rev"}},
		send("save views", "PUT", "/views", `{"folder":"Notes","baseRev":"{vrev}","views":[{"name":"Board","layout":"board","group":"status","filter":[{"key":"status","op":"in","values":["open"]}]}]}`, map[string]string{"vrev": "rev", "vid": "views.0.id"}),
		send("save views from an old rev", "PUT", "/views", `{"folder":"Notes","baseRev":"old","views":[]}`, nil),
		send("save views of a tag", "PUT", "/views", `{"tag":"w","baseRev":"","views":[{"name":"List","layout":"list"}]}`, nil),
		send("save views without a rev", "PUT", "/views", `{"folder":"Notes","views":[]}`, nil),
		send("save views without a list", "PUT", "/views", `{"folder":"Notes","baseRev":"{vrev}"}`, nil),
		send("save views that are not a list", "PUT", "/views", `{"folder":"Notes","baseRev":"{vrev}","views":{}}`, nil),
		send("save views with a bad layout", "PUT", "/views", `{"folder":"Notes","baseRev":"{vrev}","views":[{"name":"x","layout":"nope"}]}`, nil),

		send("daily with no source", "GET", "/daily?date=2026-11-23", ``, nil),
		send("daily with a bad date", "GET", "/daily?date=yesterday", ``, nil),
		send("daily with a bad skip", "GET", "/daily?skip=-1", ``, nil),
		send("daily with a skip that is too large", "GET", "/daily?skip=999999999", ``, nil),
		send("daily with a bad language", "GET", "/daily?lang=!!", ``, nil),
		send("daily with a bad tz", "GET", "/daily?tz=9999", ``, nil),
		send("daily settings", "GET", "/daily/settings", ``, nil),
		send("set the daily source", "PUT", "/daily/settings", `{"daily":{"folder":"Notes","filter":[]}}`, nil),
		send("set the daily source by language", "PUT", "/daily/settings", `{"daily":{"zh":{"folder":"Notes"},"en":{"tag":"w"}}}`, nil),
		send("daily settings after", "GET", "/daily/settings", ``, nil),
		send("set a bad daily source", "PUT", "/daily/settings", `{"daily":{"folder":"../x"}}`, nil),
		send("set a bad daily language", "PUT", "/daily/settings", `{"daily":{"!!":{"folder":"Notes"}}}`, nil),
		send("set the daily source to a number", "PUT", "/daily/settings", `{"daily":5}`, nil),
		send("set nothing", "PUT", "/daily/settings", `{}`, nil),
		send("set the daily source with more", "PUT", "/daily/settings", `{"daily":null,"x":1}`, nil),
		send("set the daily source for one folder", "PUT", "/daily/settings", `{"daily":{"folder":"Notes"}}`, nil),
		{name: "daily of a day", method: "GET", path: sp + "/daily?date=2026-11-23&lang=zh", capture: map[string]string{"etag": "header:ETag"}},
		send("daily of a day again", "GET", "/daily?date=2026-11-23&lang=zh", ``, nil, "If-None-Match", "{etag}"),
		send("daily with a skip", "GET", "/daily?date=2026-11-23&skip=1", ``, nil),
		send("daily with no match", "GET", "/daily?date=2026-11-24&lang=en", ``, nil),
		send("remove the daily source", "PUT", "/daily/settings", `{"daily":null}`, nil),

		send("reindex", "POST", "/reindex", ``, nil),

		send("clean up nothing named", "POST", "/attachments/cleanup", `{}`, nil),
		send("clean up paths and all", "POST", "/attachments/cleanup", `{"all":true,"paths":["assets/x/y.png"]}`, nil),
		send("clean up all, to see", "POST", "/attachments/cleanup", `{"all":true,"dryRun":true}`, nil),
		send("clean up a file that is not there", "POST", "/attachments/cleanup", `{"paths":["assets/x/y.png"]}`, nil),
		send("clean up what is not an attachment", "POST", "/attachments/cleanup", `{"paths":["Notes.md","assets/../Notes.md"],"dryRun":true}`, nil),
		send("clean up too many", "POST", "/attachments/cleanup", `{"paths":[`+strings.TrimSuffix(strings.Repeat(`"assets/x/y.png",`, 1001), ",")+`]}`, nil),
		send("what was removed", "GET", "/attachments/removed", ``, nil),
		send("restore nothing", "POST", "/attachments/restore", `{"paths":[]}`, nil),
		send("restore what was not removed", "POST", "/attachments/restore", `{"paths":["assets/x/y.png"]}`, nil),
		send("restore what is not an attachment", "POST", "/attachments/restore", `{"paths":["Notes.md"]}`, nil),

		send("upload a file", "POST", "/pages/{a}/assets?name=note.txt", "a file\n", map[string]string{"asset": "path"}, octet...),
		send("upload the same file", "POST", "/pages/{a}/assets?name=note.txt", "a file\n", nil, octet...),
		send("upload a file with no name", "POST", "/pages/{a}/assets", "a file\n", nil, octet...),
		send("upload a file with a blank name", "POST", "/pages/{a}/assets?name=%20", "a file\n", nil, octet...),
		send("upload an empty file", "POST", "/pages/{a}/assets?name=e.txt", "", nil, octet...),
		send("upload to a page that is not there", "POST", "/pages/0123456789abcdef0123456789/assets?name=n.txt", "x", nil, octet...),
		send("upload to a bad id", "POST", "/pages/nope/assets?name=n.txt", "x", nil, octet...),
		send("upload as JSON", "POST", "/pages/{a}/assets?name=n.txt", "x", nil),
		send("upload a file that is too large", "POST", "/pages/{a}/assets?name=big.bin", strings.Repeat("x", 11<<20), nil, octet...),
		send("the file", "GET", "/files/{asset}", ``, nil),

		send("import a page", "POST", "/import?folder=Imported&name=Pasted.md", "# Pasted\n\nbody\n", nil, octet...),
		send("import a page with no name", "POST", "/import", "# No name\n", nil, octet...),
		send("import a zip", "POST", "/import?folder=Zipped", zipped, nil, octet...),
		send("import an empty file", "POST", "/import", "", nil, octet...),
		send("import into a bad folder", "POST", "/import?folder=../x", "# x\n", nil, octet...),
		send("import as JSON", "POST", "/import", "x", nil),
		send("import a file that is not a page", "POST", "/import?name=x.bin", "\x00\x01\x02", nil, octet...),
		{name: "what a zip made", method: "GET", path: sp + "/pages?sort=title&folder=Zipped&recursive=true", capture: map[string]string{"z1": "items.0.id", "z2": "items.1.id"}},
		{name: "what a page made", method: "GET", path: sp + "/pages?sort=title&folder=Imported", capture: map[string]string{"i1": "items.0.id"}},
		send("the tree after", "GET", "/tree", ``, nil),
		send("the tags after", "GET", "/tags", ``, nil),

		send("a space that is not there", "POST", "/../x", ``, nil),
		{name: "another space", method: "POST", path: "/api/spaces/elsewhere/pages", body: `{}`},
		{name: "another space, a daily", method: "PUT", path: "/api/spaces/elsewhere/daily/settings", body: `{"daily":null}`},
		send("a token on a write", "POST", "/folders", `{"path":"T"}`, nil, "Authorization", "Bearer x"),
		send("a view as a person on a write", "POST", "/folders", `{"path":"T"}`, nil, "PetalBook-View-As", "v1"),
	})
}
