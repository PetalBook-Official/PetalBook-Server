package api_test

import (
	"context"
	"strings"
	"testing"

	"petalbook.app/server/internal/auth/testidp"
	"petalbook.app/server/internal/store"
)

// Administrators named by an organisation's identity provider (3.6 d6): a
// tenant's own provider lists groups whose people are the tenant's
// administrators, only while the tenant has features.idpAdmins.

func idpAdminsFeature(t *testing.T, f *ssoFx, on bool) {
	t.Helper()
	f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/features.idpAdmins",
		map[string]any{"siteRule": map[string]any{"value": on, "lower": map[string]any{"mode": "lock"}}}).want(t, 200, "")
}

func adminGroups(v ...string) map[string]any {
	return map[string]any{"adminGroups": v}
}

func roleSourceOf(t *testing.T, a *acc, username string) string {
	t.Helper()
	src, err := store.RoleSource(context.Background(), a.st.Q(), userTenant(t, a, username).TenantID, mustUserID(t, a, username))
	if err != nil {
		t.Fatal(err)
	}
	return src
}

// roleRows are the role_from_idp rows of one person, oldest first.
func roleRows(t *testing.T, a *acc, reader *client, username string) []map[string]any {
	t.Helper()
	a.auth.FlushAudit(context.Background())
	var out []map[string]any
	for _, r := range reader.audit(t, "role_from_idp") {
		if r["username"] == username || r["user"] == mustUserID(t, a, username) {
			out = append([]map[string]any{r}, out...)
		}
	}
	return out
}

func idpAdminsIDP(t *testing.T) *fakeIDP {
	idp := ssoIDP(t)
	for _, n := range []string{"ivy", "ned", "manu", "sam"} {
		idp.addUser(n, testidp.Claims{"sub": "sub-" + n, "preferred_username": n, "email": n + "@acme.example", "name": n, "groups": []string{"staff"}})
	}
	return idp
}

func TestAGroupOfTheIdentityProviderMakesATenantAdministerAndTakesItBack(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		idp.idp.Users["ivy"]["groups"] = []string{"staff", "ops"}
		f := newSSOFx(t, a, idp)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true})
		p := providersPath(f.tenB) + "/" + id
		// Not without the feature, whoever asks.
		f.admB.do("PATCH", p, map[string]any{"groups": adminGroups("ops")}).want(t, 403, "feature_off")
		f.root.do("PATCH", "/api/admin/providers/"+id, map[string]any{"groups": adminGroups("ops")}).want(t, 403, "feature_off")
		idpAdminsFeature(t, f, true)
		r := f.admB.do("PATCH", p, map[string]any{"groups": adminGroups("ops", "ops", "root")}).want(t, 200, "")
		if g := r.body["groups"].(map[string]any); len(strs(g["adminGroups"])) != 2 {
			t.Fatalf("%s", r.raw)
		}
		f.admB.do("PATCH", p, map[string]any{"groups": adminGroups("")}).want(t, 400, "invalid")
		f.admB.do("PATCH", p, map[string]any{"groups": adminGroups("ops")}).want(t, 200, "")

		// In the group at the first sign-in: the account is made and is an administrator.
		c := a.newClient("")
		idp.signIn2(t, c, "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" || u.SiteAdmin || u.TenantID != f.tenB || !strings.HasPrefix(roleSourceOf(t, a, "ivy"), "idp:") {
			t.Fatalf("%+v", u)
		}
		if got := c.do("GET", "/api/users", nil); got.code != 200 {
			t.Fatalf("an administrator reads people: %s", got.raw)
		}
		rows := roleRows(t, a, f.admB, "ivy")
		if len(rows) != 1 || rows[0]["detail"].(map[string]any)["to"] != "admin" || rows[0]["detail"].(map[string]any)["provider"] != "acme-sso" {
			t.Fatalf("%v", rows)
		}
		// Never the site's.
		if r := f.root.do("GET", "/api/users?role=site", nil).want(t, 200, ""); len(r.body["users"].([]any)) != 1 {
			t.Fatalf("%s", r.raw)
		}

		// Still in the group: nothing more is written.
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if rows := roleRows(t, a, f.admB, "ivy"); len(rows) != 1 {
			t.Fatalf("%v", rows)
		}
		// Out of it: a member again, and the cache of their session says so.
		idp.idp.Users["ivy"]["groups"] = []string{"staff"}
		c2 := a.newClient("")
		idp.signIn2(t, c2, "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "member" || roleSourceOf(t, a, "ivy") != "" {
			t.Fatalf("%+v", u)
		}
		c2.do("GET", "/api/users", nil).want(t, 403, "forbidden")
		rows = roleRows(t, a, f.admB, "ivy")
		if len(rows) != 2 || rows[1]["detail"].(map[string]any)["to"] != "member" {
			t.Fatalf("%v", rows)
		}
		// A person with no claim at all keeps what they have (the setting groups.missing is keep).
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		delete(idp.idp.Users["ivy"], "groups")
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("a missing claim changes nothing: %+v", u)
		}
	})
}

