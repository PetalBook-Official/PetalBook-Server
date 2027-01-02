package api_test

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/spaces"
)

// The password of a link (Core's docs/api.md, "The password of a link").

func (c *client) openLinkWith(link, key, password string) result {
	return c.do("POST", "/api/links/"+link+"/open", map[string]any{"key": key, "password": password})
}

// password sets the password of the page's link, "" for none.
func (f *sharedFx) password(t *testing.T, pw string) result {
	t.Helper()
	return f.mem.do("PATCH", f.sharing(f.id)+"/link", map[string]any{"password": orNull(pw)}).want(t, 200, "")
}

func orNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Every way to a page by its link is shut without the present password, for who came
// by the link before too, and nothing of the page is told.
func TestEveryRouteByALinkWithAPassword(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newGuestsFx(t, a)
		tok := f.otto.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "spaces": []string{f.otto.personalSpace()}}).want(t, 201, "").body["secret"].(string)
		guest := f.guest(t, "203.0.113.90")
		f.otto.openLink(f.link, f.key).want(t, 200, "")
		f.secrets = append(f.secrets, "Plan", f.id, "used.png")
		shut := func(state string) {
			t.Helper()
			for _, rt := range api.Routes() {
				name := rt.Method + " " + rt.Pattern
				if _, ok := sharedRoutes[name]; !ok || name == "POST /api/links/{link}/open" || strings.HasSuffix(name, "/me") || strings.HasSuffix(name, "/accept") {
					continue // leaving, and invitations: they give nothing
				}
				path := strings.NewReplacer("{space}", f.sid, "{id}", f.id, "{path...}", strings.TrimPrefix(f.used, "/")).Replace(rt.Pattern)
				var body any
				var extra []string
				switch {
				case rt.Upload:
					path, body, extra = path+"?name=x.png", "bytes", []string{"Content-Type", "application/octet-stream"}
				case rt.Method != "GET":
					body = map[string]any{"body": "x", "baseRev": "x", "prev": ""}
				}
				for i, c := range []*client{f.otto, guest} {
					r := c.do(rt.Method, path, body, extra...)
					if name == "GET /api/shared" && i == 0 {
						if r.code != 200 || len(r.body["items"].([]any)) != 0 {
							t.Errorf("%s: the page is listed: %s", state, r.raw)
						}
						continue
					}
					if r.code != 404 && r.code != 401 {
						t.Errorf("%s: %s, %d: %d %s", state, name, i, r.code, r.raw)
					}
					f.wantNoSecrets(t, state+", "+name, r.raw+fmt.Sprint(r.resp.Header))
				}
			}
		}
		asked := func(state string) {
			t.Helper()
			for _, c := range []*client{f.otto, guest} {
				none := c.openLink(f.link, f.key).want(t, 403, "link_password_required")
				wrong := c.openLinkWith(f.link, f.key, "not this one").want(t, 403, "link_password_required")
				if none.raw != wrong.raw || len(none.resp.Cookies())+len(wrong.resp.Cookies()) != 0 {
					t.Errorf("%s: %s and %s", state, none.raw, wrong.raw)
				}
				f.wantNoSecrets(t, state, none.raw+fmt.Sprint(none.resp.Header))
				// Who has not the key is not told that there is a password.
				c.openLinkWith(f.link, "AAAAAAAAAAAAAAAAAAAAAA", "correct horse").want(t, 404, "not_found")
			}
		}
		open := func(pw string) {
			t.Helper()
			for _, c := range []*client{f.otto, guest} {
				c.openLinkWith(f.link, f.key, pw).want(t, 200, "")
				c.do("GET", f.shared(""), nil).want(t, 200, "")
				c.do("GET", f.shared("/files"+f.used), nil).want(t, 200, "")
				// Once let in, they are not asked at every look.
				c.openLink(f.link, f.key).want(t, 200, "")
			}
			if r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, ""); r.body["link"].(map[string]any)["opened"] != float64(1) {
				t.Errorf("%s", r.raw)
			}
		}

		if r := f.password(t, "correct horse"); r.body["link"].(map[string]any)["password"] != true || strings.Contains(r.raw, "horse") || strings.Contains(r.raw, "argon") {
			t.Fatalf("%s", r.raw)
		}
		shut("set")
		asked("set")
		shut("asked")
		open("correct horse")
		f.password(t, "battery staple")
		shut("changed")
		guest.openLinkWith(f.link, f.key, "correct horse").want(t, 403, "link_password_required")
		open("battery staple")
		f.password(t, "battery staple") // the same words are another password
		shut("set again")
		open("battery staple")
		if r := f.password(t, ""); r.body["link"].(map[string]any)["password"] != false {
			t.Fatalf("%s", r.raw)
		}
		shut("removed")
		open("")
		// Back to a password: who came while there was none is out.
		f.password(t, "correct horse")
		shut("set once more")
		open("correct horse")
		// A new link keeps the password, and nobody.
		f.link, f.key = linkOf(t, f.mem.do("POST", f.sharing(f.id)+"/link/renew", nil).want(t, 200, ""))
		shut("renewed")
		asked("renewed")
		open("correct horse")
		f.mem.do("PATCH", f.sharing(f.id)+"/link", map[string]any{"ends": a.clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)}).want(t, 200, "")
		a.clock.Advance(2 * time.Hour)
		shut("ended")
		guest.openLinkWith(f.link, f.key, "correct horse").want(t, 404, "not_found")
		f.mem.do("PATCH", f.sharing(f.id)+"/link", map[string]any{"ends": nil}).want(t, 200, "")

		// A block, and its end, give nothing back that the password took.
		otto := mustUserID(t, a, "otto")
		f.mem.do("PUT", f.sharing(f.id)+"/blocked/"+otto, nil).want(t, 204, "")
		f.otto.openLink(f.link, f.key).want(t, 404, "not_found")
		f.password(t, "battery staple")
		f.mem.do("DELETE", f.sharing(f.id)+"/blocked/"+otto, nil).want(t, 204, "")
		shut("unblocked")

		// A token has nothing by a link, with the password neither.
		bot := a.newClient("")
		bot.headers["Authorization"] = "Bearer " + tok
		bot.openLinkWith(f.link, f.key, "battery staple").want(t, 403, "token_scope")
		bot.do("GET", f.shared(""), nil).want(t, 403, "token_scope")
	})
}

