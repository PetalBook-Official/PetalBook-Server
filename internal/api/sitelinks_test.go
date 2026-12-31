package api_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The site's links (Core's docs/api.md, "Links").

const linksPath = "/api/admin/links"

// linkDoc is the list as the administrator reads it.
func linkDoc(t *testing.T, c *client) (rev float64, links []any) {
	t.Helper()
	r := c.do("GET", linksPath, nil).want(t, 200, "")
	return r.body["rev"].(float64), r.body["links"].([]any)
}

func ownLink(name string, over ...any) map[string]any {
	l := map[string]any{"id": "", "kind": "own", "names": map[string]any{"zh-CN": "", "en-US": name}, "icon": "",
		"url": "https://status.example.test/", "on": true, "places": map[string]any{"menu": "label"}}
	for i := 0; i+1 < len(over); i += 2 {
		l[over[i].(string)] = over[i+1]
	}
	return l
}

// with is a copy of a link with some fields changed.
func with(l any, over ...any) map[string]any {
	out := map[string]any{}
	for k, v := range l.(map[string]any) {
		out[k] = v
	}
	for i := 0; i+1 < len(over); i += 2 {
		out[over[i].(string)] = over[i+1]
	}
	return out
}

func putLinks(c *client, rev float64, links ...any) result {
	c.a.t.Helper()
	if links == nil {
		links = []any{}
	}
	return c.do("PUT", linksPath, map[string]any{"rev": rev, "links": links})
}

// said is the links of an answer, as "id places" each, and its fields checked: never on, never null places.
func said(t *testing.T, r result) []string {
	t.Helper()
	r.want(t, 200, "")
	list, ok := r.body["links"].([]any)
	if !ok {
		t.Fatalf("no links: %s", r.raw)
	}
	out := []string{}
	for _, v := range list {
		l := v.(map[string]any)
		if len(l) != 6 {
			t.Fatalf("a link says id, kind, names, icon, url and places: %v", l)
		}
		places, err := json.Marshal(l["places"].(map[string]any))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %s", l["id"], places))
	}
	return out
}

