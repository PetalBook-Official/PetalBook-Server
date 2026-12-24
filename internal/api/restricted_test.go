package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A disabled account signs in to its account data (Core's docs/api.md, "A disabled account's data"): a
// restricted session that reaches the account data and signing out, and nothing else.

const disabledDataKey = settings.AccountsDisabledData

// disabledFx is a site administrator and a member whose account is disabled.
type disabledFx struct {
	a    *acc
	root *client
	id   string
}

func newDisabledFx(t *testing.T, a *acc) *disabledFx {
	t.Helper()
	f := &disabledFx{a: a, root: a.setup("root", pw)}
	a.addUser("dora", pw, "member")
	f.id = mustUserID(t, a, "dora")
	f.root.do("PATCH", "/api/users/"+f.id, map[string]any{"disabled": true}).want(t, 200, "")
	return f
}

func (f *disabledFx) signIn(t *testing.T) *client {
	t.Helper()
	c := f.a.newClient("")
	r := c.do("POST", "/api/login", good("dora")).want(t, 200, "")
	if r.body["restricted"] != true || r.body["hold"] != nil {
		t.Fatalf("not a restricted sign-in: %s", r.raw)
	}
	return c
}

func TestADisabledAccountSignsInToItsAccountDataOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)

		s := c.do("GET", "/api/session", nil).want(t, 200, "")
		if s.body["restricted"] != true || s.user()["username"] != "dora" {
			t.Fatal(s.raw)
		}
		// Its account data: asked, made, listed, downloaded, deleted.
		id := jobIDOf(c.do("POST", "/api/account/export", nil).want(t, 202, ""))
		if done := waitMine(t, c, id); done["state"] != "ready" || done["kind"] != "account" {
			t.Fatalf("%v", done)
		}
		list := c.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)
		if len(list) != 1 {
			t.Fatalf("%v", list)
		}
		c.do("GET", "/api/exports/"+id+"/download", nil).want(t, 200, "")
		c.do("DELETE", "/api/exports/"+id, nil).want(t, 204, "")

		// Nothing else: one refusal, with its code.
		for _, rq := range [][3]string{
			{"GET", "/api/account", ""},
			{"PATCH", "/api/account", `{"name":"x"}`},
			{"POST", "/api/account/password", `{}`},
			{"GET", "/api/spaces", ""},
			{"POST", "/api/spaces", `{"name":"x"}`},
			{"POST", "/api/account/tokens", `{"name":"t","access":"read"}`},
			{"PUT", "/api/session/tenant", `{}`},
			{"POST", "/api/session/reverify/password", `{"password":"` + pw + `"}`},
			{"GET", "/api/account/passkeys", ""},
		} {
			var body any
			if rq[2] != "" {
				body = rq[2]
			}
			r := c.do(rq[0], rq[1], body)
			if r.code != 403 || r.body["error"] != "account_disabled" {
				t.Errorf("%s %s: %d %s", rq[0], rq[1], r.code, r.raw)
			}
		}

		// The sign-in is in the audit, as a restricted one of a disabled account.
		rows := f.root.audit(t, "login")
		found := false
		for _, row := range rows {
			if d, _ := row["detail"].(map[string]any); d != nil && d["restricted"] == true && d["disabled"] == true && row["user"] == f.id {
				found = true
			}
		}
		if !found {
			t.Fatalf("no restricted sign-in row: %v", rows)
		}

		// Signing out ends it.
		c.do("POST", "/api/logout", nil).want(t, 204, "")
		c.do("GET", "/api/exports", nil).want(t, 401, "unauthenticated")
	})
}

func TestARestrictedSessionLastsAnHourAndIsNotRenewed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)
		if ck := c.cookies[a.auth.SessionCookieName()]; ck == nil || ck.MaxAge != int(auth.RestrictedLifetime/time.Second) {
			t.Fatalf("cookie %+v", ck)
		}
		a.clock.Advance(50 * time.Minute)
		c.do("GET", "/api/exports", nil).want(t, 200, "") // in use, and still not renewed
		// It cannot verify again, so the ten minutes of a sign-in's freshness are its hour.
		c.do("POST", "/api/account/export", nil).want(t, 202, "")
		a.clock.Advance(11 * time.Minute)
		c.do("GET", "/api/exports", nil).want(t, 401, "unauthenticated")
	})
}

