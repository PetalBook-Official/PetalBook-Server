package api_test

import (
	"testing"

	"petalbook.app/server/internal/store"
)

// GET /api/settings?space= asks the space's organisation before the space is
// opened (and, evicted, restored): a session without the organisation's proof
// is answered by the organisation's gate, as on the space's own routes, and
// learns nothing of the space. A space of an organisation the session has
// proved itself to answers as before.
func TestTheSettingsOfASpaceAskItsOrganisationBeforeItIsOpened(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, tokenSSOOpts(), func(t *testing.T, a *acc) {
		f := newTokenFx(t, a, idp)
		duo := f.signIn(t, "duo")
		adm := f.signIn(t, "adm-b")
		// Before the rule: both read the settings of B's space from anywhere they act.
		duo.do("GET", "/api/settings?space="+f.spaceB, nil, tenantHeader, f.tenC).want(t, 200, "")
		adm.do("GET", "/api/settings?space="+f.spaceB, nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")

		f.ssoOnly(t, f.root, f.tenB, true)
		// A member of the space acting in C, and B's administrator acting in the personal home: B's gate answers.
		r := duo.do("GET", "/api/settings?space="+f.spaceB, nil, tenantHeader, f.tenC).want(t, 403, "tenant_sso_required")
		if r.body["tenant"] != f.tenB {
			t.Fatal(r.raw)
		}
		adm.do("GET", "/api/settings?space="+f.spaceB, nil, tenantHeader, store.DefaultTenantID).want(t, 403, "tenant_sso_required")
		// What the session may act in is untouched.
		duo.do("GET", "/api/settings?space="+f.spaceC, nil, tenantHeader, f.tenC).want(t, 200, "")
		duo.do("GET", "/api/settings?space=NOSUCHSPACE0", nil, tenantHeader, f.tenC).want(t, 404, "not_found")
	})
}