func TestAnAdministratorMadeByAPersonIsNeverTakenBackBySignIn(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true, "groups": adminGroups("ops")})
		// manu was made an administrator by invitation; ivy by the group, and then confirmed by a person.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "admin"}).want(t, 201, "")
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "manu", "name": "manu", "password": pw}).want(t, 201, "")
		f.link(t, id, "manu", "sub-manu")
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if !strings.HasPrefix(roleSourceOf(t, a, "ivy"), "idp:") {
			t.Fatal("made by the group")
		}
		f.admB.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "ivy"), map[string]any{"role": "admin"}).want(t, 200, "")
		if roleSourceOf(t, a, "ivy") != "" {
			t.Fatal("a person saying so makes it theirs")
		}
		idp.idp.Users["ivy"]["groups"] = []string{"staff"}
		for _, who := range []string{"ivy", "manu"} {
			idp.signIn2(t, a.newClient(""), "acme-sso", who, nil)
			if u := userTenant(t, a, who); u.Role != "admin" {
				t.Fatalf("%s: %+v", who, u)
			}
		}
		if rows := roleRows(t, a, f.admB, "manu"); len(rows) != 0 {
			t.Fatalf("%v", rows)
		}
		// A member made one by a person and later in the group is not marked as the provider's.
		idp.idp.Users["ned"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ned", nil)
		idp.idp.Users["ned"]["groups"] = []string{"staff"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ned", nil)
		if u := userTenant(t, a, "ned"); u.Role != "member" {
			t.Fatalf("%+v", u)
		}
	})
}

func TestWithoutTheFeatureAGroupMakesNoOneAnAdministratorAndTakesTheRoleBack(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true, "groups": adminGroups("ops")})
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.idp.Users["sam"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("%+v", u)
		}
		// Off: a person in the group is not made one, and one the provider made loses it at the next sign-in.
		idpAdminsFeature(t, f, false)
		idp.signIn2(t, a.newClient(""), "acme-sso", "sam", nil)
		if u := userTenant(t, a, "sam"); u.Role != "member" {
			t.Fatalf("%+v", u)
		}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "member" {
			t.Fatalf("%+v", u)
		}
		// On again: the list was kept.
		idpAdminsFeature(t, f, true)
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("%+v", u)
		}
		// And the site's providers have no such list.
		sp := idp.providerBody("corp", map[string]any{"groups": adminGroups("ops")})
		f.root.do("POST", "/api/admin/providers", sp).want(t, 400, "invalid")
	})
}

func TestTheProviderNeverDemotesTheLastEmergencyAccountOfAnSSOOnlyTenant(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"groups": adminGroups("ops")})
		// ivy has an account with a password, linked to the provider.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "member"}).want(t, 201, "")
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "ivy", "name": "ivy", "password": pw}).want(t, 201, "")
		f.link(t, id, "ivy", "sub-ivy")
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("%+v", u)
		}
		// She is the last emergency account once the tenant's own is a member and its sign-in is SSO only.
		a.designate(f.tenB, "ivy")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "adm-b"), map[string]any{"role": "member"}).want(t, 200, "")
		idp.idp.Users["ivy"]["groups"] = []string{"staff"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" || !strings.HasPrefix(roleSourceOf(t, a, "ivy"), "idp:") {
			t.Fatalf("kept: %+v", u)
		}
		rows := roleRows(t, a, f.root, "ivy")
		last := rows[len(rows)-1]["detail"].(map[string]any)
		if last["skipped"] != "last_emergency_account" || last["to"] != "member" {
			t.Fatalf("%v", rows)
		}
		// Another emergency account lets her go.
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "adm-b"), map[string]any{"role": "admin"}).want(t, 200, "")
		a.designate(f.tenB, "adm-b")
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "member" {
			t.Fatalf("%+v", u)
		}
	})
}

