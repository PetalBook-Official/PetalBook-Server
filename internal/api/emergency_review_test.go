package api_test

import (
	"context"
	"strings"
	"testing"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// An emergency account signed in with its passkey alone is not offered emergency
// entry (the password is required), and the verification step says why: emergency
// access exists for them, after a sign-in with their password. A password sign-in
// is offered it; an administrator who is no emergency account is told nothing.
func TestAPasskeySignInOfAnEmergencyAccountIsToldToUseThePassword(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		pk := a.newClient("")
		pk.signInWithPasskey(t, f.keys["adm-b"], "adm-b", "").want(t, 200, "")
		if _, v := verifyOf(t, pk, f.tenB); v == nil || v["emergency"] != nil || v["emergencyPassword"] != true {
			t.Fatalf("a passkey sign-in: %v", v)
		}
		pk.do("POST", "/api/session/emergency/begin", map[string]any{"tenant": f.tenB}, tenantHeader, store.DefaultTenantID).want(t, 403, "emergency_password_required")
		if _, v := verifyOf(t, f.signIn(t, "adm-b"), f.tenB); v == nil || v["emergency"] != true || v["emergencyPassword"] != nil {
			t.Fatalf("a password sign-in: %v", v)
		}
		other := a.newClient("")
		other.signInWithPasskey(t, f.keys["adm-b2"], "adm-b2", "").want(t, 200, "")
		if _, v := verifyOf(t, other, f.tenB); v == nil || v["emergency"] != nil || v["emergencyPassword"] != nil {
			t.Fatalf("an administrator who is no emergency account: %v", v)
		}
	})
}

// An emergency proof reads nothing of spaces: the plan of removing a member who
// owns spaces (handed on or recycled) is refused to it, and so is the removal;
// the plan of one who only takes part in spaces names none of them, and that
// removal goes through. The ordinary administrator sees the plan in full.
func TestAnEmergencyProofIsShownNoSpaceInARemovalPlan(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b2")
		f.enter(t, em, f.keys["adm-b2"], f.tenB).want(t, 204, "")
		member := func(u string) string { return "/api/admin/tenants/" + f.tenB + "/members/" + mustUserID(t, a, u) }
		// adm-b owns Space B, which duo is in.
		if r := f.root.do("GET", member("adm-b")+"/removal", nil).want(t, 200, ""); !strings.Contains(r.raw, "Space B") {
			t.Fatalf("the plan of the site's administrator: %s", r.raw)
		}
		if r := em.do("GET", member("adm-b")+"/removal", nil).want(t, 403, "emergency_scope"); strings.Contains(r.raw, "Space B") || strings.Contains(r.raw, "duo") {
			t.Fatalf("the refusal tells of the space: %s", r.raw)
		}
		em.do("DELETE", member("adm-b"), map[string]any{"heir": mustUserID(t, a, "duo")}).want(t, 403, "emergency_scope")
		if _, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, mustUserID(t, a, "adm-b")); err != nil {
			t.Fatalf("adm-b was removed: %v", err)
		}
		// duo only takes part in Space B.
		r := em.do("GET", member("duo")+"/removal", nil).want(t, 200, "")
		if strings.Contains(r.raw, "Space B") || strings.Contains(r.raw, f.spaceB) {
			t.Fatalf("the plan names a space: %s", r.raw)
		}
		em.do("DELETE", member("duo"), map[string]any{}).want(t, 204, "")
	})
}

