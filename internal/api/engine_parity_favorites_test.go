package api_test

import "testing"

// The favourites, and the two changes they follow: a folder moved, and a tag
// renamed or merged, whose saved views are favourites too.
func TestEngineFavouritesAsTheSingleUserServer(t *testing.T) {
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
		send("create a page", "POST", "/pages", `{"folder":"Notes/Sub","meta":{"title":"Alpha","tags":["w"]},"body":"alpha\n"}`, map[string]string{"a": "id", "arev": "rev"}),
		send("create another", "POST", "/pages", `{"folder":"Notes","meta":{"title":"Beta","tags":["w","v"]},"body":"beta\n"}`, map[string]string{"b": "id", "brev": "rev"}),
		send("create a third", "POST", "/pages", `{"folder":"Other","meta":{"title":"Gamma","tags":["v"]},"body":"gamma\n"}`, map[string]string{"c": "id", "crev": "rev"}),
		{name: "views of a folder", method: "GET", path: sp + "/views?folder=Notes/Sub", capture: map[string]string{"fvrev0": "rev"}},
		{name: "views of a tag", method: "GET", path: sp + "/views?tag=w", capture: map[string]string{"tvrev0": "rev"}},
		send("save views of a folder", "PUT", "/views", `{"folder":"Notes/Sub","baseRev":"{fvrev0}","views":[{"name":"List","layout":"list"}]}`, map[string]string{"fvrev": "rev", "fv": "views.0.id"}),
		send("save views of a tag", "PUT", "/views", `{"tag":"w","baseRev":"{tvrev0}","views":[{"name":"Board","layout":"board"}]}`, map[string]string{"tvrev": "rev", "tv": "views.0.id"}),

		get("no favourites", "/favorites"),
		send("a favourite page", "POST", "/favorites", `{"kind":"page","target":"{a}"}`, nil),
		send("a favourite folder", "POST", "/favorites", `{"kind":"folder","target":"notes/sub"}`, nil),
		send("a favourite view of a folder", "POST", "/favorites", `{"kind":"view","target":"folder:Notes/Sub#{fv}"}`, nil),
		send("a favourite view of a tag", "POST", "/favorites", `{"kind":"view","target":"tag:w#{tv}"}`, nil),
		send("the same favourite again", "POST", "/favorites", `{"kind":"page","target":"{a}"}`, nil),
		send("a favourite of another kind", "POST", "/favorites", `{"kind":"tag","target":"w"}`, nil),
		send("a favourite page that is not there", "POST", "/favorites", `{"kind":"page","target":"0123456789abcdef0123456789"}`, nil),
		send("a favourite folder that is not there", "POST", "/favorites", `{"kind":"folder","target":"Nowhere"}`, nil),
		send("the root as a favourite", "POST", "/favorites", `{"kind":"folder","target":""}`, nil),
		send("a view that is not one", "POST", "/favorites", `{"kind":"view","target":"nope"}`, nil),
		send("a favourite that is not JSON", "POST", "/favorites", `{`, nil),
		send("a favourite with a token", "POST", "/favorites", `{"kind":"page","target":"{b}"}`, nil, "Authorization", "Bearer x"),
		get("the favourites", "/favorites"),

		send("order the favourites", "PUT", "/favorites/order", `{"items":[{"kind":"view","target":"tag:w#{tv}"},{"kind":"page","target":"{a}"},{"kind":"page","target":"{c}"}]}`, nil),
		send("order without a list", "PUT", "/favorites/order", `{}`, nil),
		send("order with a bad kind", "PUT", "/favorites/order", `{"items":[{"kind":"tag","target":"w"}]}`, nil),

		send("move the folder", "POST", "/folders/move", `{"from":"Notes/Sub","to":"Notes/Moved"}`, nil),
		get("the favourites follow the folder", "/favorites"),
		send("move it by another case", "POST", "/folders/move", `{"from":"notes/moved","to":"Archive/Moved"}`, nil),
		get("the favourites follow it again", "/favorites"),
		send("move it onto a folder that is there", "POST", "/folders/move", `{"from":"Archive/Moved","to":"Other"}`, nil),
		send("move a folder that is not there", "POST", "/folders/move", `{"from":"Nowhere","to":"Elsewhere"}`, nil),
		send("move a folder to a bad place", "POST", "/folders/move", `{"from":"Archive/Moved","to":"../x"}`, nil),
		send("move a folder into itself", "POST", "/folders/move", `{"from":"Archive","to":"Archive/Moved/In"}`, nil),
		get("the favourites after the refusals", "/favorites"),

		send("rename a tag", "POST", "/tags/rename", `{"from":"w","to":"work","pages":2}`, nil),
		get("the favourites follow the tag", "/favorites"),
		send("rename it with a wrong count", "POST", "/tags/rename", `{"from":"work","to":"w2","pages":7}`, nil),
		send("rename it onto a tag that is there", "POST", "/tags/rename", `{"from":"work","to":"v","pages":2}`, nil),
		send("rename it without a count", "POST", "/tags/rename", `{"from":"work","to":"w2"}`, nil),
		send("rename it to nothing", "POST", "/tags/rename", `{"from":"work","to":" ","pages":2}`, nil),
		send("merge it into one that is there", "POST", "/tags/rename", `{"from":"work","to":"v","merge":true,"pages":2}`, nil),
		get("the favourites follow the merge", "/favorites"),
		get("the tags after", "/tags"),
		send("rename it back", "POST", "/tags/rename", `{"from":"v","to":"w","pages":3}`, nil),
		get("the favourites follow it back", "/favorites"),

		send("take a favourite away", "DELETE", "/favorites?kind=page&target={a}", ``, nil),
		send("take it away again", "DELETE", "/favorites?kind=page&target={a}", ``, nil),
		send("take away a favourite of a bad kind", "DELETE", "/favorites?kind=tag&target=w", ``, nil),
		send("take away a favourite without a target", "DELETE", "/favorites?kind=page", ``, nil),
		send("delete the page of a favourite", "DELETE", "/pages/{c}", ``, nil),
		get("a favourite that is missing", "/favorites"),
		send("favourites in a view as a person", "GET", "/favorites", ``, nil, "PetalBook-View-As", "v1"),
		{name: "favourites of another space", method: "GET", path: "/api/spaces/elsewhere/favorites"},
	})
}