func TestTheSettingOffRefusesAsBeforeAndEndsRestrictedSessions(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		if v := f.root.siteValue(disabledDataKey); v != true {
			t.Fatalf("default %v", v)
		}
		c := f.signIn(t)
		f.root.putSetting(disabledDataKey, false).want(t, 200, "")
		c.do("GET", "/api/exports", nil).want(t, 401, "unauthenticated") // ended at its next request
		// As today: the answer of a wrong password, to the byte.
		wrong := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "dora", "password": "not the password"})
		off := a.newClient("").do("POST", "/api/login", good("dora"))
		unknown := a.newClient("").do("POST", "/api/login", good("nobody"))
		if off.code != 401 || off.raw != wrong.raw || off.raw != unknown.raw {
			t.Fatalf("%d %s / %s / %s", off.code, off.raw, wrong.raw, unknown.raw)
		}
		f.root.putSetting(disabledDataKey, true).want(t, 200, "")
		f.signIn(t)
	})
}

func TestNothingIsToldBeforeTheWholeProof(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		wrong := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "dora", "password": "not the password"})
		unknown := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "nobody", "password": "not the password"})
		if wrong.code != 401 || wrong.raw != unknown.raw {
			t.Fatalf("%d %s / %s", wrong.code, wrong.raw, unknown.raw)
		}
		// A temporary password (a new one must be chosen) is no whole proof: refused as a wrong password.
		f.root.reverify(t)
		f.root.do("POST", "/api/users/"+f.id+"/password", map[string]any{"password": "a temporary password"}).want(t, 204, "")
		r := a.newClient("").do("POST", "/api/login", map[string]any{"identifier": "dora", "password": "a temporary password"})
		if r.code != 401 || r.raw != unknown.raw {
			t.Fatalf("%d %s", r.code, r.raw)
		}
	})
}

func TestEnablingAnAccountDoesNotUpgradeItsRestrictedSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)
		f.root.do("PATCH", "/api/users/"+f.id, map[string]any{"disabled": false}).want(t, 200, "")
		c.do("GET", "/api/account", nil).want(t, 403, "account_disabled")
		c.do("GET", "/api/exports", nil).want(t, 200, "")
		// Disabling it again (the sessions of a disabled account end, as they always did) and enabling: a
		// sign-in after that is an ordinary one.
		f.root.do("PATCH", "/api/users/"+f.id, map[string]any{"disabled": true}).want(t, 200, "")
		c.do("GET", "/api/exports", nil).want(t, 401, "unauthenticated")
		f.root.do("PATCH", "/api/users/"+f.id, map[string]any{"disabled": false}).want(t, 200, "")
		d := a.newClient("")
		if r := d.do("POST", "/api/login", good("dora")).want(t, 200, ""); r.body["restricted"] != nil {
			t.Fatal(r.raw)
		}
		d.do("GET", "/api/account", nil).want(t, 200, "")
	})
}

