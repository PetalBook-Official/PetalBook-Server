package api_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
)

// What third-party apps and API tokens may do is asked of the settings at each request
// (Core's docs/api.md, "Third-party apps and tokens: who limits them, who disconnects
// them").

type thirdPartyFx struct {
	credFx
	s     *settings.Service
	token *client
	app   granted
}

func newThirdPartyFx(t *testing.T, a *acc) *thirdPartyFx {
	t.Helper()
	f := &thirdPartyFx{credFx: newCredFx(t, a), s: settings.Of(a.st)}
	_, secret := mkToken(t, f.memA, "write", nil, f.spaceA, f.own)
	f.token = a.bearer(secret, "")
	f.app = grant(t, a, f.memA, "write", f.spaceA, f.own)
	return f
}

func (f *thirdPartyFx) oauth() *client { return f.a.bearer(f.app.access, "") }

// org sets the value organisation A has of a setting; nil: it follows the site.
func (f *thirdPartyFx) org(t *testing.T, key string, v any) {
	t.Helper()
	if err := f.s.SetTenant(context.Background(), f.tenA, key, settings.Change{HasValue: true, Value: v, By: "test"}); err != nil {
		t.Fatal(key, v, err)
	}
}

func (f *thirdPartyFx) space(t *testing.T, id string, v any) {
	t.Helper()
	var word *string
	if s, ok := v.(string); ok {
		word = &s
	}
	if err := f.s.SetSpaceAccess(context.Background(), f.tenA, id, word, "test"); err != nil {
		t.Fatal(err)
	}
}

func listedToolNames(t *testing.T, c *client) []string {
	t.Helper()
	r := c.rpc("tools/list", nil).want(t, 200, "")
	var out []string
	for _, x := range r.body["result"].(map[string]any)["tools"].([]any) {
		out = append(out, x.(map[string]any)["name"].(string))
	}
	return out
}

func (f *thirdPartyFx) write(c *client, space string) toolRes {
	return c.tool("page_create", map[string]any{"space": space, "title": "New", "body": "x\n"})
}

func (f *thirdPartyFx) post(c *client) result {
	return c.do("POST", spacePath(f.spaceA)+"/pages", map[string]any{"meta": map[string]any{"title": "Rest"}, "body": "x\n"})
}

func featureOffIs(t *testing.T, r result, key string) {
	t.Helper()
	r.want(t, 403, "feature_off")
	if r.body["feature"] != key {
		t.Fatalf("feature: %s", r.raw)
	}
}

func TestTheAccessLevelsAreJudgedAtEachRequest(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		app := f.oauth()
		for _, c := range []*client{app, f.token} {
			if !slices.Contains(listedToolNames(t, c), "page_create") {
				t.Fatal("no write tool")
			}
			f.write(c, f.spaceA).ok(t)
		}

		f.org(t, "thirdParty.access", "read")
		for _, c := range []*client{app, f.token} {
			if n := listedToolNames(t, c); slices.Contains(n, "page_create") || !slices.Contains(n, "page_get") {
				t.Fatal(n)
			}
			f.write(c, f.spaceA).refused(t, "token_scope")
		}
		f.post(f.token).want(t, 201, "") // thirdParty.access is of /mcp alone

		f.org(t, "thirdParty.access", "off")
		featureOffIs(t, app.rpc("tools/list", nil), "thirdParty.access")
		featureOffIs(t, f.token.rpc("tools/list", nil), "thirdParty.access")
		f.post(f.token).want(t, 201, "")
		f.org(t, "thirdParty.access", "write")

		f.org(t, "tokens.access", "read")
		f.post(f.token).want(t, 403, "token_scope")
		f.token.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 200, "")
		f.write(f.token, f.spaceA).refused(t, "token_scope")
		f.write(app, f.spaceA).ok(t)
		r := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "w", "access": "write", "spaces": []string{f.spaceA}}).want(t, 400, "invalid")
		if r.body["max"] != "read" {
			t.Fatal(r.raw)
		}
		f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "r", "access": "read", "spaces": []string{f.spaceA}}).want(t, 201, "")

		f.org(t, "tokens.access", "off")
		featureOffIs(t, f.token.do("GET", spacePath(f.spaceA)+"/pages", nil), "tokens.access")
		featureOffIs(t, f.token.rpc("tools/list", nil), "tokens.access")
		featureOffIs(t, f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "r", "access": "read", "spaces": []string{f.spaceA}}), "tokens.access")
		f.write(app, f.spaceA).ok(t)
		f.org(t, "tokens.access", nil)
		f.post(f.token).want(t, 201, "")
	})
}

