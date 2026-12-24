package api_test

import (
	"context"
	"encoding/base64"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// badTexts are what a path or a query may hold and a database cannot: PostgreSQL
// refuses it where SQLite finds nothing.
var badTexts = []struct{ name, text string }{
	{"NUL", "a%00b"}, {"invalid UTF-8", "a%FFb"}, {"a cut character", "%E4%BD"}, {"a surrogate", "%ED%A0%80"},
}

var routeParam = regexp.MustCompile(`\{[a-zA-Z]+(\.\.\.)?\}`)

// Every route with an id in its path answers 404 when one of them is no text,
// on every database.
func TestAPathThatIsNoTextIsNotFound(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
		for _, rt := range api.Routes() {
			params := routeParam.FindAllString(rt.Pattern, -1)
			for i, bad := range params {
				if strings.HasSuffix(bad, "...}") {
					continue // the name of a file: any bytes
				}
				path := rt.Pattern
				for j, p := range params {
					v := "x"
					switch {
					case j == i:
						v = badTexts[(i+len(rt.Pattern))%len(badTexts)].text
					case p == "{space}":
						v = sid
					}
					path = strings.Replace(path, p, v, 1)
				}
				var body any
				if rt.Method != "GET" {
					body = map[string]any{}
				}
				if r := root.do(rt.Method, path, body, "Content-Type", contentType(rt)); r.code != 404 {
					t.Errorf("%s %s: %d %s", rt.Method, path, r.code, r.raw)
				}
			}
		}
		for _, b := range badTexts {
			root.do("GET", "/api/spaces/"+b.text+"/pages", nil).want(t, 404, "not_found")
			root.do("GET", "/api/admin/groups/"+b.text, nil).want(t, 404, "not_found")
			root.do("GET", "/api/spaces/"+b.text+"/files/a.png", nil).want(t, 404, "not_found")
			root.do("GET", "/api/spaces/"+sid+"/files/"+b.text+".png", nil).want(t, 404, "not_found")
			if r := root.do("GET", "/scim/v2/Users/"+b.text, nil); r.code != 404 || !strings.Contains(r.raw, "urn:ietf:params:scim:api:messages:2.0:Error") {
				t.Errorf("SCIM, %s: %d %s", b.name, r.code, r.raw)
			}
		}
		// Text of any language is not touched.
		root.do("GET", "/api/admin/groups/"+url.PathEscape("春雪"), nil).want(t, 404, "not_found")
		root.do("GET", "/api/spaces/"+sid+"/pages", nil).want(t, 200, "")
	})
}

func contentType(rt api.RouteInfo) string {
	switch {
	case rt.Upload:
		return "application/octet-stream"
	case rt.Form:
		return "application/x-www-form-urlencoded"
	}
	return "application/json"
}

// A query parameter that is no text is refused as any other bad input is.
func TestAQueryThatIsNoTextIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
		for _, b := range badTexts {
			for _, path := range []string{
				"/api/users?q=", "/api/people?q=", "/api/groups?q=", "/api/search?q=", "/api/spaces/" + sid + "/search?q=",
				"/api/admin/spaces?q=", "/api/admin/spaces?owner=", "/api/admin/groups?q=", "/api/admin/tenants?q=", "/api/admin/tokens?user=", "/api/admin/grants?user=", "/api/admin/offline-copies?user=", "/api/admin/offline-copies?space=",
				"/api/admin/audit?user=", "/api/admin/audit?kind=", "/api/admin/usage?tenant=", "/api/admin/publishing/traffic?q=", "/api/drop?cursor=",
				"/api/admin/jobs?kind=", "/api/admin/recycle?q=", "/api/settings?space=", "/api/auth/providers?tenant=",
			} {
				if r := root.do("GET", path+b.text, nil); r.code != 400 || r.body["error"] != "invalid" {
					t.Errorf("%s%s: %d %s", path, b.text, r.code, r.raw)
				}
			}
			if r := root.do("GET", "/scim/v2/Users?filter="+b.text, nil); r.code != 400 || !strings.Contains(r.raw, "urn:ietf:params:scim:api:messages:2.0:Error") {
				t.Errorf("SCIM, %s: %d %s", b.name, r.code, r.raw)
			}
			// The name of a file sent is cleaned, not refused.
			root.do("POST", "/api/drop/files?name="+b.text+".txt", "x", "Content-Type", "application/octet-stream").want(t, 201, "")
			// What another site sends the browser back with is answered as before: to the page that says what went wrong.
			for _, path := range []string{"/api/auth/oidc/none/callback?state=", "/api/auth/github/none/callback?error_description=", "/oauth/authorize?client_id="} {
				if r := root.do("GET", path+b.text, nil); r.code >= 500 {
					t.Errorf("%s%s: %d %s", path, b.text, r.code, r.raw)
				}
			}
		}
		root.do("GET", "/api/users?q="+url.QueryEscape("春"), nil).want(t, 200, "")
	})
}

