package api_test

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// app is an installed app with the sign-in of a person.
type app struct {
	*device
	id, refresh string
}

const signinHeader = "PetalBook-Signin"

// beginApp begins the sign-in of an app and gives a client whose requests are a part of it.
func (a *acc) beginApp(t *testing.T, in obj) *client { return a.beginAppAt(t, "", in) }

func (a *acc) beginAppAt(t *testing.T, ip string, in obj) *client {
	t.Helper()
	r := a.newClient(ip).do("POST", "/api/app/signin", in).want(t, 200, "")
	c := a.newClient("")
	c.headers[signinHeader] = r.body["secret"].(string)
	c.attempt, _ = r.body["attempt"].(string)
	if !strings.HasPrefix(c.headers[signinHeader], "pbs_") || r.body["attempt"] == "" || r.body["expires"] == "" {
		t.Fatalf("%s", r.raw)
	}
	return c
}

func phoneApp() obj { return obj{"client": "ios", "os": "ios", "deviceName": " Edith's\u200b phone "} }

func appOf(t *testing.T, a *acc, r result) *app {
	t.Helper()
	d := r.body["device"].(obj)
	return &app{device: &device{t: t, a: a, url: a.listen(), tok: r.body["access_token"].(string)}, id: d["id"].(string), refresh: r.body["refresh_token"].(string)}
}

func (a *acc) signInApp(t *testing.T, username string) *app {
	t.Helper()
	c := a.beginApp(t, phoneApp())
	c.do("POST", "/api/login", good(username)).want(t, 200, "")
	return appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
}

func (a *acc) form(path string, v url.Values) result {
	return a.newClient("").do("POST", path, v.Encode(), "Content-Type", "application/x-www-form-urlencoded")
}

func (p *app) clientID() string { return p.a.public + "/oauth/clients/ios" }

