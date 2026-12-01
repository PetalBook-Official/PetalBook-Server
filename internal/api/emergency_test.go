package api_test

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"

	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/store"
)

// Emergency accounts (3.7 PR 9): one or two administrators of an organisation
// who get in with a password and a passkey while its single sign-on is required
// and fails.
//
// The fixture is proofFx's organisations, B (acme) with its own single sign-on, and
// B's administrators: adm-b and adm-b2, each with a password and a passkey of their own, and adm-b3 with a
// password only. Nothing makes an emergency account for the test: it does it as an administrator would.
type emFx struct {
	*proofFx
	keys         map[string]*vkey
	ids          map[string]string
	admB2, admB3 *client
}

func newEmFx(t *testing.T, a *acc) *emFx {
	t.Helper()
	a.noAutoEmergency = true
	f := &emFx{proofFx: newProofFx(t, a, proofIDP(t)), keys: map[string]*vkey{}, ids: map[string]string{}}
	mk := func(name string, key bool) *client {
		c := f.admB
		if name != "adm-b" {
			inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "admin"}).want(t, 201, "")
			c = a.newClient("")
			c.do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": name, "name": name, "password": pw}).want(t, 201, "")
		}
		f.ids[name] = mustUserID(t, a, name)
		if key {
			f.keys[name] = newVKey(f.ids[name])
			c.register(t, f.keys[name], "key").want(t, 201, "")
		}
		return c
	}
	f.admB = mk("adm-b", true)
	f.admB2 = mk("adm-b2", true)
	f.admB3 = mk("adm-b3", false)
	return f
}

// emergency designates (or releases) the person as the administrator c, with the confirmation.
func (f *emFx) emergency(t *testing.T, c *client, user string, on bool) result {
	t.Helper()
	path := "/api/admin/tenants/" + f.tenB + "/members/" + f.ids[user] + "/emergency"
	r := c.do("PUT", path, map[string]any{"emergency": on}).want(t, 409, "confirm_required")
	if r.body["plan"] == nil {
		t.Fatalf("no plan: %s", r.raw)
	}
	cr := c.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{f.ids[user]}, "emergency": on}).want(t, 200, "")
	return c.do("PUT", path, map[string]any{"emergency": on, "confirm": cr.body["confirm"]})
}

// enter runs the emergency entry in the session c with the key, returning the answer of the finish.
func (f *emFx) enter(t *testing.T, c *client, key *vkey, tenant string) result {
	t.Helper()
	r := c.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": tenant}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
	opts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, r))
	if err != nil {
		t.Fatal(err)
	}
	key.cred.Counter++
	body := virtualwebauthn.CreateAssertionResponse(key.rp, key.auth, key.cred, *opts)
	return c.do("POST", "/api/session/emergency/finish?ceremony="+url.QueryEscape(r.body["ceremony"].(string)), body, tenantHeader, store.DefaultTenantID)
}

func (f *emFx) member(t *testing.T, user string) map[string]any {
	t.Helper()
	r := f.root.do("GET", "/api/admin/tenants/"+f.tenB+"/members?limit=100", nil).want(t, 200, "")
	for _, m := range r.body["members"].([]any) {
		if m.(map[string]any)["userId"] == f.ids[user] {
			return m.(map[string]any)
		}
	}
	t.Fatalf("%s is not in the list: %s", user, r.raw)
	return nil
}