// Who has the page by something else than the link is not asked, and gets nothing more by it.
func TestWhoIsNotAskedForThePasswordOfALink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		f.password(t, "correct horse")
		f.mem.openLink(link, key).want(t, 200, "")
		f.mate.openLink(link, key).want(t, 200, "") // of the organisation, which the page is open to
		// A browser keeps that it knew the password where the page is read and where the link is opened.
		var paths []string
		for _, ck := range a.newClient("203.0.113.92").openLinkWith(link, key, "correct horse").want(t, 200, "").resp.Cookies() {
			paths = append(paths, ck.Path)
		}
		if fmt.Sprint(paths) != "["+f.shared("")+" /api/links/"+link+"]" {
			t.Fatalf("%v", paths)
		}
		f.otto.openLink(link, key).want(t, 403, "link_password_required")
		f.mem.do("POST", f.sharing(f.id)+"/people", map[string]any{"people": []map[string]any{{"username": "otto"}}, "access": "read"}).want(t, 200, "")
		f.otto.openLink(link, key).want(t, 200, "")
		f.otto.do("GET", f.shared(""), nil).want(t, 200, "")
		// Taken off the page, they have nothing left of it.
		f.mem.do("DELETE", f.sharing(f.id)+"/people/"+mustUserID(t, a, "otto"), nil).want(t, 200, "")
		f.otto.do("GET", f.shared(""), nil).want(t, 404, "not_found")
		f.otto.openLink(link, key).want(t, 403, "link_password_required")
	})
}