// ask gives the answer for a refresh token.
func (p *app) refreshWith(tok string) result {
	return p.a.form("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "client_id": {p.clientID()}, "refresh_token": {tok}})
}

func (p *app) renew(t *testing.T) {
	t.Helper()
	r := p.refreshWith(p.refresh).want(t, 200, "")
	p.tok, p.refresh = r.body["access_token"].(string), r.body["refresh_token"].(string)
}

func wantRefused(t *testing.T, r result, reason, copies string) {
	t.Helper()
	r.want(t, 400, "invalid_grant")
	if r.body["petalbook_reason"] != reason || r.body["copies"] != copies {
		t.Fatalf("want %s and %s: %s", reason, copies, r.raw)
	}
}

// The whole way of an app: the sign-in on the web's routes, its device, and what the
// credential is good for.
func TestAnAppSignsIn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("thirdParty.access", "off").want(t, 200, "") // the apps do not depend on it
		tm := newTeam(t, a)
		newPage(t, tm.owner, tm.sid, "One")
		a.flush(tm.sid)

		c := a.beginApp(t, phoneApp())
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 401, "unauthenticated")
		c.do("POST", "/api/login", good("edith")).want(t, 200, "")
		// What it has now is no session but for what a sign-in needs.
		if u := c.do("GET", "/api/session", nil).want(t, 200, "").user(); u == nil || u["id"] != tm.editorID {
			t.Fatalf("%v", u)
		}
		for _, p := range []string{"/api/spaces", "/api/account/tokens", "/api/spaces/" + tm.sid + "/tree", "/api/account/sessions"} {
			c.do("GET", p, nil).want(t, 409, "signin_unfinished")
			c.do("GET", p, nil, signinHeader, "").want(t, 409, "signin_unfinished")
		}
		c.do("POST", "/api/account/password", obj{"new": "another long password"}).want(t, 409, "signin_unfinished")
		if u := c.do("GET", "/api/session", nil, signinHeader, "").want(t, 200, "").user(); u != nil {
			t.Fatalf("without the secret it is nobody's: %v", u)
		}
		// Neither another attempt nor a browser's session finishes it.
		other := a.beginApp(t, phoneApp())
		other.cookies = c.cookies
		other.do("POST", "/api/app/signin/finish", obj{}).want(t, 403, "forbidden")
		tm.editor.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "signin_expired")
		tm.editor.do("POST", "/api/app/signin/finish", obj{}, signinHeader, c.headers[signinHeader]).want(t, 403, "forbidden")

		again := a.newClient("")
		again.headers = c.headers
		for k, v := range c.cookies {
			again.cookies[k] = v
		}
		r := c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		if len(c.cookies) != 0 {
			t.Error("the session on the way is still there")
		}
		if d := r.body["device"].(obj); d["name"] != "Edith's phone" || r.body["token_type"] != "Bearer" || r.body["expires_in"] != 600.0 {
			t.Fatalf("%s", r.raw)
		}
		if same := again.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""); same.raw != r.raw {
			t.Error("a repeat gets another answer")
		}
		a.newClient("").do("POST", "/api/app/signin/finish", obj{}, signinHeader, c.headers[signinHeader]).want(t, 401, "unauthenticated")
		a.clock.Advance(2 * time.Minute)
		again.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "signin_expired")

		p := appOf(t, a, r)
		if u := p.ask("GET", "/api/session", nil).want(t, 200, "").body["user"].(obj); u["id"] != tm.editorID {
			t.Fatalf("%v", u)
		}
		// Every space of its person, and none of anyone else's.
		if l := p.ask("GET", "/api/app/copies", nil).want(t, 200, "").body["copies"].([]any); len(l) != 2 {
			t.Fatalf("%v", l)
		}
		theirs := tm.outsider.personalSpace()
		p.keep(theirs).want(t, 404, "not_found")
		p.changes(tm.sid, "")
		p.keep(tm.sid).want(t, 200, "")
		p.apply(tm.sid, "chg-1", newFile("AAAAAAAAA1", "Two.md", "marigold")).want(t, 200, "")
		if h := p.headOf(theirs, 0); h["state"] != "gone" {
			t.Fatalf("%v", h)
		}
		// And nothing but the routes of a device.
		for _, path := range []string{"/api/spaces", "/api/account", "/api/users", "/api/spaces/" + tm.sid + "/tree", "/api/meta"} {
			p.ask("GET", path, nil).want(t, 403, "token_scope")
		}
		root.putSetting("thirdParty.access", "write").want(t, 200, "")
		if r := p.ask("POST", "/mcp", obj{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); r.code != 403 {
			t.Fatalf("/mcp: %d %s", r.code, r.raw)
		}

		// Its access token is over after ten minutes, which says nothing of the copies.
		a.clock.Advance(11 * time.Minute)
		if r := p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_expired"); r.body["copies"] != nil {
			t.Fatalf("%s", r.raw)
		}
		p.renew(t)
		p.ask("GET", "/api/app/copies", nil).want(t, 200, "")

		// The person signs in again on the device: it stays one device, with its copies.
		c = a.beginApp(t, obj{"client": "ios", "os": "ios", "device": p.id})
		c.do("POST", "/api/login", good("edith")).want(t, 200, "")
		next := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		if next.id != p.id {
			t.Fatalf("%s, then %s", p.id, next.id)
		}
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_expired")
		wantRefused(t, p.refreshWith(p.refresh), "replaced", "keep")
		next.renew(t)
		// Another person's device id is worth nothing.
		c = a.beginApp(t, obj{"client": "ios", "os": "ios", "device": p.id})
		c.do("POST", "/api/login", good("oscar")).want(t, 200, "")
		if o := appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")); o.id == p.id {
			t.Fatal("another person has the device")
		}
		next.renew(t)
		if n := a.countRows(t, `SELECT COUNT(*) FROM sessions WHERE client = 'signin'`); n != 0 {
			t.Errorf("%d sessions of sign-ins are left", n)
		}
	})
}