// Who may designate: an administrator who holds tenant.settings.write in the organisation and a
// confirmation (bound to the person and the direction); the person must be an active administrator with a
// password and a passkey, and the organisation has two at most.
func TestDesignatingAnEmergencyAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		path := func(u string) string { return "/api/admin/tenants/" + f.tenB + "/members/" + f.ids[u] + "/emergency" }
		// A member and another organisation's administrator are not allowed; the second is told there is no such organisation.
		mem := f.member2(t, "mem")
		mem.do("PUT", path("adm-b"), map[string]any{"emergency": true}).want(t, 403, "forbidden")
		f.admC.do("PUT", path("adm-b"), map[string]any{"emergency": true}).want(t, 404, "not_found")
		// A confirmation is needed, and is the plan's.
		f.admB.do("PUT", path("adm-b"), map[string]any{"emergency": true, "confirm": "c_nope"}).want(t, 404, "not_found")
		cr := f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{f.ids["adm-b2"]}, "emergency": true}).want(t, 200, "")
		tok := cr.body["confirm"]
		f.admB.do("PUT", path("adm-b"), map[string]any{"emergency": true, "confirm": tok}).want(t, 404, "not_found")
		f.admB.do("PUT", path("adm-b2"), map[string]any{"emergency": false, "confirm": tok}).want(t, 404, "not_found") // the other direction
		f.admB.do("PUT", path("adm-b2"), map[string]any{"emergency": true, "confirm": tok}).want(t, 200, "")
		f.admB.do("PUT", path("adm-b2"), map[string]any{"emergency": true, "confirm": tok}).want(t, 404, "not_found") // used once
		if m := f.member(t, "adm-b2"); m["emergency"] != true || m["ready"] != true {
			t.Fatalf("%v", m)
		}
		// Without a passkey: not ready. An account that is not an active administrator: no.
		f.emergency(t, f.admB, "adm-b3", true).want(t, 409, "emergency_not_ready")
		mid := f.ids["mem"]
		cm := f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{mid}, "emergency": true}).want(t, 200, "")
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/members/"+mid+"/emergency", map[string]any{"emergency": true, "confirm": cm.body["confirm"]}).want(t, 409, "emergency_not_ready")
		// Another account's passkey is theirs: adm-b3 gets one; a third is the limit.
		k3 := newVKey(f.ids["adm-b3"])
		f.admB3.register(t, k3, "key").want(t, 201, "")
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b3", true).want(t, 409, "emergency_limit")
		if m := f.member(t, "adm-b"); m["emergency"] != true {
			t.Fatalf("%v", m)
		}
		// Released: allowed while ssoOnly is off, and audited.
		f.emergency(t, f.admB, "adm-b2", false).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b3", true).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		rows := f.root.do("GET", "/api/admin/audit?kind=emergency_set", nil, scopeHeader, "tenant:"+f.tenB).want(t, 200, "")
		if n := strings.Count(rows.raw, `"kind":"emergency_set"`); n != 3 {
			t.Fatalf("%d emergency_set rows: %s", n, rows.raw)
		}
		if !strings.Contains(f.root.do("GET", "/api/admin/audit?kind=emergency_cleared", nil, scopeHeader, "tenant:"+f.tenB).want(t, 200, "").raw, `"kind":"emergency_cleared"`) {
			t.Fatal("no emergency_cleared row")
		}
		// Demoting or suspending an emergency account releases it.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.ids["adm-b3"], map[string]any{"state": "suspended"}).want(t, 200, "")
		if m := f.member(t, "adm-b3"); m["emergency"] != false {
			t.Fatalf("a suspended emergency account: %v", m)
		}
	})
}

// member2 makes a member of B (not an administrator) and records their id.
func (f *emFx) member2(t *testing.T, name string) *client {
	t.Helper()
	c := f.proofFx.member(t, f.admB, name)
	f.ids[name] = mustUserID(t, f.a, name)
	return c
}

// ssoOnly needs an emergency account; while it is on, the last one stays, by every way that would take it out
// of use; and two administrators who release the last two at once leave one.
func TestTheLastEmergencyAccountStaysWhileSSOOnlyIsOn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		on := map[string]any{"value": true}
		put := "/api/admin/tenants/" + f.tenB + "/settings/signin.ssoOnly"
		f.admB.do("PUT", put, on).want(t, 409, "emergency_required")
		f.root.do("PUT", put, map[string]any{"siteRule": on}).want(t, 409, "emergency_required")
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", put, on).want(t, 200, "")
		// B's own administrators are asked for B's single sign-on now: the site's administrator acts.
		root := f.root
		member := func(u string) string { return "/api/admin/tenants/" + f.tenB + "/members/" + f.ids[u] }
		root.do("PATCH", member("adm-b2"), map[string]any{"role": "member"}).want(t, 200, "") // one of two may go
		if m := f.member(t, "adm-b2"); m["emergency"] != false || m["role"] != "member" {
			t.Fatalf("demoted: %v", m)
		}
		root.do("PATCH", member("adm-b"), map[string]any{"role": "member"}).want(t, 409, "last_emergency_account")
		root.do("PATCH", member("adm-b"), map[string]any{"state": "suspended"}).want(t, 409, "last_emergency_account")
		root.do("DELETE", member("adm-b"), nil).want(t, 409, "last_emergency_account")
		if r := root.do("GET", member("adm-b")+"/removal", nil).want(t, 200, ""); !strings.Contains(r.raw, "last_emergency_account") {
			t.Fatalf("the plan of the removal says nothing of it: %s", r.raw)
		}
		cr := root.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{f.ids["adm-b"]}, "emergency": false}).want(t, 200, "")
		if !strings.Contains(cr.raw, "last_emergency_account") {
			t.Fatalf("the plan of releasing it says nothing of it: %s", cr.raw)
		}
		f.emergency(t, root, "adm-b", false).want(t, 409, "last_emergency_account")
		// The administrator leaving is refused too.
		f.admB.do("DELETE", "/api/account/tenants/"+f.tenB, map[string]any{}).want(t, 409, "last_emergency_account")
		if m := f.member(t, "adm-b"); m["emergency"] != true || m["role"] != "admin" || m["state"] != "active" {
			t.Fatalf("it was changed: %v", m)
		}
		// With ssoOnly off the last one goes freely.
		root.do("PUT", put, map[string]any{"value": false}).want(t, 200, "")
		f.emergency(t, root, "adm-b", false).want(t, 200, "")
	})
}

