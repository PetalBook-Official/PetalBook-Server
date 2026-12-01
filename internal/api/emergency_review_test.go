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