func TestTheRefreshOfAnApp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		p := a.signInApp(t, "edith")

		// The answer was lost, for a minute and for a day.
		first := p.refresh
		r := p.refreshWith(first).want(t, 200, "")
		if again := p.refreshWith(first).want(t, 200, ""); again.raw != r.raw {
			t.Error("two requests at once get two answers")
		}
		a.clock.Advance(26 * time.Hour)
		lost := r.body["refresh_token"].(string)
		p.renew(t) // still with the first
		if p.refresh == lost {
			t.Fatal("the lost answer again, a day later")
		}
		p.renew(t) // the answer came: the first is void now
		a.clock.Advance(2 * time.Minute)
		p.renew(t)

		// Tokens nobody made, from the address of the app, do not turn its own away.
		for range 12 {
			p.refreshWith("pbr_x")
		}
		p.refreshWith("pbr_x").want(t, 429, "temporarily_unavailable")
		p.renew(t)
		a.clock.Advance(2 * time.Minute)

		// One token is looked up sixty times a minute, whatever comes of it, and the device goes on.
		cut := strings.LastIndex(p.refresh, ".")
		for range 60 {
			p.refreshWith(p.refresh[:cut] + ".wrong")
		}
		p.refreshWith(p.refresh[:cut]+".wrong").want(t, 429, "temporarily_unavailable")
		a.clock.Advance(2 * time.Minute)
		p.renew(t)

		// Guesses change nothing, and are told nothing.
		i := strings.LastIndex(p.refresh, ".")
		for _, tok := range []string{"pbr_x", p.refresh[:i] + ".wrong", "pbr_nothing.0.x.y", ""} {
			if r := p.refreshWith(tok).want(t, 400, "invalid_grant"); r.body["petalbook_reason"] != nil || r.body["copies"] != nil {
				t.Fatalf("%s: %s", tok, r.raw)
			}
		}
		// A copy of an old one: the sign-in ends, for both.
		wantRefused(t, p.refreshWith(first), "reuse_detected", "keep")
		wantRefused(t, p.refreshWith(p.refresh), "reuse_detected", "keep")
		if r := p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked"); r.body["copies"] != "keep" {
			t.Fatalf("%s", r.raw)
		}

		// Two at once with a new token: both get the same answer.
		p = a.signInApp(t, "edith")
		var wg sync.WaitGroup
		raws := make([]string, 4)
		for i := range raws {
			wg.Go(func() { raws[i] = p.refreshWith(p.refresh).raw })
		}
		wg.Wait()
		for _, raw := range raws {
			if raw != raws[0] || !strings.Contains(raw, "access_token") {
				t.Fatalf("%q", raws)
			}
		}

		root.reverify(t)
		// What each end says.
		p = a.signInApp(t, "edith")
		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": true}).want(t, 200, "")
		wantRefused(t, p.refreshWith(p.refresh), "account_disabled", "keep")
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_owner_disabled")
		root.do("PATCH", "/api/users/"+tm.editorID, obj{"disabled": false}).want(t, 200, "")
		p.renew(t)
		root.putSetting("apps.access", "refuse").want(t, 200, "")
		wantRefused(t, p.refreshWith(p.refresh), "app_refused", "keep")
		p.ask("GET", "/api/app/copies", nil).want(t, 403, "app_refused")
		a.newClient("").do("POST", "/api/app/signin", phoneApp()).want(t, 403, "app_refused")
		root.putSetting("apps.access", "allow").want(t, 200, "")
		root.putSetting("apps.platforms", []string{"desktop"}).want(t, 200, "")
		a.newClient("").do("POST", "/api/app/signin", phoneApp()).want(t, 403, "app_refused")
		root.putSetting("apps.platforms", []string{"*"}).want(t, 200, "")
		p.renew(t)

		p.keep(tm.sid).want(t, 200, "")
		a.form("/oauth/revoke", url.Values{"token": {"pbr_x"}, "client_id": {p.clientID()}}).want(t, 200, "")
		p.renew(t)
		a.form("/oauth/revoke", url.Values{"token": {p.refresh}, "client_id": {p.clientID()}}).want(t, 200, "")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")

		// Unused for longer than the site allows.
		p = a.signInApp(t, "edith")
		a.clock.Advance(60 * 24 * time.Hour)
		p.renew(t) // the sessions' thirty days are a default, and not for apps
		root = a.newClient("")
		root.do("POST", "/api/login", good("root")).want(t, 200, "")
		root.putSetting("apps.idleDays", 7).want(t, 200, "")
		a.clock.Advance(8 * 24 * time.Hour)
		if r := p.refreshWith(p.refresh); r.body["petalbook_idle_days"] != 7.0 {
			t.Fatalf("%s", r.raw)
		}
		wantRefused(t, p.refreshWith(p.refresh), "expired", "keep")
	})
}