// A site administrator's change that turns ssoOnly on for organisations through a
// plan (its rules, or giving it to one) or billing's rules is not refused, but its
// answer names the organisations left with ssoOnly and no ready emergency account,
// with the count of them.
func TestARuleOfTheSiteThatTurnsSSOOnlyOnWarnsOfOrganisationsWithoutAnEmergencyAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		uncovered := func(r result) (int, string) {
			t.Helper()
			w, ok := r.body["ssoOnlyUncovered"].(map[string]any)
			if !ok {
				t.Fatalf("no ssoOnlyUncovered: %s", r.raw)
			}
			slugs := ""
			for _, x := range w["tenants"].([]any) {
				slugs += x.(map[string]any)["slug"].(string) + " "
			}
			return int(w["count"].(float64)), slugs
		}
		on := map[string]any{"signin.ssoOnly": map[string]any{"value": true}}
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "strict", "name": "Strict"}).want(t, 201, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")
		if n, s := uncovered(f.root.do("PATCH", "/api/admin/plans/strict", map[string]any{"rules": on}).want(t, 200, "")); n != 1 || s != "acme " {
			t.Fatalf("the plan's rule: %d %q", n, s)
		}
		// Given the plan again with a ready emergency account: none. (B's administrators are held to its single sign-on
		// now: the site's administrator designates.)
		f.emergency(t, f.root, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": nil}).want(t, 200, "")
		if n, _ := uncovered(f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")); n != 0 {
			t.Fatalf("covered: %d", n)
		}
		// The account loses its passkey (its own act): not ready, so it covers nothing.
		em := f.signIn(t, "adm-b")
		pks := em.do("GET", "/api/account/passkeys", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["passkeys"].([]any)
		em.do("DELETE", "/api/account/passkeys/"+pks[0].(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
		if n, s := uncovered(f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")); n != 1 || s != "acme " {
			t.Fatalf("giving the plan: %d %q", n, s)
		}
		// Billing's rule.
		w, err := settings.Of(a.st).SetBilling(t.Context(), f.tenB, "billing", map[string]*settings.Rule{"signin.ssoOnly": {Value: true}})
		if err != nil || w.Count != 1 || len(w.Tenants) != 1 || w.Tenants[0].ID != f.tenB {
			t.Fatalf("billing: %+v %v", w, err)
		}
		// A change that does not turn it on warns of nothing.
		if n, _ := uncovered(f.root.do("PATCH", "/api/admin/plans/strict", map[string]any{"name": "Stricter"}).want(t, 200, "")); n != 0 {
			t.Fatalf("a name: %d", n)
		}
	})
}

// The organisation's console says when its ssoOnly is in effect and it has no
// ready emergency account (emergencyWarning, on the tenant and on the members
// list): after a plan turned it on, and after the only one lost its passkey.
func TestTheConsoleWarnsOfSSOOnlyWithoutAReadyEmergencyAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		warned := func() (bool, bool) {
			t.Helper()
			tn := f.root.do("GET", "/api/admin/tenants/"+f.tenB, nil).want(t, 200, "")
			ms := f.root.do("GET", "/api/admin/tenants/"+f.tenB+"/members", nil).want(t, 200, "")
			return tn.body["emergencyWarning"] == true, ms.body["emergencyWarning"] == true
		}
		if a, b := warned(); a || b {
			t.Fatal("warned before ssoOnly")
		}
		f.root.do("POST", "/api/admin/plans", map[string]any{"slug": "strict", "name": "Strict"}).want(t, 201, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/plan", map[string]any{"plan": "strict"}).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/plans/strict", map[string]any{"rules": map[string]any{"signin.ssoOnly": map[string]any{"value": true}}}).want(t, 200, "")
		if a, b := warned(); !a || !b {
			t.Fatalf("not warned: %v %v", a, b)
		}
		f.emergency(t, f.root, "adm-b", true).want(t, 200, "")
		if a, b := warned(); a || b {
			t.Fatal("warned with a ready one")
		}
		em := f.signIn(t, "adm-b")
		pks := em.do("GET", "/api/account/passkeys", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "").body["passkeys"].([]any)
		em.do("DELETE", "/api/account/passkeys/"+pks[0].(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
		if a, b := warned(); !a || !b {
			t.Fatalf("not warned once it is not ready: %v %v", a, b)
		}
	})
}

// notices counts the notifications of the kind each person has in the tenant.
func (f *emFx) notices(t *testing.T, kind string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for name, id := range f.ids {
		var n int
		if err := f.a.st.Q().QueryRow(context.Background(), `SELECT COUNT(*) FROM notifications WHERE kind = ? AND user_id = ? AND tenant_id = ?`, kind, id, f.tenB).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[name] = n
	}
	return out
}

// The only ready emergency account of an organisation whose ssoOnly is on is told
// before it deletes its last passkey (its account data names the organisation, and
// which passkeys present); the delete is not refused, and the organisation's other
// administrators are told, in the app and by mail. With a second ready one nothing
// is said.
func TestTheLastReadyEmergencyAccountLosingItsPasskeyIsToldAndTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), f.ids["adm-b2"], "adm-b2@acme.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.ids["adm-b2"])
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		acct := em.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		if l, _ := acct.body["lastEmergency"].([]any); l == nil || len(l) != 0 {
			t.Fatalf("two ready: %s", acct.raw)
		}
		f.emergency(t, f.root, "adm-b2", false).want(t, 200, "")
		acct = em.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		l, _ := acct.body["lastEmergency"].([]any)
		if len(l) != 1 || l[0].(map[string]any)["name"] != "Acme" {
			t.Fatalf("the only one: %s", acct.raw)
		}
		pks := acct.body["passkeys"].([]any)
		if len(pks) != 1 || pks[0].(map[string]any)["presents"] != true {
			t.Fatalf("the passkeys: %s", acct.raw)
		}
		em.do("DELETE", "/api/account/passkeys/"+pks[0].(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
		got := f.notices(t, "emergency_unready")
		if got["adm-b2"] != 1 || got["adm-b3"] != 1 || got["adm-b"] != 0 {
			t.Fatalf("the notifications: %v", got)
		}
		if m := lastTo(t, srv, "adm-b2@acme.example"); !strings.Contains(m.Text, "adm-b") || !strings.Contains(m.Subject, "Acme") {
			t.Fatalf("the mail: %s %s", m.Subject, m.Text)
		}
		a.auth.FlushAudit(context.Background())
		if r := f.root.do("GET", "/api/admin/audit?kind=emergency_unready", nil, scopeHeader, "tenant:"+f.tenB).want(t, 200, ""); strings.Count(r.raw, `"kind":"emergency_unready"`) != 1 {
			t.Fatalf("the audit: %s", r.raw)
		}
	})
}