// A restricted session reaches the allow-list and no other route: every route is tried, so one added later
// is refused until it is put on the list.
func TestEveryRouteOutsideTheAllowListRefusesARestrictedSession(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)
		tried, allowed := 0, 0
		for _, rt := range api.Routes() {
			if !rt.Session {
				continue // a public route that never looks at the session: it is the same for everyone
			}
			segs := []string{}
			values := map[string]string{}
			for _, s := range strings.Split(rt.Pattern, "/") {
				if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
					name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}"), "...")
					values[name] = "x1"
					s = "x1"
				}
				segs = append(segs, s)
			}
			req := httptest.NewRequest(rt.Method, strings.Join(segs, "/"), nil)
			req.Host = "notes.example.test"
			req.RemoteAddr = c.ip + ":4321"
			for k, v := range values {
				req.SetPathValue(k, v)
			}
			for _, ck := range c.cookies {
				req.AddCookie(ck)
			}
			rec := httptest.NewRecorder()
			api.AccessDecision(a.h, rt.Method, rt.Pattern, rec, req)
			var body struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			got := fmt.Sprintf("%d %s", rec.Code, body.Error)
			tried++
			if guestRoutes[rt.Method+" "+rt.Pattern] {
				if rec.Code != 299 { // the session is nobody's there: TestASessionThatIsNotFullIsAGuest
					t.Errorf("%s %s: %s", rt.Method, rt.Pattern, got)
				}
				continue
			}
			if rt.RestrictedOK {
				allowed++
				if body.Error == "account_disabled" {
					t.Errorf("%s %s is on the list and refused: %s", rt.Method, rt.Pattern, got)
				}
				continue
			}
			if got != "403 account_disabled" {
				t.Errorf("%s %s: %s", rt.Method, rt.Pattern, got)
			}
		}
		if tried < 200 || allowed != 7 {
			t.Fatalf("%d routes tried, %d allowed", tried, allowed)
		}
	})
}

func TestADisabledAccountSignsInWithAPasskeyToo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		key := newVKey(id)
		tang.register(t, key, "key").want(t, 201, "")
		root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": true}).want(t, 200, "")

		before, err := store.ListPasskeys(t.Context(), a.st.Q(), id)
		if err != nil || len(before) != 1 {
			t.Fatal(err, before)
		}
		key.cred.Counter++
		c := a.newClient("")
		r := c.signInWithPasskey(t, key, "tang", "").want(t, 200, "")
		if r.body["restricted"] != true {
			t.Fatal(r.raw)
		}
		// It changes nothing: the passkey's last use stays.
		if after, err := store.ListPasskeys(t.Context(), a.st.Q(), id); err != nil || !after[0].LastUsed.Equal(before[0].LastUsed) {
			t.Fatalf("%v %v", err, after)
		}
		c.do("GET", "/api/exports", nil).want(t, 200, "")
		c.do("GET", "/api/account", nil).want(t, 403, "account_disabled")
		c.do("GET", "/api/account/passkeys", nil).want(t, 403, "account_disabled")
		found := false
		for _, row := range root.audit(t, "login") {
			if d, _ := row["detail"].(map[string]any); d != nil && d["method"] == "passkey" && d["restricted"] == true && d["disabled"] == true {
				found = true
			}
		}
		if !found {
			t.Fatal("no restricted passkey sign-in row")
		}

		// The setting off: as before, a failed passkey.
		root.putSetting(disabledDataKey, false).want(t, 200, "")
		key.cred.Counter++
		a.newClient("").signInWithPasskey(t, key, "tang", "").want(t, 401, "passkey_failed")
	})
}

// The proof is the account's own: a password is not enough where a passkey is required, and a person who would
// have to register one first gets no restricted session (it could not register anything).
func TestARestrictedSignInAsksWhatAnyPasswordSignInAsks(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tang := a.addUser("tang", pw, "member")
		id := mustUserID(t, a, "tang")
		root.putSetting("signin.passkeyRoles", []string{"member"}).want(t, 200, "")
		unknown := a.newClient("").do("POST", "/api/login", good("nobody"))
		root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": true}).want(t, 200, "")
		// Nothing to present yet: the sign-in would be held for a passkey, so it is refused as a wrong password.
		if r := a.newClient("").do("POST", "/api/login", good("tang")); r.code != 401 || r.raw != unknown.raw {
			t.Fatalf("%d %s", r.code, r.raw)
		}
		// With a passkey registered, the password alone is refused as for anyone, and the passkey is the way in.
		root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": false}).want(t, 200, "")
		tang = a.newClient("")
		tang.do("POST", "/api/login", good("tang")).want(t, 200, "")
		key := newVKey(id)
		tang.register(t, key, "key").want(t, 201, "")
		root.do("PATCH", "/api/users/"+id, map[string]any{"disabled": true}).want(t, 200, "")
		a.newClient("").do("POST", "/api/login", good("tang")).want(t, 403, "passkey_required")
		key.cred.Counter++
		a.newClient("").signInWithPasskey(t, key, "tang", "").want(t, 200, "")
	})
}