func TestASiteAdministratorIsNeverMadeOneThroughATenantsProvider(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	idp.addUser("rooty", testidp.Claims{"sub": "sub-rooty", "preferred_username": "rooty", "email": "rooty@acme.example", "groups": []string{"ops"}})
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true, "groups": adminGroups("ops")})
		// The site's own administrator at the tenant's provider is refused outright.
		f.link(t, id, "root", "sub-rooty")
		c := a.newClient("")
		if loc := idp.signIn2(t, c, "acme-sso", "rooty", nil); loc != "/login?sso_error=not_allowed" {
			t.Fatal(loc)
		}
		if u := userTenant(t, a, "root"); !u.IsSiteAdmin() || roleSourceOf(t, a, "root") != "" {
			t.Fatalf("%+v", u)
		}
		// A member of the tenant in the group is a tenant administrator and no more.
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" || u.SiteAdmin {
			t.Fatalf("%+v", u)
		}
		a.auth.FlushAudit(context.Background())
		if rows := roleRows(t, a, f.root, "root"); len(rows) != 0 {
			t.Fatalf("%v", rows)
		}
	})
}

// Only the provider that gave the role takes it back, and gives back what the
// person was: a viewer who is promoted and then leaves the group is a viewer.
func TestOnlyTheProviderThatGaveTheRoleTakesItBackAndRestoresWhatTheyWere(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/acme-two/callback")
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		one := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"groups": adminGroups("ops")})
		two := f.orgProvider(t, f.admB, f.tenB, "acme-two", nil) // no list at all
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "viewer"}).want(t, 201, "")
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "ivy", "name": "ivy", "password": pw}).want(t, 201, "")
		f.link(t, one, "ivy", "sub-ivy")
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("%+v", u)
		}
		if src := roleSourceOf(t, a, "ivy"); src != store.IdPRoleSource(one, "viewer") {
			t.Fatalf("%q", src)
		}
		// Through a provider with no list (another's grant is not its to take back), out of the group: still an administrator.
		now := a.clock.Now()
		if err := store.InsertLink(context.Background(), a.st.Q(), store.Link{ID: "LIVY2", ProviderID: two, UserID: mustUserID(t, a, "ivy"), Subject: "sub-ivy2", SignIn: true, Created: now, LastUsed: now}); err != nil {
			t.Fatal(err)
		}
		idp.idp.Users["ivy"]["groups"] = []string{"staff"}
		idp.idp.Users["ivy"]["sub"] = "sub-ivy2"
		idp.signIn2(t, a.newClient(""), "acme-two", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "admin" {
			t.Fatalf("another provider took it back: %+v", u)
		}
		// Through the provider that gave it: back to what they were, a viewer.
		idp.idp.Users["ivy"]["sub"] = "sub-ivy"
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "viewer" || roleSourceOf(t, a, "ivy") != "" {
			t.Fatalf("%+v", u)
		}
		rows := roleRows(t, a, f.admB, "ivy")
		if last := rows[len(rows)-1]["detail"].(map[string]any); last["to"] != "viewer" || last["from"] != "admin" {
			t.Fatalf("%v", rows)
		}
	})
}

