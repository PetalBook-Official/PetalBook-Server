package api_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// Review round 1 of 5.14 part 2.

// Held requests can always be decided while approval is on, with or without the
// domains feature; with neither on the routes are refused as before.
func TestHeldRequestsAreDecidedWithoutTheDomainsFeature(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.root.do("PUT", "/api/admin/settings/features.domains", map[string]any{"value": false, "confirm": confirmToken(t, f.root, "features.domains", "")}).want(t, 200, "")
		f.admB.do("GET", joinPath(f.tenB), nil).want(t, 403, "feature_off")
		f.root.do("GET", joinPath(store.DefaultTenantID), nil).want(t, 403, "feature_off")
		// Holding the organisation's new members for approval makes its requests decidable again.
		f.admB.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/registration.approval", map[string]any{"value": true}).want(t, 200, "")
		fillJoins(t, a, f.tenB, 0, 2, "", "")
		f.admB.do("GET", joinPath(f.tenB), nil).want(t, 200, "")
		id := f.admB.do("GET", joinPath(f.tenB), nil).want(t, 200, "").body["items"].([]any)[0].(map[string]any)["id"].(string)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/deny", nil).want(t, 200, "")
		// The site's own requests, by the site's value.
		f.root.putSetting("registration.approval", true).want(t, 200, "")
		f.root.do("GET", joinPath(store.DefaultTenantID), nil).want(t, 200, "")
		// An organisation with neither is refused.
		f.admA.do("PUT", "/api/admin/tenants/"+f.tenA+"/settings/registration.approval", map[string]any{"value": false}).want(t, 200, "")
		f.admA.do("GET", joinPath(f.tenA), nil).want(t, 403, "feature_off")
	})
}