// A whole space by its link: as a page's.
func TestThePasswordOfASpacesLink(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openByLink(t, "read")
		f.otto.openLink(link, key).want(t, 200, "")
		set := func(pw string) result {
			t.Helper()
			return f.mem.do("PATCH", f.path("/sharing/link"), map[string]any{"password": orNull(pw)}).want(t, 200, "")
		}
		fx := &routeAccessFx{a: a, space: f.sid, ownerID: mustUserID(t, a, "mem-acme")}
		shut := func(state string) {
			t.Helper()
			for _, rt := range api.Routes() {
				if rt.Space && !rt.Device {
					if got := fx.decide(t, f.otto, rt); got != "404 not_found" {
						t.Errorf("%s: %s %s: %s", state, rt.Method, rt.Pattern, got)
					}
				}
			}
			if r := f.otto.do("GET", "/api/shared", nil).want(t, 200, ""); len(r.body["items"].([]any)) != 0 {
				t.Errorf("%s: listed: %s", state, r.raw)
			}
			if r := f.otto.do("GET", "/api/spaces", nil).want(t, 200, ""); strings.Contains(r.raw, f.sid) {
				t.Errorf("%s: in the list of spaces", state)
			}
		}
		if r := set("correct horse"); r.body["link"].(map[string]any)["password"] != true {
			t.Fatalf("%s", r.raw)
		}
		shut("set")
		f.wantNoSecrets(t, "the refusal", f.otto.openLink(link, key).want(t, 403, "link_password_required").raw)
		f.otto.openLinkWith(link, key, "nope nope").want(t, 403, "link_password_required")
		f.mem.openLink(link, key).want(t, 200, "")
		f.mate.openLink(link, key).want(t, 200, "")
		f.otto.openLinkWith(link, key, "correct horse").want(t, 200, "")
		f.otto.openLink(link, key).want(t, 200, "")
		f.otto.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "")
		set("battery staple")
		shut("changed")
		f.otto.openLinkWith(link, key, "battery staple").want(t, 200, "")
		set("")
		shut("removed")
		f.otto.openLink(link, key).want(t, 200, "")
		f.otto.do("GET", f.path("/pages/"+f.id), nil).want(t, 200, "")
		a.auth.FlushAudit(ctxBG)
		if n := len(auditOf(t, f.root, "link_password_set")) + len(auditOf(t, f.root, "link_password_changed")) + len(auditOf(t, f.root, "link_password_removed")); n != 3 {
			t.Errorf("%d rows", n)
		}
	})
}

