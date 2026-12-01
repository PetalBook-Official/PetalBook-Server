package api_test

import (
	"context"
	"strings"
	"testing"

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