// A cursor in base64 may hold what the query itself may not.
func TestACursorThatHoldsNoTextIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		g := root.mkGroup(t, "Readers", "local")
		var want []string
		for _, name := range []string{"A", "B", "C"} {
			sid := root.do("POST", "/api/spaces", map[string]any{"name": name}).want(t, 201, "").body["id"].(string)
			root.do("POST", "/api/spaces/"+sid+"/groups", map[string]any{"groupId": g, "role": "viewer"}).want(t, 201, "")
			want = append(want, sid)
		}
		// The pages of a group's spaces follow each other by their cursor.
		var got []string
		for next := ""; ; {
			r := root.do("GET", "/api/admin/groups/"+g+"/spaces?limit=1&cursor="+url.QueryEscape(next), nil).want(t, 200, "")
			for _, it := range asList(r.body["items"]) {
				got = append(got, it.(map[string]any)["id"].(string))
			}
			if next, _ = r.body["next"].(string); next == "" || len(got) > len(want) {
				break
			}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v, want %v", got, want)
		}
		for path, cursors := range map[string][]string{
			"/api/admin/tokens":                  {"1:a\x00b", "1:a\xff"},
			"/api/admin/offline-copies":          {"[]", "[\"a\"]", "a"},
			"/api/admin/grants":                  {"1:a\x00b", "1:a\xff"},
			"/api/admin/groups/" + g + "/spaces": {"a", "a\x00b\x00c", "a\xff\x00b", "a\x00\xff"},
		} {
			for _, cur := range cursors {
				if r := root.do("GET", path+"?cursor="+base64.RawURLEncoding.EncodeToString([]byte(cur)), nil); r.code != 400 || r.body["error"] != "invalid" {
					t.Errorf("%s, cursor %q: %d %s", path, cur, r.code, r.raw)
				}
			}
		}
	})
}

// A NUL in a body the database would be asked about is bad input; the text of a
// page, and a backslash before "u0000", are not touched.
func TestABodyThatHoldsANULIsRefused(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("kazuha", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "S"}).want(t, 201, "").body["id"].(string)
		sp := "/api/spaces/" + sid
		g := root.mkGroup(t, "Readers", "local")
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"POST", sp + "/groups", map[string]any{"groupId": "a\x00b", "role": "viewer"}},
			{"POST", sp + "/members", map[string]any{"username": "a\x00b", "role": "viewer"}},
			{"POST", "/api/admin/groups", map[string]any{"name": "a\x00b", "source": "local"}},
			{"POST", "/api/admin/groups/" + g + "/members", map[string]any{"userIds": []string{"a\x00b"}}},
			{"POST", "/api/admin/spaces/" + sid + "/transfer", map[string]any{"userId": "a\x00b"}},
			{"POST", "/api/login", map[string]any{"identifier": "a\x00b", "password": pw}},
			{"POST", "/api/admin/providers", map[string]any{"kind": "oidc", "id": "a\x00b", "name": "a\x00b"}},
			{"POST", "/api/admin/groups/" + g + "/members", `{"userIds": ["\\\u0000"]}`},
		} {
			if r := root.do(c.method, c.path, c.body); r.code != 400 || r.body["error"] != "invalid" {
				t.Errorf("%s %s: %d %s", c.method, c.path, r.code, r.raw)
			}
		}
		const slash = `a \u0000 b` // a backslash and five characters
		if r := root.do("PATCH", "/api/admin/groups/"+g, map[string]any{"description": slash}).want(t, 200, ""); r.body["description"] != slash {
			t.Errorf("%s", r.raw)
		}
		root.do("POST", sp+"/pages", map[string]any{"meta": map[string]any{"title": "Odd"}, "body": "before \x00 after"}).want(t, 201, "")
	})
}