// What ends a person's sessions everywhere ends their apps, and the purge of their
// account has the copies removed.
func TestWhatEndsAnApp(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		p := a.signInApp(t, "edith")
		tm.editor.changePassword(t, pw, pw+"2")
		p.renew(t) // one's own new password keeps it
		tm.editor.do("DELETE", "/api/account/sessions", nil).want(t, 200, "")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
		if n := a.countRows(t, `SELECT COUNT(*) FROM app_devices WHERE ended_by = 'self'`); n != 1 {
			t.Fatal(n)
		}

		p = a.signInApp(t, "victor")
		tm.outsider.do("DELETE", "/api/users/"+tm.viewerID+"/sessions", nil).want(t, 403, "")
		p.renew(t)
		root.do("DELETE", "/api/users/"+tm.viewerID+"/sessions", nil).want(t, 200, "")
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		p = a.signInApp(t, "victor")
		root.do("POST", "/api/users/"+tm.viewerID+"/password", obj{"password": pw}).want(t, 204, "")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")

		// A held sign-in makes no device until the hold is lifted.
		c := a.beginApp(t, phoneApp())
		if r := c.do("POST", "/api/login", good("victor")).want(t, 200, ""); r.body["hold"] != "password" {
			t.Fatalf("%s", r.raw)
		}
		if r := c.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "signin_unfinished"); r.body["needs"] != "password" {
			t.Fatalf("%s", r.raw)
		}
		c.do("POST", "/api/account/password", obj{"new": pw + "3"}).want(t, 204, "")
		p = appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
		p.keep(tm.sid).want(t, 200, "")

		// The account goes: at first it could come back, and then it is purged.
		a.exec(t, `UPDATE users SET deleted_at = 1, recycle_item = 'I1' WHERE id = ?`, tm.viewerID)
		a.auth.Forget(tm.viewerID)
		wantRefused(t, p.refreshWith(p.refresh), "account_disabled", "keep")
		if err := a.st.Tx(context.Background(), func(q store.Q) error {
			return store.PurgeUserData(context.Background(), q, tm.viewerID, "I1", a.clock.Now())
		}); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, p.refreshWith(p.refresh), "account_deleted", "remove")
	})
}

// A sign-in that still needs an agreement says to which terms, so that the page can ask.
func TestASignInOfAnAppSaysWhichTermsItNeeds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		newTeam(t, a)
		root.putSetting("legal.version", "v2").want(t, 200, "")
		c := a.beginApp(t, phoneApp())
		c.do("POST", "/api/login", good("victor")).want(t, 200, "")
		r := c.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "signin_unfinished")
		if r.body["needs"] != "terms" || r.body["layer"] != "site" || r.body["version"] != "v2" || r.body["termsUrl"] == nil || r.body["privacyUrl"] == nil {
			t.Fatalf("%s", r.raw)
		}
		c.do("POST", "/api/account/terms", obj{"layer": "site", "version": "v2"}).want(t, 200, "")
		appOf(t, a, c.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, ""))
	})
}