func TestARestrictedSessionSeesOnlyItsAccountDataExports(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)
		spaceExport := a.insertExport(t, "0000000000", f.id, "sp1", "done", 10)
		acct := jobIDOf(c.do("POST", "/api/account/export", nil).want(t, 202, ""))
		waitMine(t, c, acct)
		items := c.do("GET", "/api/exports", nil).want(t, 200, "").body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != acct {
			t.Fatalf("%v", items)
		}
		c.do("GET", "/api/exports/"+spaceExport, nil).want(t, 404, "not_found")
		c.do("GET", "/api/exports/"+spaceExport+"/download", nil).want(t, 404, "not_found")
		c.do("DELETE", "/api/exports/"+spaceExport, nil).want(t, 404, "not_found")
		// The 24 hours between two of them stay as they are.
		c.do("POST", "/api/account/export", nil).want(t, 429, "")
	})
}

// The organisations section follows the gates as it does for any session: a restricted session proves no
// organisation's single sign-on, so the one that asks for it is the stub of the account data, the open one is whole.
func TestARestrictedSessionsAccountDataLeavesOutAnOrganisationThatAsksForItsSignOn(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		f.root.do("PATCH", "/api/users/"+f.duoID, map[string]any{"disabled": true}).want(t, 200, "")
		c := a.newClient("")
		if r := c.do("POST", "/api/login", good("duo")).want(t, 200, ""); r.body["restricted"] != true {
			t.Fatal(r.raw)
		}
		files := f.accountZip(t, c)
		stub := orgBySlug(t, files, "acme")
		if stub == nil || len(stub) != 3 || stub["included"] != false || stub["reason"] != "sign_in_required" {
			t.Fatalf("the stub of the organisation: %v\n%s", stub, files["memberships.json"])
		}
		if open := orgBySlug(t, files, "beta"); open == nil || open["included"] == false {
			t.Fatalf("the open organisation: %v", open)
		}
	})
}

// What the restricted session proves is what the sign-in proved, never more: signing in through a provider
// that an organisation does not take leaves that organisation as the stub of the account data, exactly as a
// normal sign-in through the same provider does (a password would have been taken by it).
func TestARestrictedSignInProvesWhatTheRealSignInProved(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	for _, via := range []string{"acme-sso", "soc"} {
		eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
			f := newProofFx(t, a, idp)
			f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social"})).want(t, 201, "")
			f.identity(t, f.own, "duo", "sub-alice")
			f.identity(t, "soc", "duo", "sub-alice")
			// beta has its own single sign-on and is not SSO-only: a password enters it, acme's provider does not.
			gate := func(c *client) any {
				t.Helper()
				if loc := idp.signIn2(t, c, via, "alice", nil); loc != "/" {
					t.Fatalf("%s: %s", via, loc)
				}
				o := orgBySlug(t, f.accountZip(t, c), "beta")
				if o == nil {
					t.Fatal("no beta")
				}
				for _, it := range c.do("GET", "/api/exports", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["items"].([]any) {
					c.do("DELETE", "/api/exports/"+it.(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
				}
				return o["included"]
			}
			normal := gate(a.newClient(""))
			if via == "acme-sso" && normal != false {
				t.Fatalf("a normal %s sign-in does not prove beta: included %v", via, normal)
			}
			f.root.do("PATCH", "/api/users/"+f.duoID, map[string]any{"disabled": true}).want(t, 200, "")
			a.clock.Advance(25 * time.Hour) // the account data is asked once in 24 hours
			c := a.newClient("")
			if got := gate(c); got != normal {
				t.Fatalf("restricted %s sign-in: beta included %v, a normal one %v", via, got, normal)
			}
			if c.do("GET", "/api/session", nil).want(t, 200, "").body["restricted"] != true {
				t.Fatal("not restricted")
			}
		})
	}
}

// A restricted session is not counted as a person's use of the site, and a settings read that fails
// is the setting off.
func TestARestrictedSessionIsNotCountedAsActive(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		active := func() int64 {
			n, err := store.UsageDailyValue(context.Background(), a.st.Q(), store.DefaultTenantID, store.UsageDay(a.clock.Now()), store.UsageKeyActivePeople)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := active()
		c := f.signIn(t)
		for i := 0; i < 3; i++ {
			c.do("GET", "/api/session", nil).want(t, 200, "")
		}
		var last any
		if err := a.st.Q().QueryRow(context.Background(), `SELECT last_active FROM users WHERE id = ?`, f.id).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if last != nil && last != "" && last != int64(0) {
			t.Fatalf("a restricted session counted the person as active: %v", last)
		}
		if n := active(); n != before {
			t.Fatalf("active in the home: %d, was %d", n, before)
		}
	})
}