// Two administrators who release the last two emergency accounts at once, with ssoOnly on, leave one.
func TestAConcurrentReleaseOfBothEmergencyAccountsLeavesOneInTheAPI(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		// The two confirmations are made first, then both writes are sent together.
		toks := map[string]any{}
		for _, u := range []string{"adm-b", "adm-b2"} {
			toks[u] = f.root.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{f.ids[u]}, "emergency": false}).want(t, 200, "").body["confirm"]
		}
		var wg sync.WaitGroup
		codes := make(chan int, 2)
		for _, u := range []string{"adm-b", "adm-b2"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/members/"+f.ids[u]+"/emergency", map[string]any{"emergency": false, "confirm": toks[u]})
				codes <- r.code
			}()
		}
		wg.Wait()
		close(codes)
		ok, refused := 0, 0
		for c := range codes {
			switch c {
			case 200:
				ok++
			case 409:
				refused++
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("released %d, refused %d", ok, refused)
		}
		if n, _ := store.EmergencyCount(context.Background(), a.st.Q(), f.tenB); n != 1 {
			t.Fatalf("%d left", n)
		}
	})
}

// The entry: only the emergency account, signed in with its password, by its own request; an ordinary passkey
// verification, a non-emergency administrator's password and passkey, and a passkey added without presenting
// one give nothing. The proof lasts an hour and does not slide, reaches administration only, writes the audit
// row and tells the other administrators.
func TestEmergencyEntry(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), f.ids["adm-b2"], "adm-b2@acme.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.ids["adm-b2"])
		members := "/api/admin/tenants/" + f.tenB + "/members"
		// Not while the organisation does not ask for its single sign-on.
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.signIn(t, "adm-b").do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 409, "emergency_not_needed")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")

		// The administrator who is not an emergency account: password and passkey are no way in.
		other := f.signIn(t, "adm-b2")
		other.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		other.present(t, f.keys["adm-b2"], f.tenB).want(t, 204, "")
		other.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		other.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 403, "not_emergency_account")

		// The emergency account: the same, until it asks for emergency entry.
		adm := f.signIn(t, "adm-b")
		if _, v := verifyOf(t, adm, f.tenB); v == nil || v["emergency"] != true || v["code"] != "tenant_sso_required" {
			t.Fatalf("it is offered: %v", v)
		}
		adm.present(t, f.keys["adm-b"], f.tenB).want(t, 204, "")
		adm.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		// A person who signed in with the passkey alone has not used the password.
		pk := a.newClient("")
		pk.signInWithPasskey(t, f.keys["adm-b"], "adm-b", "").want(t, 200, "")
		pk.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 403, "emergency_password_required")
		// A passkey added without presenting one does not present for emergency entry.
		fresh := f.signIn(t, "adm-b")
		second := newVKey(f.ids["adm-b"])
		fresh.register(t, second, "second").want(t, 201, "")
		if r := f.enter(t, fresh, second, f.tenB); r.code != 401 && r.code != 409 {
			t.Fatalf("a passkey added without presenting one: %d %s", r.code, r.raw)
		}
		fresh.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		// Another session's ceremony, and an ordinary verification's, are not emergency entry.
		ordinary := f.signIn(t, "adm-b")
		ob := ordinary.do("POST", "/api/session/verify/passkey/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		oopts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, ob))
		if err != nil {
			t.Fatal(err)
		}
		f.keys["adm-b"].cred.Counter++
		ordinary.do("POST", "/api/session/emergency/finish?ceremony="+url.QueryEscape(ob.body["ceremony"].(string)),
			virtualwebauthn.CreateAssertionResponse(f.keys["adm-b"].rp, f.keys["adm-b"].auth, f.keys["adm-b"].cred, *oopts), tenantHeader, store.DefaultTenantID).want(t, 401, "passkey_failed")
		eb := ordinary.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		eopts, err := virtualwebauthn.ParseAssertionOptions(optionsJSON(t, eb))
		if err != nil {
			t.Fatal(err)
		}
		f.keys["adm-b"].cred.Counter++
		ordinary.do("POST", "/api/session/verify/passkey/finish?ceremony="+url.QueryEscape(eb.body["ceremony"].(string)),
			virtualwebauthn.CreateAssertionResponse(f.keys["adm-b"].rp, f.keys["adm-b"].auth, f.keys["adm-b"].cred, *eopts), tenantHeader, store.DefaultTenantID).want(t, 401, "passkey_failed")
		ordinary.do("GET", members, nil).want(t, 403, "tenant_sso_required")

		// The entry.
		em := f.signIn(t, "adm-b")
		start := a.clock.Now()
		f.enter(t, em, f.keys["adm-b"], f.tenB).want(t, 204, "")
		em.do("GET", members, nil).want(t, 200, "")
		em.do("GET", "/api/admin/tenants/"+f.tenB+"/settings", nil).want(t, 200, "")
		em.do("GET", "/api/admin/audit", nil, scopeHeader, "tenant:"+f.tenB).want(t, 200, "")
		e, v := verifyOf(t, em, f.tenB)
		if e == nil || v == nil || v["code"] != "emergency_scope" || v["until"] != start.Add(time.Hour).UTC().Format(time.RFC3339) {
			t.Fatalf("the session says: %v %v", e, v)
		}
		// Not a space, a page, a list, a token.
		em.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "emergency_scope")
		in(em, f.tenB).want(t, 403, "emergency_scope")
		em.do("POST", "/api/account/tokens", map[string]any{"name": "t", "access": "read", "tenant": f.tenB, "spaces": []string{f.spaceB}}).want(t, 403, "emergency_scope")
		em.do("GET", "/api/sync/heads?space="+f.spaceB, nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		// The audit row and the other administrators' notification and mail.
		a.auth.FlushAudit(context.Background())
		if r := f.root.do("GET", "/api/admin/audit?kind=emergency_signin", nil, scopeHeader, "tenant:"+f.tenB).want(t, 200, ""); strings.Count(r.raw, `"kind":"emergency_signin"`) != 1 || !strings.Contains(r.raw, "adm-b") {
			t.Fatalf("the audit: %s", r.raw)
		}
		var n int
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM notifications WHERE kind = 'emergency_signin' AND user_id = ? AND tenant_id = ?`, f.ids["adm-b2"], f.tenB).Scan(&n); err != nil || n != 1 {
			t.Fatalf("notifications of adm-b2: %d %v", n, err)
		}
		if err := a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM notifications WHERE kind = 'emergency_signin' AND user_id = ?`, f.ids["adm-b"]).Scan(&n); err != nil || n != 0 {
			t.Fatalf("the person who entered is told of it: %d %v", n, err)
		}
		if m := lastTo(t, srv, "adm-b2@acme.example"); !strings.Contains(m.Text, "adm-b") {
			t.Fatalf("the mail: %s", m.Text)
		}
		// It does not slide, and ends at the hour.
		a.clock.Advance(40 * time.Minute)
		em.do("GET", members, nil).want(t, 200, "")
		a.clock.Advance(19 * time.Minute)
		em.do("GET", members, nil).want(t, 200, "")
		a.clock.Advance(2 * time.Minute)
		em.do("GET", members, nil).want(t, 403, "tenant_sso_required")
		if _, v := verifyOf(t, em, f.tenB); v == nil || v["code"] != "tenant_sso_required" || v["emergency"] != true {
			t.Fatalf("after the hour: %v", v)
		}
		// It can be asked for again (a new entry, a new row).
		f.enter(t, em, f.keys["adm-b"], f.tenB).want(t, 204, "")
		em.do("GET", members, nil).want(t, 200, "")
	})
}