// An account that an administrator deletes takes the apps with it, and brings none of
// them back: a phone that was lost stays out after a restore.
func TestADeletedAccountEndsItsAppsForGood(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		p := a.signInApp(t, "victor")
		p.keep(tm.sid).want(t, 200, "")
		item := root.do("DELETE", "/api/users/"+tm.viewerID, obj{"reason": "left"}).want(t, 200, "").body["id"].(string)
		if n := a.countRows(t, `SELECT COUNT(*) FROM app_devices WHERE ended > 0 AND ended_by = 'admin'`); n != 1 {
			t.Errorf("%d devices ended", n)
		}
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, `SELECT COUNT(*) FROM audit_log WHERE kind = 'device_signed_out'`); n != 1 {
			t.Errorf("%d rows of the log", n)
		}
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
		root.do("POST", "/api/admin/recycle/"+item+"/restore", obj{}).want(t, 200, "")
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
	})
}

// A password reset by a mailed link takes the account back, as a temporary password does.
func TestAResetLinkEndsTheApps(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		p := a.signInApp(t, "tang")
		anon := a.newClient("")
		forgot(anon, "tang").want(t, 202, "")
		link := srv.Wait(1)[0].Token(t)
		anon.do("POST", "/api/password/reset", obj{"token": link, "password": "short"}).want(t, 400, "invalid")
		p.renew(t) // nothing was reset
		anon.do("POST", "/api/password/reset", obj{"token": link, "password": pw + "2"}).want(t, 204, "")
		p.ask("GET", "/api/app/copies", nil).want(t, 401, "token_revoked")
		wantRefused(t, p.refreshWith(p.refresh), "device_signed_out", "keep")
		a.auth.FlushAudit(context.Background())
		if n := a.countRows(t, `SELECT COUNT(*) FROM audit_log WHERE kind = 'device_signed_out'`); n != 1 {
			t.Errorf("%d rows of the log", n)
		}
	})
}

// Whoever begins sign-ins and finishes none keeps nobody else from signing in.
func TestSignInsThatNobodyFinishes(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("edith", pw, "member")
		a.addUser("oscar", pw, "member")
		begin := func(ip string) *client {
			c := a.newClient(ip)
			c.headers[signinHeader] = c.do("POST", "/api/app/signin", phoneApp()).want(t, 200, "").body["secret"].(string)
			return c
		}
		edith, oscar := begin("192.0.2.1"), begin("192.0.2.2")
		edith.do("POST", "/api/login", good("edith")).want(t, 200, "")
		// One address has so many; the oldest of its own that has no session yet makes room.
		first := begin("192.0.2.1")
		for i := range 119 {
			if i%30 == 0 {
				a.clock.Advance(time.Minute)
			}
			begin("192.0.2.1")
		}
		first.do("POST", "/api/login", good("edith")).want(t, 409, "signin_expired")
		// Many addresses fill the server: it is they who lose theirs.
		for n := range 340 {
			for range 30 {
				begin(fmt.Sprintf("203.0.%d.%d", n/250, n%250+1))
			}
		}
		oscar.do("POST", "/api/login", good("oscar")).want(t, 200, "")
		oscar.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		edith.do("POST", "/api/app/signin/finish", obj{}).want(t, 200, "")
		late := begin("192.0.2.3")
		late.do("POST", "/api/login", good("oscar")).want(t, 200, "")
	})
}