// A restricted session is refused by the OAuth authorization and carried to no host.
func TestARestrictedSessionIsRefusedByOAuthAuthorize(t *testing.T) {
	t.Parallel()
	eachAccounts(t, oa(), func(t *testing.T, a *acc) {
		f := newDisabledFx(t, a)
		c := f.signIn(t)
		_, ch := pkcePair("r")
		cid := registerClient(t, a, "tool")
		r := c.do("GET", "/oauth/authorize?"+params(cid, ch).query(), nil)
		if r.code == 302 && strings.Contains(r.resp.Header.Get("Location"), "/oauth/consent") {
			t.Fatalf("a restricted session reached the consent: %s", r.resp.Header.Get("Location"))
		}
		if r.code != 403 {
			t.Fatalf("%d %s", r.code, r.raw)
		}
	})
}

func TestARestrictedSessionIsNotTakenForTheSessionOfAHost(t *testing.T) {
	t.Parallel()
	eachAccounts(t, hostsOpts(), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		path := handoff(t, a.signedInOn(t, "", "dual"), acmeHost)
		f.root.do("PATCH", "/api/users/"+mustUserID(t, a, "mem-b"), map[string]any{"disabled": true}).want(t, 200, "")
		acme := a.on(acmeHost)
		if r := acme.do("POST", "/api/login", map[string]any{"identifier": "mem-b", "password": pw}).want(t, 200, ""); r.body["restricted"] != true {
			t.Fatal(r.raw)
		}
		r := acme.do("GET", path, nil)
		if strings.Contains(r.raw, "mem-b") || strings.Contains(r.raw, "Member B") {
			t.Fatalf("the confirmation names the restricted session's account as the one signed in here:\n%s", r.raw)
		}
	})
}

// The sessions that started through a provider end with it, a restricted one among them.
func TestARestrictedSessionEndsWithTheProviderItSignedInThrough(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.root.do("POST", "/api/admin/providers", idp.providerBody("soc", map[string]any{"enabled": true, "class": "social"})).want(t, 201, "")
		f.identity(t, "soc", "duo", "sub-alice")
		f.root.do("PATCH", "/api/users/"+f.duoID, map[string]any{"disabled": true}).want(t, 200, "")
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "soc", "alice", nil); loc != "/" {
			t.Fatal(loc)
		}
		c.do("GET", "/api/session", nil).want(t, 200, "")
		if c.do("GET", "/api/session", nil).want(t, 200, "").body["restricted"] != true {
			t.Fatal("not restricted")
		}
		f.root.do("DELETE", "/api/admin/providers/soc?force=1", nil).want(t, 204, "")
		if s := c.do("GET", "/api/session", nil).want(t, 200, ""); s.body["user"] != nil {
			t.Fatalf("the restricted session outlived its provider: %s", s.raw)
		}
	})
}