// Guessing stops: from one address at the link, and from many; the owner's new password begins anew.
func TestGuessingThePasswordOfALink(t *testing.T) {
	t.Parallel()
	eachAccountsOnce(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		f.password(t, "correct horse")
		guess := func(c *client) int { return c.openLinkWith(link, key, "a wrong one").code }
		one := a.newClient("198.51.100.1")
		var mu sync.Mutex
		var wg sync.WaitGroup
		tried := 0
		for range 25 { // at once, no more than the limit
			wg.Go(func() {
				c := a.newClient("198.51.100.1")
				if guess(c) == 403 {
					mu.Lock()
					tried++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if tried != 10 {
			t.Fatalf("%d tries", tried)
		}
		r := one.openLinkWith(link, key, "correct horse").want(t, 429, "rate_limited")
		if r.resp.Header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		one.openLink(link, key).want(t, 403, "link_password_required") // not a try
		other := a.newClient("198.51.100.2")
		for range 12 { // the right one costs nothing
			other.openLinkWith(link, key, "correct horse").want(t, 200, "")
			clear(other.cookies)
		}
		for i := range 9 {
			c := a.newClient(fmt.Sprintf("198.51.101.%d", i))
			for range 10 {
				guess(c)
			}
		}
		// The link has had its hundred: who guessed is done, and everybody else still has three.
		a.newClient("198.51.101.1").openLinkWith(link, key, "correct horse").want(t, 429, "rate_limited")
		a.newClient("198.51.102.1").openLinkWith(link, key, "correct horse").want(t, 200, "")
		late := a.newClient("198.51.102.2")
		for range 3 {
			late.openLinkWith(link, key, "a wrong one").want(t, 403, "link_password_required")
		}
		late.openLinkWith(link, key, "correct horse").want(t, 429, "rate_limited")
		other.openLinkWith(link, key, "").want(t, 403, "")
		f.password(t, "battery staple")
		a.newClient("198.51.102.1").openLinkWith(link, key, "battery staple").want(t, 200, "")
		f.password(t, "correct horse")
		a.clock.Advance(16 * time.Minute)
		one.openLinkWith(link, key, "correct horse").want(t, 200, "")
	})
}

func TestWhoSetsThePasswordOfALink(t *testing.T) {
	t.Parallel()
	log := &lockedBuf{}
	debug := slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	opts := pubOpts(func(o *api.Options) { o.Logger = debug })
	opts.spaces = func(o *spaces.Options) { o.Logger = debug }
	eachAccounts(t, opts, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		p := f.sharing(f.id) + "/link"
		set := func(c *client, pw any) result { return c.do("PATCH", p, map[string]any{"password": pw}) }
		set(f.mem, "correct horse").want(t, 404, "not_found") // no link
		link, key := f.openTo(t, f.id, "anyone")
		set(f.mem, "short").want(t, 400, "invalid")
		set(f.mem, 12345678).want(t, 400, "invalid")
		set(f.mem, strings.Repeat("x", 1025)).want(t, 400, "invalid")
		f.mem.do("PATCH", p, map[string]any{"password": "correct horse", "ends": nil}).want(t, 400, "invalid")
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "editor"}).want(t, 201, "")
		set(f.mate, "correct horse").want(t, 403, "no_permission")
		set(f.otto, "correct horse").want(t, 404, "")
		set(f.mem, nil).want(t, 200, "") // nothing to take away
		set(f.adm, "correct horse").want(t, 200, "")
		set(f.adm, nil).want(t, 403, "takeover_required")
		set(f.mem, "battery staple").want(t, 200, "")

		// The public site shows the page to everybody: it is one or the other.
		f.mem.do("PUT", f.path("/publishing"), map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 200, "")
		on := pageGeneral("anyone")
		on["site"] = true
		if r := f.mem.do("PUT", f.sharing(f.id), on).want(t, 409, "public_link_password"); r.body["current"] == nil {
			t.Fatalf("%s", r.raw)
		}
		f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": true}).want(t, 409, "public_link_password")
		guest := a.newClient("203.0.113.91")
		guest.openLinkWith(link, key, "wrong guess").want(t, 403, "link_password_required")
		guest.openLinkWith(link, key, "battery staple").want(t, 200, "")
		set(f.mem, nil).want(t, 200, "")
		f.mem.do("PUT", f.sharing(f.id), on).want(t, 200, "")
		set(f.mem, "correct horse").want(t, 409, "public_link_password")

		a.auth.FlushAudit(ctxBG)
		got := map[string]int{}
		for _, k := range []string{"link_password_set", "link_password_changed", "link_password_removed"} {
			for _, r := range auditOf(t, f.root, k) {
				d := r["detail"].(map[string]any)
				if d["link"] != link || d["page"] != f.id || d["space"] != f.sid || len(d) != 4 {
					t.Errorf("%s: %v", k, d)
				}
				got[k]++
			}
		}
		if fmt.Sprint(got) != "map[link_password_changed:1 link_password_removed:1 link_password_set:1]" {
			t.Errorf("%v", got)
		}
		for _, s := range []string{log.String(), dumpTables(t, a.st)} {
			for _, w := range []string{"correct horse", "battery staple", "wrong guess"} {
				if strings.Contains(s, w) {
					t.Errorf("%q is written somewhere", w)
				}
			}
		}
	})
}

