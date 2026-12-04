package api_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/space"
)

// The notification centre: the problems of the one space as derived items,
// their marks, and the refusals of the four routes. The stored rows are never
// written in either host, so only the derived ones and the kinds are seen.
func TestEngineNotificationsAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	write := func(name, body string) {
		pair.each(func(sp *space.Space, _ map[string]string) {
			if err := os.WriteFile(filepath.Join(sp.Root(), name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		})
	}
	get := func(name, path string, headers ...string) parityStep {
		return parityStep{name: name, method: "GET", path: path, headers: headers}
	}
	post := func(name, path, body string, headers ...string) parityStep {
		return parityStep{name: name, method: "POST", path: path, body: body, headers: headers}
	}
	pair.run(t, []parityStep{
		get("no notifications", "/api/notifications"),
		get("no unread", "/api/notifications/unread"),
		post("read none", "/api/notifications/read", `{"ids":["problems:default"]}`),
		post("read all of none", "/api/notifications/read-all", `{}`),
		post("read all of a kind that is not one", "/api/notifications/read-all", `{"kind":"nope"}`),
		get("a kind that is not one", "/api/notifications?kind=nope"),
	})

	write("Loose.md", "---\ntitle: Loose\n---\nloose\n")
	pair.run(t, []parityStep{
		post("reindex", "/api/spaces/default/reindex", ``),
		get("the problems", "/api/notifications"),
		get("the unread count", "/api/notifications/unread"),
		get("only the problems", "/api/notifications?kind=problems"),
		get("only the unread", "/api/notifications?unread=1"),
		get("another kind", "/api/notifications?kind=mention"),
		get("a page after the first", "/api/notifications?cursor=x"),
		get("a limit", "/api/notifications?limit=1"),
		get("a limit that is not a number", "/api/notifications?limit=x"),
		get("a limit of nothing", "/api/notifications?limit=0"),
		get("a limit over the most", "/api/notifications?limit=101"),

		post("read what is not there", "/api/notifications/read", `{"ids":["problems:nope"]}`),
		post("read a stored one that is not there", "/api/notifications/read", `{"ids":["0123456789abcdef"]}`),
		get("still unread", "/api/notifications/unread"),
		post("read with no ids", "/api/notifications/read", `{"ids":[]}`),
		post("read with no body", "/api/notifications/read", ``),
		post("read with a body that is not JSON", "/api/notifications/read", `{`),
		post("read with too many ids", "/api/notifications/read", `{"ids":["`+strings.Join(make([]string, 101), `","`)+`"]}`),
		post("read with an id that is too long", "/api/notifications/read", `{"ids":["`+strings.Repeat("a", 201)+`"]}`),
		post("read the problems", "/api/notifications/read", `{"ids":["problems:default"]}`),
		get("the problems, read", "/api/notifications"),
		get("only the unread, none", "/api/notifications?unread=1"),
		get("the unread count, none", "/api/notifications/unread"),
	})

	// What is wrong changes, so what was read is unread again.
	write("Other.md", "---\ntitle: Other\n---\nother\n")
	pair.run(t, []parityStep{
		post("reindex again", "/api/spaces/default/reindex", ``),
		get("the problems, changed", "/api/notifications"),
		post("read all of another kind", "/api/notifications/read-all", `{"kind":"mention"}`),
		get("still unread", "/api/notifications/unread"),
		post("read all of the problems", "/api/notifications/read-all", `{"kind":"problems"}`),
		get("the problems, read again", "/api/notifications"),
		post("read all", "/api/notifications/read-all", `{}`),
		post("read all with no body", "/api/notifications/read-all", ``),
		post("read all with a body that is not JSON", "/api/notifications/read-all", `{`),
		get("nothing unread", "/api/notifications/unread"),

		get("with a token", "/api/notifications", "Authorization", "Bearer x"),
		get("the count with a token", "/api/notifications/unread", "Authorization", "Bearer x"),
		post("read with a token", "/api/notifications/read", `{"ids":["problems:default"]}`, "Authorization", "Bearer x"),
		post("read all with a token", "/api/notifications/read-all", `{}`, "Authorization", "Bearer x"),
		get("in a view as a person", "/api/notifications", "PetalBook-View-As", "v1"),
		post("read in a view as a person", "/api/notifications/read-all", `{}`, "PetalBook-View-As", "v1"),
		{name: "wrong method", method: "PUT", path: "/api/notifications", body: `{}`},
		{name: "wrong method on the count", method: "POST", path: "/api/notifications/unread", body: `{}`},
		{name: "delete the list", method: "DELETE", path: "/api/notifications"},
	})
}

// The person's preferences: what a write says at once, before it is
// committed to the space's file, the removal of a key, and every refusal.
func TestEnginePrefsAsTheSingleUserServer(t *testing.T) {
	t.Parallel()
	pair := newParityPair(t)
	get := func(name string, headers ...string) parityStep {
		return parityStep{name: name, method: "GET", path: "/api/prefs", headers: headers}
	}
	patch := func(name, body string, headers ...string) parityStep {
		return parityStep{name: name, method: "PATCH", path: "/api/prefs", body: body, headers: headers}
	}
	many := make([]string, 0, 101)
	for i := 0; i < 101; i++ {
		many = append(many, `"k`+strings.Repeat("x", i%5)+string(rune('a'+i/26))+string(rune('a'+i%26))+`":1`)
	}
	pair.run(t, []parityStep{
		get("no preferences"),
		patch("set one", `{"set":{"table.cols":["title","status"]}}`),
		get("what was set"),
		patch("set more", `{"set":{"tour:seen":true,"sort/pages":{"by":"title","dir":"asc"}}}`),
		get("what was set, with the first"),
		patch("set one again", `{"set":{"tour:seen":false}}`),
		patch("remove one", `{"set":{"table.cols":null}}`),
		get("what is left"),
		patch("remove one that is not there", `{"set":{"nothing":null}}`),
		patch("set nothing", `{"set":{}}`),
		patch("set with no set", `{}`),
		patch("set with no body", ``),
		patch("set with a body that is not JSON", `{`),
		patch("a name with a space", `{"set":{"a b":1}}`),
		patch("a name with two dots", `{"set":{"a..b":1}}`),
		patch("a name that is too long", `{"set":{"`+strings.Repeat("a", 121)+`":1}}`),
		patch("a value that is too large", `{"set":{"big":"`+strings.Repeat("a", 33<<10)+`"}}`),
		patch("a value that is not JSON", `{"set":{"bad":oops}}`),
		patch("more keys than may be set at once", `{"set":{`+strings.Join(many, ",")+`}}`),
		get("what is there after the refusals"),
		patch("keys that fill the most", `{"set":{`+strings.Join(many[:98], ",")+`}}`),
		patch("one past the most", `{"set":{"p1":1}}`),
		patch("one that replaces one", `{"set":{"tour:seen":1}}`),
		patch("one removed and one added", `{"set":{"tour:seen":null,"p1":1}}`),
		patch("values that together are too large", `{"set":{"l1":"`+strings.Repeat("a", 30<<10)+`"}}`),
		get("what is there at the end"),

		get("with a token", "Authorization", "Bearer x"),
		patch("set with a token", `{"set":{"a":1}}`, "Authorization", "Bearer x"),
		get("in a view as a person", "PetalBook-View-As", "v1"),
		patch("set in a view as a person", `{"set":{"a":1}}`, "PetalBook-View-As", "v1"),
		{name: "wrong method", method: "PUT", path: "/api/prefs", body: `{}`},
		{name: "no JSON type", method: "PATCH", path: "/api/prefs", body: `{"set":{"a":1}}`, headers: []string{"Content-Type", ""}},
	})
}
