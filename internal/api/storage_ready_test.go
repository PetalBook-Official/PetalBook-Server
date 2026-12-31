package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/store"
)

func platforms(t *testing.T, c *client) map[string]map[string]any {
	t.Helper()
	r := c.do("GET", "/api/admin/providers", nil).want(t, 200, "")
	out := map[string]map[string]any{}
	ready, _ := r.body["ready"].(map[string]any)
	if ready == nil || ready["publicAddress"] != true {
		t.Fatal(r.raw)
	}
	for _, p := range ready["platforms"].([]any) {
		m := p.(map[string]any)
		if out[m["type"].(string)] != nil {
			t.Fatalf("two rows of one type: %s", r.raw)
		}
		out[m["type"].(string)] = m
	}
	return out
}

// What an administrator prepares, from the last check of each platform.
func TestThePlatformsSayWhetherTheyAreReady(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		admin, member := ghSetup(t, a)
		is := func(what, state, reason string) map[string]any {
			t.Helper()
			gh := platforms(t, admin)["github"]
			if got, _ := gh["reason"].(string); gh["id"] != "github" || gh["state"] != state || got != reason {
				t.Fatalf("%s: %v", what, gh)
			}
			return gh
		}
		check := func() { admin.do("POST", "/api/admin/providers/github/check", nil).want(t, 200, "") }
		is("set up", "ready", "")
		for _, typ := range []string{"gitlab", "gitea"} {
			if p := platforms(t, admin)[typ]; p["state"] != "off" || p["id"] != typ {
				t.Fatalf("%v", p)
			}
		}
		perms := a.fake.AppPerms
		a.fake.AppPerms = map[string]string{"administration": "write", "metadata": "read"}
		check()
		if m, _ := is("without contents", "attention", "missing_permission")["missing"].([]any); len(m) != 1 || m[0] != "contents" {
			t.Fatalf("%v", m)
		}
		a.fake.AppPerms = perms
		no, yes := false, true
		a.fake.Public = &no
		check()
		is("not for any account", "attention", "not_public")
		a.fake.Public = &yes
		check()
		asked := len(a.fake.Requests())
		is("mended", "ready", "")
		if len(a.fake.Requests()) != asked {
			t.Fatal("GitHub was asked for the list")
		}
		member.do("GET", "/api/admin/providers", nil).want(t, 403, "forbidden")
		signin := a.addUser("signin", pw, "member")
		grantRole(t, a, "R-signin", store.RoleScopeSite, "", store.GrantToUser, mustUserID(t, a, "signin"), "site.signin.manage")
		if r := signin.do("GET", "/api/admin/providers", nil).want(t, 200, ""); r.body["ready"] != nil {
			t.Fatal(r.raw)
		}
	})
}

// An account made ahead has its days from its first sign-in on, once. The space
// of an account that was there before the level stays an old one.
func TestAnAccountMadeAheadHasItsDaysFromItsFirstSignIn(t *testing.T) {
	t.Parallel()
	eachForge(t, func(t *testing.T, a *acc, kind string, f *forgetest.Fake) {
		admin := a.setup("root", pw)
		admin.do("POST", "/api/admin/providers", fgBody(kind, f, nil)).want(t, 201, "")
		ahead := func(name string) {
			if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: name, Role: "member", Password: pw}); err != nil {
				t.Fatal(err)
			}
		}
		in := func(name string) (*client, map[string]any) {
			c := a.newClient("")
			c.do("POST", "/api/login", map[string]any{"identifier": name, "password": pw}).want(t, 200, "")
			for _, s := range c.do("GET", "/api/spaces", nil).want(t, 200, "").body["spaces"].([]any) {
				if m := s.(map[string]any); m["personal"] == true {
					st, _ := m["storage"].(map[string]any)
					n, _ := st["remote"].(map[string]any)
					return c, n
				}
			}
			t.Fatal("no personal space")
			return nil, nil
		}
		ahead("old")
		a.clock.Advance(time.Hour)
		admin.putSetting("storage.remotes.scope", "new").want(t, 200, "")
		a.clock.Advance(time.Hour)
		ahead("new")
		a.clock.Advance(200 * 24 * time.Hour)
		if _, n := in("old"); n != nil && n["deadline"] != nil {
			t.Fatalf("a space from before the level is asked: %v", n)
		}
		_, n := in("new")
		if n == nil || n["overdue"] != false {
			t.Fatalf("%v", n)
		}
		first, err := time.Parse(time.RFC3339, n["deadline"].(string))
		if err != nil || !first.After(a.clock.Now()) {
			t.Fatalf("%v %v", first, err)
		}
		a.clock.Advance(3 * 24 * time.Hour)
		if _, again := in("new"); again["deadline"] != n["deadline"] {
			t.Fatalf("another sign-in moved the day: %v, then %v", n, again)
		}
	})
}