func TestASpacesOwnAccessIsOfMCPAlone(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.space(t, f.spaceA, "read")
		for _, c := range []*client{f.oauth(), f.token} {
			f.write(c, f.spaceA).refused(t, "token_scope")
			f.write(c, f.own).ok(t)
			c.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).ok(t)
			if !slices.Contains(listedToolNames(t, c), "page_create") {
				t.Fatal("the other space still takes writes")
			}
		}
		f.space(t, f.own, "read")
		if slices.Contains(listedToolNames(t, f.oauth()), "page_create") {
			t.Fatal("write tools where nothing can be written")
		}
		f.space(t, f.own, nil)

		f.space(t, f.spaceA, "off")
		for _, c := range []*client{f.oauth(), f.token} {
			c.tool("page_get", map[string]any{"space": f.spaceA, "id": f.page}).refused(t, "token_scope")
			if got := c.tool("spaces_list", nil).ok(t).r.raw; strings.Contains(got, f.spaceA) || !strings.Contains(got, f.own) {
				t.Fatal(got)
			}
			if got := c.tool("pages_search", map[string]any{"q": "zebra"}).r.raw; strings.Contains(got, f.spaceA) {
				t.Fatal(got)
			}
			if got := c.rpc("resources/list", nil).want(t, 200, "").raw; strings.Contains(got, f.spaceA) {
				t.Fatal(got)
			}
		}
		f.post(f.token).want(t, 201, "")
	})
}

func TestOnlyListedAppsAreAllowed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.org(t, "thirdParty.apps", map[string]any{"mode": "listed", "allow": []any{}})
		for _, c := range []*client{f.oauth(), f.token} {
			r := c.rpc("tools/list", nil).want(t, 403, "app_not_allowed")
			if _, ok := r.body["app"].(string); !ok {
				t.Fatal("no app named: " + r.raw)
			}
		}
		f.post(f.token).want(t, 201, "")
		// The authorization stays, and is refreshed.
		refreshWith(t, a, f.app.cid, f.app.refresh).want(t, 200, "")
		f.org(t, "thirdParty.apps", map[string]any{"mode": "listed", "allow": []any{"@local"}})
		f.oauth().rpc("tools/list", nil).want(t, 200, "")
		f.token.rpc("tools/list", nil).want(t, 403, "app_not_allowed")
	})
}

func TestAuthorizationsAndTokensAgeOut(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		_, forever := mkToken(t, f.memA, "read", ptr(0), f.spaceA)
		a.clock.Advance(24*time.Hour - 5*time.Minute)
		f.org(t, "thirdParty.maxDays", 1)
		r := refreshWith(t, a, f.app.cid, f.app.refresh).want(t, 200, "")
		f.app.access, f.app.refresh = r.body["access_token"].(string), r.body["refresh_token"].(string)
		f.oauth().rpc("tools/list", nil).want(t, 200, "")
		a.clock.Advance(6 * time.Minute)
		f.oauth().rpc("tools/list", nil).want(t, 401, "token_expired")
		refreshWith(t, a, f.app.cid, f.app.refresh).want(t, 400, "invalid_grant")
		f.org(t, "thirdParty.maxDays", 2)
		f.oauth().rpc("tools/list", nil).want(t, 200, "")

		old := a.bearer(forever, "")
		old.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 200, "")
		f.org(t, "tokens.maxDays", 1)
		old.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 401, "token_expired")
		old.rpc("tools/list", nil).want(t, 401, "token_expired")
		for _, x := range f.memA.do("GET", "/api/account/tokens", nil).want(t, 200, "").body["tokens"].([]any) {
			m := x.(map[string]any)
			created, _ := time.Parse(time.RFC3339, m["created"].(string))
			ends, _ := time.Parse(time.RFC3339, m["expires"].(string))
			if ends.Sub(created) != 24*time.Hour || m["state"] != "expired" {
				t.Fatal(m)
			}
		}
		// A day has passed: the session proves itself again.
		f.memA.reverify(t)
		for _, days := range []any{0, 2} {
			r := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "n", "spaces": []string{f.spaceA}, "expiresInDays": days}).want(t, 400, "invalid")
			if r.body["maxDays"] != float64(1) {
				t.Fatal(r.raw)
			}
		}
		made := f.memA.do("POST", "/api/account/tokens", map[string]any{"name": "n", "spaces": []string{f.spaceA}}).want(t, 201, "").body["token"].(map[string]any)
		created, _ := time.Parse(time.RFC3339, made["created"].(string))
		if ends, _ := time.Parse(time.RFC3339, made["expires"].(string)); ends.Sub(created) != 24*time.Hour {
			t.Fatal(made)
		}
		f.org(t, "tokens.maxDays", 30)
		old.do("GET", spacePath(f.spaceA)+"/pages", nil).want(t, 200, "")
	})
}