func sameList(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestTheSitesLinksWithoutAChange(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		r := root.do("GET", linksPath, nil).want(t, 200, "")
		want := `{"rev":1,"max":20,"links":[` +
			`{"id":"help","kind":"help","names":{"zh-CN":"","en-US":""},"icon":"","url":"","on":true,"places":{"menu":"label","sidebar":"icon","signIn":"icon"}},` +
			`{"id":"rules","kind":"rules","names":{"zh-CN":"","en-US":""},"icon":"","url":"","on":true,"places":{"about":"label","menu":"label"}},` +
			`{"id":"apps","kind":"apps","names":{"zh-CN":"","en-US":""},"icon":"","url":"","on":true,"places":{"menu":"label","signIn":"icon"}}]}`
		if strings.TrimSpace(r.raw) != want {
			t.Fatal(r.raw)
		}
		sameList(t, said(t, a.newClient("").do("GET", "/api/auth/providers", nil)), `rules {}`)
		sameList(t, said(t, root.do("GET", "/api/settings", nil)), `rules {"about":"label","menu":"label"}`)
		// The list as it is changes nothing: the same rev, no row in the log.
		_, links := linkDoc(t, root)
		if r := putLinks(root, 1, links...).want(t, 200, ""); r.body["rev"] != 1.0 {
			t.Fatal(r.raw)
		}
		if r := root.do("GET", "/api/admin/audit?kind=links_changed", nil).want(t, 200, ""); len(r.body["items"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
		// The setting it replaces is gone.
		root.putSetting("legal.helpUrl", "https://help.example.test/").want(t, 404, "not_found")
		for _, path := range []string{"/api/auth/providers", "/api/settings"} {
			if r := root.do("GET", path, nil).want(t, 200, ""); strings.Contains(r.raw, "helpUrl") {
				t.Fatal(r.raw)
			}
		}
	})
}

func TestTheSitesLinksAreRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		rev, two := linkDoc(t, root)
		help, rules, apps := two[0], two[1], two[2]
		refused := func(field string, links ...any) {
			t.Helper()
			r := putLinks(root, rev, links...).want(t, 400, "invalid")
			if r.body["field"] != field {
				t.Fatalf("want field %s: %s", field, r.raw)
			}
		}
		// The list.
		refused("links")
		refused("links", help, apps)
		refused("links", rules, apps)
		refused("links", help, rules)
		refused("links", help, rules, apps, help)
		refused("links", help, rules, apps, apps)
		refused("links", help, rules, with(apps, "kind", "own"))
		refused("links", help, rules, apps, ownLink("a", "id", "01JUNKNOWN"))
		refused("links", help, rules, apps, ownLink("a", "id", "help"))
		refused("links", with(help, "kind", "own"), rules, apps)
		refused("links", with(help, "id", ""), rules, apps)
		refused("links", help, rules, apps, ownLink("a", "kind", "help"))
		refused("links", help, rules, apps, ownLink("a", "kind", "other"))
		many := []any{help, rules, apps}
		for i := range 21 {
			many = append(many, ownLink(fmt.Sprint("l", i)))
		}
		refused("links", many...)
		if r := root.do("PUT", linksPath, map[string]any{"rev": rev}).want(t, 400, "invalid"); r.body["field"] != "links" {
			t.Fatal(r.raw)
		}

		// Names and icon.
		refused("links[3].names", help, rules, apps, ownLink("  "))
		refused("links[3].names.en-US", help, rules, apps, ownLink(strings.Repeat("界", 61)))
		refused("links[3].names.en-US", help, rules, apps, ownLink("a\tb"))
		refused("links[3].names.zh-CN", help, rules, apps, ownLink("a", "names", map[string]any{"zh-CN": "a\u0085b", "en-US": "a"}))
		refused("links[3].names.zh-TW", help, rules, apps, ownLink("a", "names", map[string]any{"zh-CN": "a", "zh-TW": strings.Repeat("a", 61), "en-US": "a"}))
		refused("links[0].names.zh-CN", with(help, "names", map[string]any{"zh-CN": strings.Repeat("a", 61)}), rules, apps)
		for _, bad := range []string{"no-such-icon", "preset:x", "<b>", "ab cd", "🙂🙂"} {
			refused("links[3].icon", help, rules, apps, ownLink("a", "icon", bad))
		}

		// Addresses.
		long := "https://example.test/" + strings.Repeat("a", 480)
		for _, bad := range []string{
			"", "http://example.test/", "javascript:alert(1)", "data:text/html,x", "//example.test/", "/rules", "example.test",
			"https://", "https:///x", "https://:443/", "https:example.test", "https://me@example.test/", "https://me:secret@example.test/",
			"https://example.test/a b", " https://example.test/", "https://example.test/\n", "https://example.test/\u0000", "https://example.test/\u00a0",
			"https://example.test\\@evil.test/", "https://exa mple.test/", long,
			"mailto:", "mailto:x", "mailto:a@example.test?subject=hi", "mailto:a@example.test,b@example.test", "mailto:A <a@example.test>",
			"mailto:a%40b@example.test", "mailto:a@example.test#x", "mailto://a@example.test", "MAILTO:a@example.test", "a@example.test",
			"mailto:" + strings.Repeat("a", 250) + "@example.test",
		} {
			r := putLinks(root, rev, help, rules, apps, ownLink("a", "url", bad))
			if r.code != 400 || (r.body["field"] != "links[3].url" && !strings.Contains(bad, "\u0000")) {
				t.Fatalf("%q: %d %s", bad, r.code, r.raw)
			}
		}
		for _, bad := range []string{"http://help.example.test/", "help@example.test", "mailto:a@example.test?x"} {
			refused("links[0].url", with(help, "url", bad), rules, apps)
		}
		for _, bad := range []string{"mailto:a@example.test", "http://example.test/", "/rules"} {
			refused("links[1].url", help, with(rules, "url", bad), apps)
			refused("links[2].url", help, rules, with(apps, "url", bad))
		}

		// Places.
		at := func(places map[string]any) map[string]any { return ownLink("a", "places", places) }
		refused("links[3].places", help, rules, apps, at(map[string]any{}))
		refused("links[3].places", help, rules, apps, ownLink("a", "places", nil))
		refused("links[3].places", help, rules, apps, at(map[string]any{"footer": "label"}))
		refused("links[3].places", help, rules, apps, at(map[string]any{"menu": "big"}))
		refused("links[3].places", help, rules, apps, at(map[string]any{"menu": ""}))
		for _, p := range []string{"menu", "about"} {
			refused("links[3].places", help, rules, apps, at(map[string]any{p: "icon"}))
			refused("links[1].places", help, with(rules, "places", map[string]any{p: "icon"}), apps)
		}
		refused("links[3].places", help, rules, apps, at(map[string]any{"sidebar": "label"}))
		refused("links[3].places", help, rules, apps, at(map[string]any{"help": "label"}))
		// The first that is wrong is named.
		refused("links[3].url", help, rules, apps, ownLink("a", "url", "x", "places", map[string]any{}), ownLink(""))

		if rev2, now := linkDoc(t, root); rev2 != rev || len(now) != 3 {
			t.Fatal("something was stored", rev2, now)
		}
		// A request body is at most 64 KiB.
		root.do("PUT", linksPath, `{"rev":1,"links":[],"x":"`+strings.Repeat("a", 65<<10)+`"}`).want(t, 413, "invalid")
	})
}