func fillJoins(t *testing.T, a *acc, tenant string, from, n int, provider, subject string) {
	t.Helper()
	now := a.clock.Now()
	err := a.st.Tx(t.Context(), func(q store.Q) error {
		for i := from; i < from+n; i++ {
			id := fmt.Sprintf("FILL%s%06d", tenant, i)
			if err := store.InsertJoinRequest(t.Context(), q, store.JoinRequest{ID: id, TenantID: tenant, Username: "fill" + strings.ToLower(id), Name: "x",
				Email: id + "@fill.example", EmailKey: strings.ToLower(id) + "@fill.example", Domain: "", Lang: "en", TokenHash: "t" + id,
				ProviderID: provider, Subject: subject, Created: now, Expires: now.Add(time.Hour)}, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// One single sign-on identity has at most 3 requests waiting, across tenants.
func TestOneIdentityHasAtMostThreeRequestsWaiting(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		approvalOn(t, f.admB, f.tenB)
		var pid string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT id FROM providers WHERE slug = 'acme-sso'`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		for _, tn := range []string{f.tenC, store.DefaultTenantID} {
			fillJoins(t, a, tn, 0, 1, pid, "s-newbie")
		}
		fillJoins(t, a, f.tenB, 0, 1, pid, "s-newbie")
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "newbie", nil); !strings.Contains(loc, "sso_error=join_limit") {
			t.Fatalf("over the identity's cap: %s", loc)
		}
		if rowCount(t, a, `SELECT COUNT(*) FROM join_requests WHERE username = 'newbie'`) != 0 {
			t.Fatal("a request over the cap was stored")
		}
	})
}

// The tenant's cap is 10,000 while it holds its members for approval (1,000 otherwise).
func TestTheTenantsCapIsTenThousandWhileApprovalIsOn(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		approvalOn(t, f.admB, f.tenB)
		fillJoins(t, a, f.tenB, 0, 1000, "", "")
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "newbie", nil); !strings.HasPrefix(loc, "/register/waiting#") {
			t.Fatalf("1,000 waiting is not the cap while approval is on: %s", loc)
		}
		fillJoins(t, a, f.tenB, 1000, 9000-1, "", "") // 1,000 and the one of newbie: 10,000 waiting
		if loc := idp.signIn2(t, a.newClient(""), "acme-sso", "boss", nil); !strings.Contains(loc, "sso_error=join_limit") {
			t.Fatalf("10,000 waiting is the cap: %s", loc)
		}
	})
}

// A request held for a single sign-on keeps what the provider said of the address.
func TestAHeldSignOnKeepsWhatTheProviderSaidOfTheAddress(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	idp.addUser("un1", testidp.Claims{"sub": "s-un1", "preferred_username": "un1", "email": "un1@elsewhere.example", "email_verified": false, "name": "un1"})
	idp.addUser("na1", testidp.Claims{"sub": "s-na1", "preferred_username": "na1", "name": "na1"})
	idp.addUser("tk1", testidp.Claims{"sub": "s-tk1", "preferred_username": "tk1", "email": "holder@elsewhere.example", "email_verified": false, "name": "tk1"})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newAutoLinkFx(t, a, idp)
		approvalOn(t, f.admB, f.tenB)
		f.personal(t, "holder", "holder@elsewhere.example", true, false)
		decide := func(name string) {
			t.Helper()
			c := a.newClient("")
			if loc := idp.signIn2(t, c, "acme-sso", name, nil); !strings.HasPrefix(loc, "/register/waiting#") {
				t.Fatalf("%s: %s", name, loc)
			}
			id := pendingID(t, f.admB, f.tenB)
			f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		}
		// An address the provider did not vouch for: the account has it, unverified.
		decide("un1")
		if u := userTenant(t, a, "un1"); u.Email != "un1@elsewhere.example" || u.EmailVerified {
			t.Fatalf("%+v", u.User)
		}
		// No address: the request is kept by the identity, and the account has none.
		c := a.newClient("")
		idp.signIn2(t, c, "acme-sso", "na1", nil)
		var key, email string
		if err := a.st.Q().QueryRow(t.Context(), `SELECT email_key, email FROM join_requests WHERE state = 'pending'`).Scan(&key, &email); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(key, "~sso:") || email != "" {
			t.Fatalf("%q %q", key, email)
		}
		id := pendingID(t, f.admB, f.tenB)
		f.admB.do("POST", joinPath(f.tenB)+"/"+id+"/approve", map[string]any{}).want(t, 200, "")
		if u := userTenant(t, a, "na1"); u.Email != "" || u.EmailVerified || u.TenantID != f.tenB {
			t.Fatalf("%+v", u.User)
		}
		// An address a verified account holds: dropped, and the holder keeps it.
		decide("tk1")
		if u := userTenant(t, a, "tk1"); u.Email != "" {
			t.Fatalf("%+v", u.User)
		}
		if u := userTenant(t, a, "holder"); u.Email != "holder@elsewhere.example" || !u.EmailVerified {
			t.Fatalf("%+v", u.User)
		}
	})
}

// Who has agreed counts the layer's people now: not a person who left it, nor one in the recycle bin.
func TestTheCountOfWhoAgreedLeavesOutThoseWhoLeftAndTheDeleted(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.setTenantVersion(t, f.root, f.tenB, "b1").want(t, 200, "")
		agree(f.memB, f.tenB, "b1").want(t, 200, "")
		agree(f.admB, f.tenB, "b1").want(t, 200, "")
		agree(f.dualB, f.tenB, "b1").want(t, 200, "")
		count := func() float64 {
			return f.admB.do("GET", "/api/admin/terms", nil).want(t, 200, "").body["accepted"].(float64)
		}
		if count() != 3 {
			t.Fatal(count())
		}
		if _, err := a.st.Q().Exec(t.Context(), `DELETE FROM tenant_members WHERE tenant_id = ? AND user_id = ?`, f.tenB, f.userDual); err != nil {
			t.Fatal(err)
		}
		a.dropMembershipCache(t, "dual")
		if n := count(); n != 2 {
			t.Fatalf("a person who left is counted: %v", n)
		}
		if _, err := a.st.Q().Exec(t.Context(), `UPDATE users SET deleted_at = ?, recycle_item = 'R1' WHERE id = ?`, a.clock.Now().UnixMilli(), f.userB); err != nil {
			t.Fatal(err)
		}
		if n := count(); n != 1 {
			t.Fatalf("a deleted person is counted: %v", n)
		}
	})
}

// What starts something for a signed-in person is theirs: terms they have not
// agreed to stop it (the start of linking a sign-in, a forge's connect callback).
func TestTermsStopWhatPublicRoutesDoForASignedInPerson(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		f.setSiteVersionRaw(t, "s1").want(t, 200, "")
		mustTerms(t, f.memB.do("POST", "/api/auth/oidc/nowhere/start", map[string]any{"intent": "link"}), "site", "s1")
		mustTerms(t, f.memB.do("GET", "/api/account/links/github/callback?code=x&state=y", nil), "site", "s1")
		// Signing in is not stopped: a sign-in starts from nobody.
		if r := f.memB.do("POST", "/api/auth/oidc/nowhere/start", map[string]any{"intent": "login"}); r.code == 403 && r.body["error"] == "terms_required" {
			t.Fatal(r.raw)
		}
	})
}

// A person moves to a context whose terms are met whatever the current one asks;
// signing out and the context's own groups follow the terms too.
func TestTermsDoNotTrapAPersonInTheContextThatAsksThem(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		groups := func(c *client) int {
			return len(f.memB.do("GET", "/api/account", nil).want(t, 200, "").body["groups"].([]any))
		}
		if groups(f.memB) != 1 {
			t.Fatal("mem-b is in a group of B")
		}
		f.setTenantVersion(t, f.root, f.tenB, "b1").want(t, 200, "")
		// B's terms are due: its groups are not listed while they are, and B's context is refused.
		if n := groups(f.memB); n != 0 {
			t.Fatalf("the groups of an organisation whose terms are due are listed: %d", n)
		}
		// The session whose current organisation is B moves home without agreeing.
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": f.tenB}).want(t, 200, "")
		mustTerms(t, f.dual.do("GET", "/api/spaces", nil), f.tenB, "b1")
		f.dual.do("PUT", "/api/session/tenant", map[string]any{"tenant": store.DefaultTenantID}).want(t, 200, "")
		f.dual.do("GET", "/api/spaces", nil).want(t, 200, "")
		// Signing out is always possible, with the site's terms due too.
		f.setSiteVersionRaw(t, "s1").want(t, 200, "")
		mustTerms(t, f.dual.do("GET", "/api/spaces", nil), "site", "s1")
		if r := f.dual.do("POST", "/api/logout", nil); r.code != 200 && r.code != 204 {
			t.Fatalf("sign-out under terms due: %d %s", r.code, r.raw)
		}
		f.dual.do("GET", "/api/account", nil).want(t, 401, "")
	})
}

// An organisation's terms are not shown to a session that has not proved itself to it.
func TestAnOrganisationsTermsAreNotShownBeforeItsProof(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newProofFx(t, a, idp)
		f.identity(t, f.own, "duo", "sub-alice")
		f.ssoOnly(t, f.admB, f.tenB, true)
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/legal.version", map[string]any{"value": "b1"}).want(t, 200, "")
		duo := f.signIn(t, "duo")
		in(duo, f.tenB).want(t, 403, "tenant_sso_required")
		duo.do("GET", "/api/spaces/"+f.spaceB+"/tree", nil).want(t, 403, "tenant_sso_required")
		agree(duo, f.tenB, "b1").want(t, 200, "") // agreeing needs no proof
		in(duo, f.tenC).want(t, 200, "")
	})
}

// The registration mail of a site that holds its registrations says that someone will decide.
func TestAHeldSiteRegistrationsMailSaysSomeoneWillDecide(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.putSetting("registration.mode", "open").want(t, 200, "")
		root.putSetting("registration.approval", true).want(t, 200, "")
		for _, lang := range []string{"en", "zh-Hans"} {
			email := lang + "@example.test"
			reg(a.newClient(""), map[string]any{"username": "u" + lang[:2], "email": email, "lang": lang}).want(t, 202, "")
			m := lastTo(t, srv, email)
			if lang == "en" && !strings.Contains(m.Text, "approve or deny") || lang != "en" && !strings.Contains(m.Text, "批准或拒绝") {
				t.Fatalf("%s: %q", lang, m.Text)
			}
		}
	})
}