// onFirstRead runs f when the body is first asked for: a setting that changes
// while a body is on its way.
type onFirstRead struct {
	once sync.Once
	f    func()
	r    io.Reader
}

func (o *onFirstRead) Read(p []byte) (int, error) {
	o.once.Do(o.f)
	return o.r.Read(p)
}

func TestASettingMadeStricterHoldsForABodyThatArrivesLate(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		late := func(c *client, path, body, key string, v any) result {
			t.Helper()
			f.org(t, key, nil)
			return c.do("POST", path, &onFirstRead{f: func() { f.org(t, key, v) }, r: strings.NewReader(body)},
				"Accept", "application/json, text/event-stream")
		}
		rest := `{"meta":{"title":"Late"},"body":"x\n"}`
		pages := spacePath(f.spaceA) + "/pages"
		late(f.token, pages, rest, "tokens.access", "read").want(t, 403, "token_scope")
		featureOffIs(t, late(f.token, pages, rest, "tokens.access", "off"), "tokens.access")
		f.org(t, "tokens.access", nil)
		call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"page_create","arguments":{"space":"` + f.spaceA + `","title":"Late","body":"x\n"}}}`
		featureOffIs(t, late(f.oauth(), "/mcp", call, "thirdParty.access", "off"), "thirdParty.access")
		r := late(f.oauth(), "/mcp", call, "thirdParty.access", "read").want(t, 200, "")
		if !strings.Contains(r.raw, "token_scope") {
			t.Fatal(r.raw)
		}
	})
}

// Judging a request reads the settings from their cache: it adds no query.
func TestJudgingACredentialAddsNoQuery(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		f.org(t, "thirdParty.access", "read")
		f.org(t, "thirdParty.maxDays", 30)
		f.org(t, "tokens.maxDays", 30)
		f.space(t, f.own, "read")
		var asked atomic.Int64
		for _, c := range []*client{f.oauth(), f.token} {
			c.rpc("tools/list", nil).want(t, 200, "")
			a.st.ObserveQueries(func(q string) {
				if strings.Contains(q, "layered_settings") {
					asked.Add(1)
				}
			})
			c.rpc("tools/list", nil).want(t, 200, "")
			a.st.ObserveQueries(nil)
		}
		if asked.Load() != 0 {
			t.Fatal(asked.Load(), "queries of the settings")
		}
	})
}

// A write of thirdParty.apps says which document it was made from, a bad entry is
// named, and the audit names the layer and the organisation.
func TestAppListWritesAndTheirAudit(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newThirdPartyFx(t, a)
		path := "/api/admin/tenants/" + f.tenA + "/settings/thirdParty.apps"
		empty := map[string]any{"mode": "any", "allow": []any{}, "block": []any{}}
		one := map[string]any{"mode": "any", "block": []any{"One.Example"}}
		f.admA.do("PUT", path, map[string]any{"value": one}).want(t, 400, "invalid")
		r := f.admA.do("PUT", path, map[string]any{"value": map[string]any{"mode": "any", "block": []any{"https://one.example/x"}}, "base": nil}).want(t, 400, "invalid")
		if r.body["entry"] != "https://one.example/x" {
			t.Fatal(r.raw)
		}
		f.admA.do("PUT", path, map[string]any{"value": one, "base": nil}).want(t, 200, "")
		r = f.admA.do("PUT", path, map[string]any{"value": empty, "base": nil}).want(t, 409, "conflict")
		cur, _ := r.body["current"].(map[string]any)
		if cur == nil || fmt.Sprint(cur["block"]) != "[one.example]" {
			t.Fatal(r.raw)
		}
		f.admA.do("PUT", path, map[string]any{"value": empty, "base": cur}).want(t, 200, "")

		rows := f.admA.do("GET", "/api/admin/audit?kind=setting_changed", nil).want(t, 200, "").raw
		for _, want := range []string{`"layer":"tenant"`, `"tenant":"` + f.tenA + `"`, `"key":"thirdParty.apps"`} {
			if !strings.Contains(rows, want) {
				t.Fatalf("no %s in %s", want, rows)
			}
		}
	})
}