func TestTheSitesLinksAreSaidWhereTheyAre(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		anon := a.newClient("")
		rev, two := linkDoc(t, root)
		list := []any{
			with(two[0], "url", "mailto:help@example.test", "on", false),
			with(two[1], "url", "https://example.test/rules?v=2", "on", false),
			with(two[2], "url", "https://example.test/download/", "on", false),
		}
		// Every place with every look it has.
		places := []struct{ place, look string }{
			{"menu", "label"}, {"sidebar", "icon"}, {"about", "label"},
			{"signIn", "label"}, {"signIn", "icon"}, {"shared", "label"}, {"shared", "icon"},
		}
		for i, p := range places {
			list = append(list, ownLink(fmt.Sprintf(" own%d ", i), "places", map[string]any{p.place: p.look}))
		}
		all := map[string]any{"menu": "label", "sidebar": "icon", "about": "label", "signIn": "icon", "shared": "icon"}
		list = append(list, ownLink("both", "places", all, "icon", "activity"), ownLink("off", "places", all, "on", false))
		r := putLinks(root, rev, list...).want(t, 200, "")
		if r.body["rev"] != rev+1 || r.body["max"] != 20.0 {
			t.Fatal(r.raw)
		}
		stored := r.body["links"].([]any)
		ids := []string{}
		for i, v := range stored {
			l := v.(map[string]any)
			id := l["id"].(string)
			ids = append(ids, id)
			if i < 3 && l["on"] != true {
				t.Fatal("a built-in link is always on", l)
			}
			if i >= 3 && len(id) != 10 {
				t.Fatal("no id made", l)
			}
		}
		if n := stored[3].(map[string]any)["names"].(map[string]any); n["en-US"] != "own0" {
			t.Fatal("names are trimmed", n)
		}
		sameList(t, said(t, anon.do("GET", "/api/auth/providers", nil)),
			`help {"signIn":"icon"}`, `rules {}`, `apps {"signIn":"icon"}`,
			ids[6]+` {"signIn":"label"}`, ids[7]+` {"signIn":"icon"}`, ids[8]+` {"shared":"label"}`, ids[9]+` {"shared":"icon"}`,
			ids[10]+` {"shared":"icon","signIn":"icon"}`)
		app := []string{
			`help {"menu":"label","sidebar":"icon"}`, `rules {"about":"label","menu":"label"}`, `apps {"menu":"label"}`,
			ids[3] + ` {"menu":"label"}`, ids[4] + ` {"sidebar":"icon"}`, ids[5] + ` {"about":"label"}`,
			ids[10] + ` {"about":"label","menu":"label","sidebar":"icon"}`,
		}
		sameList(t, said(t, root.do("GET", "/api/settings", nil)), app...)

		// The apps' link is said to nobody without an address, nor to a reader who has none of its places.
		for _, hidden := range []map[string]any{
			with(stored[2], "url", ""),
			with(stored[2], "places", map[string]any{}),
		} {
			next := slices.Clone(stored)
			next[2] = hidden
			now, _ := linkDoc(t, root)
			putLinks(root, now, next...).want(t, 200, "")
			for _, got := range append(said(t, anon.do("GET", "/api/auth/providers", nil)), said(t, root.do("GET", "/api/settings", nil))...) {
				if strings.HasPrefix(got, "apps ") {
					t.Fatal(got)
				}
			}
		}
		now, _ := linkDoc(t, root)
		r = putLinks(root, now, stored...).want(t, 200, "")
		rev = r.body["rev"].(float64) - 1

		// A built-in one saved with no places keeps none; a link without the field has none.
		bare := with(stored[0])
		delete(bare, "places")
		stored[0], stored[1] = bare, with(stored[1], "places", map[string]any{})
		r = putLinks(root, rev+1, stored...).want(t, 200, "")
		for _, v := range r.body["links"].([]any)[:2] {
			if p, ok := v.(map[string]any)["places"].(map[string]any); !ok || len(p) != 0 {
				t.Fatal(r.raw)
			}
		}
		if got := said(t, anon.do("GET", "/api/auth/providers", nil)); got[0] != `help {}` || got[1] != `rules {}` {
			t.Fatal(got)
		}
		// The order of the keys of a map is no change.
		raw := r.raw[strings.Index(r.raw, `"links":`):]
		raw = strings.TrimSpace(raw)
		a9 := `{"about":"label","menu":"label","shared":"icon","sidebar":"icon","signIn":"icon"}`
		if !strings.Contains(raw, a9) {
			t.Fatal(raw)
		}
		raw = strings.ReplaceAll(raw, a9, `{"signIn":"icon","shared":"icon","menu":"label","sidebar":"icon","about":"label"}`)
		if again := root.do("PUT", linksPath, fmt.Sprintf(`{"rev":%d,%s`, int(rev)+2, raw)).want(t, 200, ""); again.body["rev"] != rev+2 {
			t.Fatal(again.raw)
		}
	})
}

