package api_test

import (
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