// An organization that asks for its single sign-on closes its spaces to an app that did
// not prove it, and nothing else.
func TestAnAppAndAnOrganizationsRules(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	o := providersOpts()
	o.oauth = true
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		home := f.signIn(t, "duo").personalSpace()
		p := a.signInApp(t, "duo")
		p.keep(f.spaceB).want(t, 200, "")
		f.ssoOnly(t, f.admB, f.tenB, true)
		if h := p.headOf(f.spaceB, 0); h["state"] != "disabled" {
			t.Fatalf("%v", h)
		}
		lists := func(want ...string) {
			t.Helper()
			a.clock.Advance(time.Minute)
			p.renew(t)
			got := []string{}
			for _, c := range p.ask("GET", "/api/app/copies", nil).want(t, 200, "").body["copies"].([]any) {
				got = append(got, c.(obj)["id"].(string))
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("listed %v, want %v", got, want)
			}
		}
		// An organization that is closed to the app lists nothing, a space that is disabled neither.
		lists(home, f.spaceC)
		a.exec(t, `UPDATE spaces SET disabled = 1 WHERE id = ?`, f.spaceB)
		lists(home, f.spaceC)
		a.exec(t, `UPDATE spaces SET disabled = 0 WHERE id = ?`, f.spaceB)
		p.send("GET", "/api/app/spaces/"+f.spaceB+"/changes", "", nil).want(t, 403, "tenant_sso_required")
		p.keep(f.spaceB).want(t, 403, "tenant_sso_required")
		p.ask("POST", "/api/app/spaces/"+f.spaceB+"/files", obj{"paths": []string{"2026/12/a.png"}}).want(t, 403, "tenant_sso_required")
		p.keep(f.spaceC).want(t, 200, "")
		if h := p.headOf(f.spaceC, 0); h["state"] != "ok" {
			t.Fatalf("%v", h)
		}
		// Terms that changed close it until they are agreed to.
		f.admC.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/legal.version", obj{"value": "c1"}).want(t, 200, "")
		lists(home)
		if h := p.headOf(f.spaceC, 0); h["state"] != "disabled" || h["tip"] != nil {
			t.Fatalf("%v", h)
		}
		for _, r := range []devAnswer{p.keep(f.spaceC), p.ask("GET", "/api/app/copies/"+f.spaceC, nil), p.send("GET", "/api/app/spaces/"+f.spaceC+"/changes", "", nil)} {
			if r.want(t, 403, "terms_required"); r.body["layer"] != f.tenC || r.body["version"] != "c1" {
				t.Fatalf("%s", r.raw)
			}
		}
		p.keep(home).want(t, 200, "")
		for _, c := range []*client{f.admC, f.signIn(t, "duo")} {
			agree(c, f.tenC, "c1").want(t, 200, "")
		}
		lists(home, f.spaceC)
		if h := p.headOf(f.spaceC, 0); h["state"] != "ok" {
			t.Fatalf("%v", h)
		}
		// An organization that lets no app in, or none of the platform.
		for key, v := range map[string][2]any{"apps.access": {"refuse", "allow"}, "apps.platforms": {[]string{"desktop"}, []string{"*"}}} {
			path := "/api/admin/tenants/" + f.tenC + "/settings/" + key
			f.admC.do("PUT", path, obj{"value": v[0]}).want(t, 200, "")
			lists(home)
			f.admC.do("PUT", path, obj{"value": v[1]}).want(t, 200, "")
			lists(home, f.spaceC)
		}
		// Out of one organization's idle time, and in the other's.
		f.admC.do("PUT", "/api/admin/tenants/"+f.tenC+"/settings/apps.idleDays", obj{"value": 2}).want(t, 200, "")
		a.clock.Advance(3 * 24 * time.Hour)
		p.renew(t)
		p.keep(f.spaceC).want(t, 403, "session_expired_for_tenant")
		lists(home)
		p.keep(home).want(t, 200, "")
	})
}

func TestAPersonHasSoManyDevices(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		a.setup("root", pw)
		a.addUser("edith", pw, "member")
		for range store.MaxNewAppDevices {
			a.signInApp(t, "edith")
		}
		c := a.beginApp(t, phoneApp())
		c.do("POST", "/api/login", good("edith")).want(t, 200, "")
		c.do("POST", "/api/app/signin/finish", obj{}).want(t, 409, "device_limit")
		a.clock.Advance(25 * time.Hour)
		a.signInApp(t, "edith")
	})
}