func TestWhoChangesTheSitesLinksAndWhatTheLogSays(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		rev, two := linkDoc(t, f.root)
		for _, c := range []*client{f.admB, f.memB} {
			c.do("GET", linksPath, nil).want(t, 403, "forbidden")
			putLinks(c, rev, two...).want(t, 403, "forbidden")
		}
		tok := f.root.do("POST", "/api/account/tokens", map[string]any{"name": "t", "expiresDays": 1, "spaces": []string{f.root.personalSpace()}}).want(t, 201, "").body["secret"].(string)
		a.newClient("").do("GET", linksPath, nil, "Authorization", "Bearer "+tok).want(t, 403, "token_scope")
		a.newClient("").do("GET", linksPath, nil).want(t, 401, "")

		// Both organisations hold the answer they had, until a write.
		tags := map[*client]string{}
		for _, c := range []*client{f.root, f.admB} {
			tags[c] = c.do("GET", "/api/settings", nil).want(t, 200, "").resp.Header.Get("ETag")
			c.do("GET", "/api/settings", nil, "If-None-Match", tags[c]).want(t, 304, "")
		}
		added := ownLink("Status", "url", "https://status.example.test:8443/private/path?key=topsecret#frag")
		desk := ownLink("", "names", map[string]any{"zh-CN": "服务台", "en-US": ""}, "url", "mailto:desk@mail.example.test")
		r := putLinks(f.root, rev, two[0], two[1], two[2], added, desk).want(t, 200, "")
		for _, c := range []*client{f.root, f.admB} {
			got := c.do("GET", "/api/settings", nil, "If-None-Match", tags[c]).want(t, 200, "")
			if !strings.Contains(got.raw, "topsecret") {
				t.Fatal(got.raw)
			}
		}
		five := r.body["links"].([]any)
		// A Traditional Chinese name is optional: kept when given, left out of the answer when not.
		if !strings.Contains(r.raw, `"names":{"zh-CN":"服务台","en-US":""}`) {
			t.Fatal(r.raw)
		}
		r = putLinks(f.root, rev+1, five[1], with(five[0], "url", "https://help.example.test/secretpath?q=1"), five[2], five[3]).want(t, 200, "")

		log := f.root.do("GET", "/api/admin/audit?kind=links_changed", nil).want(t, 200, "")
		items := log.body["items"].([]any)
		if len(items) != 2 {
			t.Fatal(log.raw)
		}
		for _, secret := range []string{"topsecret", "secretpath", "/private", "frag", "desk@"} {
			if strings.Contains(log.raw, secret) {
				t.Fatalf("the log says %s: %s", secret, log.raw)
			}
		}
		detail := func(i int) string {
			b, err := json.Marshal(items[i].(map[string]any)["detail"])
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		if got, want := detail(1), `{"added":[{"host":"status.example.test:8443","name":"Status"},{"host":"mail.example.test","name":"服务台"}]}`; got != want {
			t.Fatal(got)
		}
		if got, want := detail(0), `{"changed":[{"fields":["url"],"host":"help.example.test","name":"help"}],"moved":true,"removed":[{"host":"mail.example.test","name":"服务台"}]}`; got != want {
			t.Fatal(got)
		}
		tw := ownLink("", "names", map[string]any{"zh-CN": "", "zh-TW": " 服務台 ", "en-US": ""}, "url", "mailto:tw@mail.example.test")
		kept := r.body["links"].([]any)
		if got := putLinks(f.root, rev+2, append(kept, tw)...).want(t, 200, "").raw; !strings.Contains(got, `"zh-TW":"服務台"`) {
			t.Fatal(got)
		}
		// An organisation's administrator does not see them.
		if r := f.admB.do("GET", "/api/admin/audit?kind=links_changed", nil); r.code == 200 && len(r.body["items"].([]any)) != 0 {
			t.Fatal(r.raw)
		}
	})
}

