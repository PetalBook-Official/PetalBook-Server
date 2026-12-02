package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// A token records the organisation's single sign-on only while that proof
// still counts for the session: a session signed in through it longer ago than
// the organisation's sessions.maxDays, let in again by a passkey (signin.ssoOnly
// off), makes a token that records the passkey. Turned on, the rule then
// refuses the token as it refuses the session.
func TestATokenDoesNotRecordASingleSignOnOlderThanTheOrganisationsLifetime(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		f.tset(f.root, f.tenB, "sessions.maxDays", 2).want(t, 200, "")
		key := newVKey(f.duoID)
		f.signIn(t, "duo").register(t, key, "key").want(t, 201, "")
		c := a.newClient("")
		if loc := f.idp.signIn2(t, c, "acme-sso", "alice", nil); loc != "/" || signedInAs(t, c) != "duo" {
			t.Fatalf("%q %q", loc, signedInAs(t, c))
		}
		in(c, f.tenB).want(t, 200, "")
		for range 3 { // used within the idle times, past B's two days
			a.clock.Advance(17 * time.Hour)
			in(c, store.DefaultTenantID).want(t, 200, "")
		}
		in(c, f.tenB).want(t, 401, "session_expired_for_tenant")
		c.present(t, key, f.tenB).want(t, 204, "")
		in(c, f.tenB).want(t, 200, "")

		c.reverify(t)
		id, secret := f.token(t, c, f.tenB, f.spaceB)
		if m, _, _ := proofRow(t, a, "api_tokens", id); m != "passkey" {
			t.Fatalf("the token records %q", m)
		}
		f.root.reverify(t)
		f.ssoOnly(t, f.root, f.tenB, true)
		in(c, f.tenB).want(t, 401, "session_expired_for_tenant")
		a.bearer(secret, "").do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
	})
}