// A site administrator disabling the only ready emergency account tells the
// organisation's other administrators the same way; disabling it again tells
// nobody twice.
func TestDisablingTheLastReadyEmergencyAccountIsTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		f.root.do("PATCH", "/api/users/"+f.ids["adm-b"], map[string]any{"disabled": true}).want(t, 200, "")
		f.root.do("PATCH", "/api/users/"+f.ids["adm-b"], map[string]any{"disabled": true}).want(t, 200, "")
		if got := f.notices(t, "emergency_unready"); got["adm-b2"] != 1 || got["adm-b3"] != 1 || got["adm-b"] != 0 {
			t.Fatalf("the notifications: %v", got)
		}
	})
}

// Under an emergency proof, turning ssoOnly off, disabling the organisation's
// sign-in provider and deleting it each end the hour's limit in practice: each
// tells the other administrators once. The same done by the site's
// administrator tells nobody.
func TestAnEmergencyProofEndingItsLimitIsTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		put := "/api/admin/tenants/" + f.tenB + "/settings/signin.ssoOnly"
		f.root.do("PUT", put, map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		f.enter(t, em, f.keys["adm-b"], f.tenB).want(t, 204, "")
		want := func(n int) {
			t.Helper()
			if got := f.notices(t, "emergency_action"); got["adm-b2"] != n || got["adm-b3"] != n || got["adm-b"] != 0 {
				t.Fatalf("want %d each: %v", n, got)
			}
		}
		want(0)
		em.do("PUT", put, map[string]any{"value": false}).want(t, 200, "")
		want(1)
		f.root.do("PUT", put, map[string]any{"value": true}).want(t, 200, "")
		prov := "/api/admin/tenants/" + f.tenB + "/providers/" + f.own
		em.do("PATCH", prov, map[string]any{"enabled": false}).want(t, 200, "")
		want(2)
		f.root.do("PATCH", prov, map[string]any{"enabled": true}).want(t, 200, "")
		f.root.do("PATCH", prov, map[string]any{"enabled": false}).want(t, 200, "")
		f.root.do("PATCH", prov, map[string]any{"enabled": true}).want(t, 200, "")
		want(2)
		em.do("DELETE", prov+"?force=1", nil).want(t, 204, "")
		want(3)
	})
}

// An emergency proof that makes the organisation's single sign-on unusable by another way than the rule or a
// provider (here: removing its domains, without which its providers sign nobody in) has ended its own limit just
// the same, and the other administrators are told.
func TestAnEmergencyProofEndingItsLimitAnotherWayIsTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		f.enter(t, em, f.keys["adm-b"], f.tenB).want(t, 204, "")
		told := func() int {
			t.Helper()
			got := f.notices(t, "emergency_action")
			if got["adm-b"] != 0 || got["adm-b2"] != got["adm-b3"] {
				t.Fatalf("who was told: %v", got)
			}
			return got["adm-b2"]
		}
		// A write that leaves the limit in place tells nobody.
		em.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.social", map[string]any{"value": false})
		if n := told(); n != 0 {
			t.Fatalf("%d told of a write that ends nothing", n)
		}
		list := em.do("GET", "/api/admin/tenants/"+f.tenB+"/domains", nil).want(t, 200, "")
		domains, _ := list.body["domains"].([]any)
		if len(domains) == 0 {
			t.Fatalf("no domains: %s", list.raw)
		}
		for _, d := range domains {
			em.do("DELETE", "/api/admin/tenants/"+f.tenB+"/domains/"+d.(map[string]any)["domain"].(string), nil).want(t, 204, "")
		}
		// The organisation is open to the session now: its limit is gone.
		em.do("GET", "/api/spaces", nil, tenantHeader, f.tenB).want(t, 200, "")
		if n := told(); n != 1 {
			t.Fatalf("%d told of the limit ending, want 1", n)
		}
	})
}