// A passkey presented by the ordinary verification for the organisation does not end an emergency proof, and the
// password's way is not offered once the account is not ready: a person who loses their passkey (the account is
// theirs) is not an emergency account that can be used, and the console says so.
func TestAnEmergencyAccountThatLosesItsPasskeyIsNotReady(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		pks := em.do("GET", "/api/account/passkeys", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["passkeys"].([]any)
		// The account is theirs: it is not refused to remove the passkey.
		em.do("DELETE", "/api/account/passkeys/"+pks[0].(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
		if m := f.member(t, "adm-b"); m["emergency"] != true || m["ready"] != false {
			t.Fatalf("%v", m)
		}
		em.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 409, "emergency_not_ready")
	})
}

// Attempts are rate limited per account.
func TestEmergencyEntryAttemptsAreRateLimited(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		limited := 0
		for i := range 14 {
			r := em.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID)
			switch r.code {
			case 200:
			case 429:
				limited++
			default:
				t.Fatalf("attempt %d: %d %s", i, r.code, r.raw)
			}
		}
		if limited == 0 {
			t.Fatal("never limited")
		}
	})
}

// An emergency proof reaches the routes emergencyRoutes lists, which are administration routes of the
// organisation, and every other route that needs the organisation's proof answers 403 emergency_scope: a route
// added later is refused until it is listed, with the reason.
func TestAnEmergencyProofReachesAdministrationOnly(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{oauth: true, httpc: anyTLSClient()}, func(t *testing.T, a *acc) {
		a.noAutoEmergency = true
		f := newTenFx(t, a)
		idp := proofIDP(t)
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/acme-sso/callback")
		(&ssoFx{domFx: &domFx{a: a}, idp: idp}).verify(t, f.admB, f.tenB, "acme.example")
		f.admB.do("POST", "/api/admin/tenants/"+f.tenB+"/providers", idp.providerBody("acme-sso", map[string]any{"enabled": true})).want(t, 201, "")
		admID := mustUserID(t, a, "adm-b")
		key := newVKey(admID)
		f.admB.register(t, key, "key").want(t, 201, "")
		em := &emFx{proofFx: &proofFx{ssoFx: &ssoFx{domFx: &domFx{a: a, root: f.root, admB: f.admB, tenB: f.tenB}}}, ids: map[string]string{"adm-b": admID}}
		em.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		c := a.newClient("")
		c.do("POST", "/api/login", good("adm-b")).want(t, 200, "")
		em.enter(t, c, key, f.tenB).want(t, 204, "")
		c.headers[tenantHeader] = f.tenB
		b := f.bIDs()
		listed, refused := 0, 0
		for _, rt := range api.Routes() {
			if rt.Public || rt.ProofFree {
				continue
			}
			entry := isolationRoutes[rt.Method+" "+rt.Pattern]
			entry.ids = nil
			path, body := f.build(rt, entry, true)
			if e := isolationRoutes[rt.Method+" "+rt.Pattern]; e.kind == isoEcho {
				path = rt.Pattern + e.queryOf(f, f.spaceB)
			}
			var extra []string
			if rt.Upload {
				extra = []string{"Content-Type", "application/octet-stream"}
			}
			key := rt.Method + " " + rt.Pattern
			if rt.Emergency && (rt.Space || rt.SiteAdmin || !rt.Admin) {
				t.Errorf("%s: an emergency proof reaches it, and it is not an administration route of the organisation", key)
			}
			if key == "POST /api/admin/confirm" {
				// The plans of the organisation's own actions only: the others read spaces, items and people.
				c.do("POST", path, map[string]any{"action": "delete_spaces", "spaces": []string{f.spaceB}}).want(t, 403, "emergency_scope")
				c.do("POST", path, map[string]any{"action": "purge", "items": []string{"x"}}).want(t, 403, "emergency_scope")
				c.do("POST", path, map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{admID}, "emergency": false}).want(t, 200, "")
				listed++
				continue
			}
			r := c.do(rt.Method, path, body, extra...)
			if rt.Emergency {
				if r.body["error"] == "emergency_scope" || r.body["error"] == "tenant_sso_required" {
					t.Errorf("%s: listed, and refused for the emergency proof: %s", key, r.raw)
				}
				listed++
				continue
			}
			if shape(r) != "403 emergency_scope" || r.body["tenant"] != f.tenB {
				t.Errorf("%s (%s): want 403 emergency_scope of B, got %d %s", key, path, r.code, r.raw)
				continue
			}
			for _, id := range b {
				if id != f.tenB && strings.Contains(r.raw, id) {
					t.Errorf("%s: the refusal names %q of B: %s", key, id, r.raw)
				}
			}
			refused++
		}
		if listed < 30 || refused < 200 {
			t.Fatalf("%d routes reached, %d refused", listed, refused)
		}
	})
}