// Two administrators who read the same list: one writes, the other is told, and nothing is lost.
func TestTwoWritersOfTheSitesLinks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		for round := range 4 { // the first round writes the first row
			rev, links := linkDoc(t, root)
			var wg sync.WaitGroup
			got := make([]result, 2)
			for i := range got {
				other := a.newClient("")
				for k, v := range root.cookies {
					other.cookies[k] = v
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					got[i] = putLinks(other, rev, append(append([]any{}, links...), ownLink(fmt.Sprintf("r%d w%d", round, i)))...)
				}()
			}
			wg.Wait()
			won, lost := got[0], got[1]
			if won.code != 200 {
				won, lost = lost, won
			}
			won.want(t, 200, "")
			lost.want(t, 409, "conflict")
			cur, _ := lost.body["current"].(map[string]any)
			if cur == nil || cur["rev"] != rev+1 || cur["max"] != 20.0 || len(cur["links"].([]any)) != len(links)+1 {
				t.Fatal(lost.raw)
			}
			if _, now := linkDoc(t, root); len(now) != 4+round {
				t.Fatal(now)
			}
		}
	})
}

func TestSingleUserModeHasNoLinks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, m := range []string{"GET", "PUT"} {
		if code, _, raw := f.do(m, linksPath, map[string]any{"rev": 1, "links": []any{}}); code != 404 {
			t.Fatal(code, raw)
		}
	}
}