// A viewer the group made an administrator goes back to viewer even when a
// group of theirs owns a space (the ceiling caps it); an emptied list takes the
// role back at the next sign-in as switching the feature off does.
func TestTheRoleGoesBackToViewerThroughAGroupAndAnEmptiedListTakesIt(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true, "groups": adminGroups("ops")})
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "viewer"}).want(t, 201, "")
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "ivy", "name": "ivy", "password": pw}).want(t, 201, "")
		f.link(t, id, "ivy", "sub-ivy")
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		// As an administrator she is put in a group that owns a space.
		owner := f.admB.do("POST", "/api/spaces", map[string]any{"name": "Team"}).want(t, 201, "").body["id"].(string)
		g := f.admB.mkGroup(t, "owners", "local")
		f.admB.do("POST", spacePath(owner)+"/groups", map[string]any{"groupId": g, "role": "owner"}).want(t, 201, "")
		f.admB.groupAdd(t, g, mustUserID(t, a, "ivy")).want(t, 200, "")
		idp.idp.Users["ivy"]["groups"] = []string{"staff"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		if u := userTenant(t, a, "ivy"); u.Role != "viewer" {
			t.Fatalf("a viewer again, capped through the group: %+v", u)
		}

		// The list is emptied while someone it promoted is out of the group: the next sign-in takes the role back.
		idp.idp.Users["sam"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "sam", nil)
		if u := userTenant(t, a, "sam"); u.Role != "admin" {
			t.Fatalf("%+v", u)
		}
		f.admB.do("PATCH", providersPath(f.tenB)+"/"+id, map[string]any{"groups": map[string]any{"adminGroups": []string{}}}).want(t, 200, "")
		idp.signIn2(t, a.newClient(""), "acme-sso", "sam", nil)
		if u := userTenant(t, a, "sam"); u.Role != "member" {
			t.Fatalf("an emptied list is a definite no: %+v", u)
		}
	})
}

// Deleting the provider that gave the role gives every person their old role
// back inside the delete, one audit row each; the last password administrator
// of a tenant that requires single sign-on stays one, made manual.
func TestDeletingTheProviderGivesBackTheRolesItGave(t *testing.T) {
	t.Parallel()
	idp := idpAdminsIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		idpAdminsFeature(t, f, true)
		id := f.orgProvider(t, f.admB, f.tenB, "acme-sso", map[string]any{"_open": true, "groups": adminGroups("ops")})
		for _, n := range []string{"sam", "ned"} {
			idp.idp.Users[n]["groups"] = []string{"ops"}
			idp.signIn2(t, a.newClient(""), "acme-sso", n, nil)
		}
		// ivy has a password and is the last such administrator once the tenant requires its SSO.
		inv := f.admB.do("POST", "/api/invites", map[string]any{"role": "viewer"}).want(t, 201, "")
		a.newClient("").do("POST", "/api/invites/accept", map[string]any{"token": inv.body["token"], "username": "ivy", "name": "ivy", "password": pw}).want(t, 201, "")
		f.link(t, id, "ivy", "sub-ivy")
		idp.idp.Users["ivy"]["groups"] = []string{"ops"}
		idp.signIn2(t, a.newClient(""), "acme-sso", "ivy", nil)
		// A second provider keeps the tenant able to sign in by SSO.
		idp.idp.RedirectURIs = append(idp.idp.RedirectURIs, testPublic+"/api/auth/oidc/acme-two/callback")
		f.orgProvider(t, f.admB, f.tenB, "acme-two", nil)
		a.designate(f.tenB, "ivy")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+mustUserID(t, a, "adm-b"), map[string]any{"role": "member"}).want(t, 200, "")
		f.root.do("DELETE", providersPath(f.tenB)+"/"+id+"?force=1", nil).want(t, 204, "")
		for _, n := range []string{"sam", "ned"} {
			if u := userTenant(t, a, n); u.Role != "member" || roleSourceOf(t, a, n) != "" {
				t.Fatalf("%s: %+v", n, u)
			}
		}
		if u := userTenant(t, a, "ivy"); u.Role != "admin" || roleSourceOf(t, a, "ivy") != "" {
			t.Fatalf("kept, and no longer the provider's: %+v", u)
		}
		rows := roleRows(t, a, f.root, "ivy")
		if len(rows) < 2 || rows[len(rows)-1]["detail"].(map[string]any)["skipped"] != "last_emergency_account" {
			t.Fatalf("%v", rows)
		}
		if rows := roleRows(t, a, f.root, "sam"); len(rows) != 2 || rows[1]["detail"].(map[string]any)["to"] != "member" {
			t.Fatalf("%v", rows)
		}
	})
}
