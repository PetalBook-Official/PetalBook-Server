package api_test

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/moderation"
	"petalbook.app/server/internal/store"
)

func wantNameRefused(t *testing.T, r result, field, word string) {
	t.Helper()
	r.want(t, 422, "content_refused")
	if r.body["field"] != field || strings.Join(strs(r.body["words"]), "|") != word || r.body["places"] != nil ||
		r.body["message"] != "This name cannot be used. Choose another one." {
		t.Fatal(r.raw)
	}
}

func TestANameWithARefusedWordIsRefusedWhereAPersonChoosesIt(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{realNames: true}, func(t *testing.T, a *acc) {
		root, srv := orgSetup(t, a)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		addWords(t, root, "", "refuse", "zzrefuse", "违禁示例")
		anon := a.newClient("203.0.113.1")

		// Registration, with an organisation and without.
		reg := func(name string) result {
			a.clock.Advance(time.Minute)
			return anon.do("POST", "/api/register", map[string]any{"name": name, "email": "reg@example.test", "password": pw, "acceptTerms": true})
		}
		wantNameRefused(t, reg("Li ZZrefuse"), "name", "ZZrefuse")
		wantNameRefused(t, regOrg(anon, "Acme 违禁示例", "acme", nil), "organizationName", "违禁示例")
		wantNameRefused(t, regOrg(anon, "Acme", "zzrefuse", nil), "organizationSlug", "zzrefuse")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM registrations`); n != 0 {
			t.Fatal(n, "registrations")
		}
		reg("Li Wen").want(t, 202, "")

		// A mailed code: the ticket is good for another name.
		codeBegin(a.newClient("203.0.113.2"), "code@example.test").want(t, 202, "")
		c := a.newClient("203.0.113.3")
		ticket := codeFinish(c, "code@example.test", mailedCode(t, a, srv, "code@example.test", 1)).want(t, 200, "").body["signup"].(map[string]any)["ticket"]
		signup := func(name string) result {
			return c.do("POST", "/api/auth/email/signup", map[string]any{"ticket": ticket, "name": name, "acceptTerms": true})
		}
		wantNameRefused(t, signup("zzrefuse"), "name", "zzrefuse")
		signup("Li Wen").want(t, 201, "")

		// An invitation: what the inviter filled in is not the person's choice, but makes no username.
		tok := root.do("POST", "/api/admin/tenants", map[string]any{"slug": "invited", "name": "Invited", "admin": map[string]any{"name": "Zzrefuse Wen", "email": ""}}).
			want(t, 201, "").body["invite"].(map[string]any)["token"]
		accept := func(name string) result {
			return a.newClient("203.0.113.4").do("POST", "/api/invites/accept", map[string]any{"token": tok, "name": name, "password": pw})
		}
		wantNameRefused(t, accept("Another zzrefuse"), "name", "zzrefuse")
		u := accept(" Zzrefuse  Wen").want(t, 201, "").user()
		if name := u["username"].(string); !strings.HasPrefix(name, "user-") {
			t.Fatal(name)
		}

		// One's own account: nothing of the request is done, and the change of the month is kept.
		before := c.do("GET", "/api/account", nil).want(t, 200, "").user()
		wantNameRefused(t, c.do("PATCH", "/api/account", map[string]any{"name": "zzrefuse", "lang": "zh"}), "name", "zzrefuse")
		wantNameRefused(t, c.do("PATCH", "/api/account", map[string]any{"name": "Fine", "username": "li-zzrefuse"}), "username", "zzrefuse")
		if after := c.do("GET", "/api/account", nil).want(t, 200, "").user(); after["name"] != before["name"] || after["username"] != before["username"] || after["lang"] != before["lang"] {
			t.Fatalf("%v\n%v", before, after)
		}
		c.do("PATCH", "/api/account", map[string]any{"name": "Fine", "username": "li-fine"}).want(t, 200, "")

		// Organisations: their maker and their own administrator are held to the words, the site is not.
		wantNameRefused(t, c.do("POST", "/api/tenants", map[string]any{"name": "zzrefuse", "slug": "fine"}), "organizationName", "zzrefuse")
		wantNameRefused(t, c.do("POST", "/api/tenants", map[string]any{"name": "Fine", "slug": "a-zzrefuse"}), "organizationSlug", "zzrefuse")
		org := c.do("POST", "/api/tenants", map[string]any{"name": "Fine", "slug": "fine"}).want(t, 201, "").body["tenant"].(map[string]any)["id"].(string)
		c.do("PUT", "/api/session/tenant", map[string]any{"tenant": org}).want(t, 200, "")
		wantNameRefused(t, c.do("PATCH", "/api/admin/tenants/"+org, map[string]any{"name": "zzrefuse"}), "organizationName", "zzrefuse")
		root.do("PATCH", "/api/admin/tenants/"+org, map[string]any{"name": "By zzrefuse"}).want(t, 200, "")
		c.do("PATCH", "/api/admin/tenants/"+org, map[string]any{"name": "by  ZZREFUSE"}).want(t, 200, "") // it is called that already
		root.do("POST", "/api/admin/tenants", map[string]any{"slug": "x-zzrefuse", "name": "zzrefuse"}).want(t, 201, "")

		// A person an administrator adds.
		if name := root.do("POST", adminUsers, map[string]any{"name": "zzrefuse", "email": "made@example.test"}).want(t, 201, "").user()["username"].(string); !strings.HasPrefix(name, "user-") {
			t.Fatal(name)
		}
	})
}

func TestTheNameOfASharedSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addWords(t, f.root, "", "refuse", "zzrefuse")
		addWords(t, f.admB, f.tenB, "refuse", "zzours")
		spacesBefore := rowCount(t, a, `SELECT COUNT(*) FROM spaces`)
		make := func(c *client, name string) result {
			return c.do("POST", "/api/spaces", map[string]any{"name": name})
		}
		wantNameRefused(t, make(f.memB, "Our zzours"), "name", "zzours")
		wantNameRefused(t, make(f.memB, "zzrefuse"), "name", "zzrefuse")
		make(f.memB, " ").want(t, 400, "invalid")
		if n := rowCount(t, a, `SELECT COUNT(*) FROM spaces`); n != spacesBefore {
			t.Fatal("a refused space was made")
		}
		make(f.memA, "Our zzours").want(t, 201, "") // another organisation's words
		sid := make(f.memB, "Notes").want(t, 201, "").body["id"].(string)
		wantNameRefused(t, f.memB.do("PATCH", "/api/spaces/"+sid, map[string]any{"name": "zzours", "inbox": "In"}), "name", "zzours")
		if sp := f.memB.do("GET", "/api/spaces/"+sid, nil).want(t, 200, "").body["space"].(map[string]any); sp["name"] != "Notes" || sp["inbox"] == "In" {
			t.Fatal(sp)
		}
		// A personal space is its person's own.
		a.h.WaitPublic() // the names given above are looked at
		moderation.FilterOf(a.st).Watch(func(x moderation.Text) { t.Errorf("read %q", x.Value) })
		f.memB.do("PATCH", "/api/spaces/"+f.memB.personalSpace(), map[string]any{"name": "zzrefuse"}).want(t, 200, "")
		a.h.WaitPublic()
	})
}

func TestAFlaggedNameIsTakenAndReported(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		addWords(t, f.root, "", "flag", "zzflag")
		addWords(t, f.admB, f.tenB, "flag", "zzours")
		open := func(c *client) []map[string]any { t.Helper(); a.h.WaitPublic(); return filterReportsOf(t, c) }
		// A person: to the site, though the organisation has an administrator.
		f.memB.do("PATCH", "/api/account", map[string]any{"name": "Miss ZZflag"}).want(t, 200, "")
		rs := open(f.root)
		if len(rs) != 1 || rs[0]["kind"] != "person" || rs[0]["title"] != "Miss ZZflag" || strings.Join(entriesOfReport(rs[0]), "/") != "ZZflag" || rs[0]["person"].(map[string]any)["id"] != f.userB {
			t.Fatalf("%v", rs)
		}
		// The same word again is in the open report already; one's own words are no person's.
		f.memB.do("PATCH", "/api/account", map[string]any{"username": "zzflag-b"}).want(t, 200, "")
		f.memB.do("PATCH", "/api/account", map[string]any{"name": "zzours"}).want(t, 200, "")
		if rs := open(f.root); len(rs) != 1 || len(entriesOfReport(rs[0])) != 1 {
			t.Fatalf("%v", rs)
		}
		// A space, by the organisation's own word: to it. The site's word goes to the site.
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "The zzours"}).want(t, 201, "").body["id"].(string)
		if rs := open(f.admB); len(rs) != 1 || rs[0]["kind"] != "space" || rs[0]["title"] != "The zzours" {
			t.Fatalf("%v", rs)
		}
		f.memB.do("PATCH", "/api/spaces/"+sid, map[string]any{"name": "The zzflag"}).want(t, 200, "")
		if rs := open(f.root); len(rs) != 2 {
			t.Fatalf("%v", rs)
		}
		// There is no kind of report for an organisation: nothing is reported of its name.
		n := rowCount(t, a, `SELECT COUNT(*) FROM reports`)
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB, map[string]any{"name": "zzflag"}).want(t, 200, "")
		a.h.WaitPublic()
		if rowCount(t, a, `SELECT COUNT(*) FROM reports`) != n {
			t.Fatal("reported")
		}
		if u, err := store.GetUser(ctxBG, a.st.Q(), store.AllTenants(), f.userB); err != nil || u.Name != "zzours" {
			t.Fatal(u, err)
		}
	})
}