// The name a browser gives itself is any bytes, and never in the way of a sign-in.
func TestASignInWithAUserAgentThatIsNoText(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		a.setup("kazuha", pw)
		for ua, want := range map[string]string{
			"Fire\xfffox": "Firefox", "Fire\x00fox": "Firefox", "\xff\x00": "",
			strings.Repeat("a", store.MaxUserAgent-1) + "春": strings.Repeat("a", store.MaxUserAgent-1),
		} {
			c := a.newClient("")
			r := c.do("POST", "/api/login", map[string]any{"identifier": "kazuha", "password": pw}, "User-Agent", ua)
			if r.code != 200 {
				t.Errorf("%q: %d %s", ua, r.code, r.raw)
				continue
			}
			id := c.do("GET", "/api/session", nil).want(t, 200, "").body["user"].(map[string]any)["id"].(string)
			l, err := store.ListUserSessions(context.Background(), a.st.Q(), id)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, s := range l {
				found = found || s.UserAgent == want
			}
			if !found {
				t.Errorf("%q: no session has %q", ua, want)
			}
		}
	})
}

// A SCIM filter whose value nobody can have finds nobody.
func TestASCIMFilterNobodyMatchesIsAnEmptyList(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newSCIMFx(t, a)
		for _, filter := range []string{
			`userName eq "5f2b0c1e-guid"`, `userName eq ""`, `userName eq "a\u0000@acme.example"`,
			`id eq ""`, `id eq "a\u0000b"`, `externalId eq ""`, `externalId eq "a\u0000b"`,
		} {
			r := f.b("GET", "/Users?filter="+url.QueryEscape(filter), nil)
			if r.code != 200 || r.body["totalResults"] != float64(0) || r.body["Resources"] == nil {
				t.Errorf("Users, %s: %d %s", filter, r.code, r.raw)
			}
		}
		for _, filter := range []string{`displayName eq ""`, `displayName eq "a\u0000b"`, `id eq ""`, `id eq "a\u0000b"`, `externalId eq "a\u0000b"`} {
			r := f.b("GET", "/Groups?filter="+url.QueryEscape(filter), nil)
			if r.code != 200 || r.body["totalResults"] != float64(0) || r.body["Resources"] == nil {
				t.Errorf("Groups, %s: %d %s", filter, r.code, r.raw)
			}
		}
		f.b("POST", "/Users", `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"a\u0000b","userName":"nul@acme.example","active":true}`).want(t, 400, "invalid")
	})
}

func TestAMemberCursorIsText(t *testing.T) {
	t.Parallel()
	for _, cur := range []string{"a\x00b\x00c", "a\xff\x00b", "a\x00\xff"} {
		if c, err := store.ParseMemberCursor(store.MembersByName, base64.RawURLEncoding.EncodeToString([]byte(cur))); err == nil {
			t.Errorf("%q was read as %+v", cur, c)
		}
	}
	want := store.MemberCursor{NameKey: "春", UserID: "U1"}
	if c, err := store.ParseMemberCursor(store.MembersByName, store.MemberCursorString(store.MembersByName, want)); err != nil || *c != want {
		t.Errorf("%+v, %v", c, err)
	}
}