// People behind one address who open a link at once, all with the right password, all get in, at what a password costs:
// a try that runs is not a wrong one, it is waited for.
func TestManyBehindOneAddressOpenALinkWithItsPassword(t *testing.T) {
	t.Parallel()
	o := pubOpts()
	o.mod = func(c *auth.Config) { c.Password = auth.DefaultPasswordParams }
	eachAccountsOnce(t, o, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		f.password(t, "correct horse")
		at := func(n int, pw string) map[int]int {
			var mu sync.Mutex
			var wg sync.WaitGroup
			codes := map[int]int{}
			for range n {
				c := a.newClient("198.51.100.1")
				wg.Go(func() {
					r := c.openLinkWith(link, key, pw)
					mu.Lock()
					defer mu.Unlock()
					codes[r.code]++
				})
			}
			wg.Wait()
			return codes
		}
		if got := at(30, "correct horse"); got[200] != 30 {
			t.Fatalf("%v", got)
		}
		// Nine wrong ones leave one place: the right ones take it in turn.
		if got := at(9, "a wrong one"); got[403] != 9 {
			t.Fatalf("%v", got)
		}
		if got := at(6, "correct horse"); got[200] != 6 {
			t.Fatalf("%v", got)
		}
		if got := at(6, "a wrong one"); got[403] != 1 || got[429] != 5 {
			t.Fatalf("%v", got)
		}
	})
}

// To open a link without its password, or with one that no link can have, costs no hash and no place: however many do it,
// who has the password gets in.
func TestALinkOpenedWithoutItsPasswordCostsNothing(t *testing.T) {
	t.Parallel()
	o := pubOpts()
	o.mod = func(c *auth.Config) { c.Password = auth.DefaultPasswordParams }
	eachAccountsOnce(t, o, func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		link, key := f.openTo(t, f.id, "anyone")
		f.password(t, "correct horse")
		before := a.auth.LinkHashes()
		var wg sync.WaitGroup
		for i := range 150 {
			c := a.newClient(fmt.Sprintf("198.51.100.%d", i%15+1))
			wg.Go(func() {
				none := c.openLink(link, key)
				long := c.openLinkWith(link, key, strings.Repeat("x", 1025))
				if none.code != 403 || none.raw != long.raw {
					t.Errorf("%d %s, %d %s", none.code, none.raw, long.code, long.raw)
				}
			})
		}
		wg.Wait()
		if n := a.auth.LinkHashes() - before; n != 0 {
			t.Errorf("%d hashes", n)
		}
		a.newClient("198.51.100.1").openLinkWith(link, key, "correct horse").want(t, 200, "")
	})
}

// Who can read already is never stopped by the password, is told that the link gives more, and gets that with it.
func TestThePasswordGivesAReaderWhatTheLinkGives(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		edit := pageGeneral("signedIn")
		edit["access"] = "edit"
		link, key := linkOf(t, f.mem.do("PUT", f.sharing(f.id), edit).want(t, 200, ""))
		f.mem.do("POST", f.sharing(f.id)+"/people", map[string]any{"people": []map[string]any{{"username": "otto"}}, "access": "read"}).want(t, 200, "")
		f.mem.do("POST", f.path("/members"), map[string]any{"username": "mate", "role": "viewer"}).want(t, 201, "")
		says := func(r result, access string, more any) {
			t.Helper()
			r.want(t, 200, "")
			if r.body["access"] != access || r.body["editWithPassword"] != more {
				t.Errorf("%s, not %s and %v", r.raw, access, more)
			}
		}
		says(f.otto.openLink(link, key), "edit", nil)
		f.password(t, "correct horse")
		says(f.otto.openLink(link, key), "read", true)
		if r := f.otto.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["access"] != "read" {
			t.Errorf("%s", r.raw)
		}
		f.otto.openLinkWith(link, key, "nope nope").want(t, 403, "link_password_required")
		says(f.otto.openLinkWith(link, key, "correct horse"), "edit", nil)
		if r := f.otto.do("GET", f.shared(""), nil).want(t, 200, ""); r.body["access"] != "edit" {
			t.Errorf("%s", r.raw)
		}
		says(f.otto.openLink(link, key), "edit", nil)
		// Another password takes it again, and a link that only reads gives nothing more.
		f.password(t, "battery staple")
		says(f.otto.openLink(link, key), "read", true)
		f.mem.do("PUT", f.sharing(f.id), pageGeneral("signedIn")).want(t, 200, "")
		says(f.otto.openLink(link, key), "read", nil)
		says(f.otto.openLinkWith(link, key, "not looked at"), "read", nil)
		f.mem.do("PUT", f.sharing(f.id), edit).want(t, 200, "")
		// Who is kept from the link is not told of it, and a password is no way past that.
		f.otto.openLinkWith(link, key, "battery staple").want(t, 200, "")
		f.mem.do("PUT", f.sharing(f.id)+"/blocked/"+mustUserID(t, a, "otto"), nil).want(t, 204, "")
		says(f.otto.openLinkWith(link, key, "battery staple"), "read", nil)
	})
}

// The same of a whole space.
func TestThePasswordGivesAViewerWhatTheLinkOfTheSpaceGives(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		vera := a.addUser("vera", pw, "member")
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Holiday"}).want(t, 201, "").body["id"].(string)
		root.adds(t, sid, "vera", "viewer")
		p := "/api/spaces/" + sid
		link, key := linkOf(t, root.do("PUT", p+"/sharing", byLinkPair("edit")).want(t, 200, ""))
		root.do("PATCH", p+"/sharing/link", map[string]any{"password": "correct horse"}).want(t, 200, "")
		opens := func(r result, access string, more any) {
			t.Helper()
			if r.want(t, 200, ""); r.body["access"] != access || r.body["editWithPassword"] != more {
				t.Errorf("%s, not %s and %v", r.raw, access, more)
			}
		}
		make := func(code int, err string) {
			t.Helper()
			vera.do("POST", p+"/pages", map[string]any{"folder": "", "meta": map[string]any{"title": "Packing"}, "body": "x"}).want(t, code, err)
		}
		opens(vera.openLink(link, key), "read", true)
		make(403, "no_permission")
		vera.openLinkWith(link, key, "nope nope").want(t, 403, "link_password_required")
		opens(vera.openLinkWith(link, key, "correct horse"), "edit", nil)
		make(201, "")
		opens(vera.openLink(link, key), "edit", nil)
	})
}

// A header that says publish, as a push to the repository of the space can bring it, makes nothing public: with a
// password on the link the page stays behind it, and the push is taken as any other.
func TestAPushedHeaderDoesNotPublishPastThePassword(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		f := newSharedFx(t, a)
		f.mem.do("PUT", f.path("/publishing"), map[string]any{"site": true, "slug": "handbook", "fields": []string{}}).want(t, 200, "")
		link, key := f.openTo(t, f.id, "anyone")
		f.password(t, "correct horse")
		sp, release, err := a.mgr.Acquire(ctxBG, f.sid)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		slug := "plan"
		if _, err := sp.SetPublic(space.Author{}, f.id, true, &slug); err != nil {
			t.Fatal(err)
		}
		if err := sp.Flush(); err != nil {
			t.Fatal(err)
		}
		a.h.WaitPublic()
		a.wantPage(t, "/p/handbook/plan", 404)
		r := f.mem.do("GET", f.sharing(f.id), nil).want(t, 200, "")
		if r.body["site"].(map[string]any)["on"] != false || r.body["link"].(map[string]any)["password"] != true {
			t.Errorf("%s", r.raw)
		}
		a.newClient("203.0.113.91").openLink(link, key).want(t, 403, "link_password_required")
		f.mem.do("PUT", f.path("/pages/"+f.id+"/publish"), map[string]any{"publish": true}).want(t, 409, "public_link_password")
	})
}
