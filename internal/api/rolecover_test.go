package api_test

import (
	"context"
	"errors"
	"testing"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/store"
)

// Nobody gives more than they hold (docs/design/custom-roles.md, 2.4): every path that leaves a person with more keys
// in an organisation, or changes someone who holds more than the caller does, is refused with 403 forbidden, reason
// outranked, in the transaction of the change. The caller of these tests is a member who holds the keys of managing
// people and groups through a custom role: they hold a member's keys and those, never an administrator's.

func wantOutranked(t *testing.T, r result) {
	t.Helper()
	r.want(t, 403, "forbidden")
	if r.body["reason"] != "outranked" {
		t.Fatalf("not outranked: %s", r.raw)
	}
}

func notOutranked(t *testing.T, r result) {
	t.Helper()
	if r.body["reason"] == "outranked" {
		t.Fatalf("outranked: %s", r.raw)
	}
}

// managerFx is tenant B with its member mem-b made a manager of people, invitations and groups by a role.
func managerFx(t *testing.T, a *acc, more ...string) *tenFx {
	t.Helper()
	f := newTenFx(t, a)
	keys := append([]string{"tenant.users.read", "tenant.users.manage", "tenant.invites.manage", "tenant.groups.read", "tenant.groups.manage",
		"tenant.settings.read", "tenant.settings.write", "tenant.bulk.run"}, more...)
	grantRole(t, a, "RMGR", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userB, keys...)
	return f
}

func member(f *tenFx, id string) string {
	return "/api/admin/tenants/" + f.tenB + "/members/" + id
}

// Row 3 of the table, upwards and downwards: a built-in role that holds more than the caller does, by a role change, an
// invitation (one at a time or a batch), an account made by hand; and a person who holds more than the caller.
func TestAManagerNeitherMakesNorChangesSomeoneWhoHoldsMoreThanTheyDo(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := managerFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "plain-b", Role: "member", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		plain := mustUserID(t, a, "plain-b")
		// Invitations: an administrator's keys are every key of the organisation.
		wantOutranked(t, f.memB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "admin"}))
		f.memB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "member"}).want(t, 201, "")
		f.memB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "viewer"}).want(t, 201, "")
		f.admB.do("POST", "/api/invites", map[string]any{"tenant": f.tenB, "role": "admin"}).want(t, 201, "")
		r := f.memB.do("POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenB, "dryRun": true, "rows": []any{
			map[string]any{"user": "boss@acme-b.example", "role": "admin"}, map[string]any{"user": "peon@acme-b.example", "role": "member"}}}).want(t, 200, "")
		rows := r.body["results"].([]any)
		if rows[0].(map[string]any)["status"] != "invalid" || rows[1].(map[string]any)["status"] != "invited" {
			t.Fatalf("a batch that invites an administrator: %s", r.raw)
		}
		// An account made by hand.
		wantOutranked(t, f.memB.do("POST", "/api/admin/users", map[string]any{"tenant": f.tenB, "username": "newbie", "role": "admin"}))
		f.memB.do("POST", "/api/admin/users", map[string]any{"tenant": f.tenB, "username": "newbie", "role": "member"}).want(t, 201, "")
		// A membership: the role being given, and the person being changed.
		wantOutranked(t, f.memB.do("PATCH", member(f, plain), map[string]any{"role": "admin"}))
		wantOutranked(t, f.memB.do("PATCH", member(f, admB), map[string]any{"state": "suspended"}))
		wantOutranked(t, f.memB.do("PATCH", member(f, admB), map[string]any{"role": "viewer"}))
		wantOutranked(t, f.memB.do("DELETE", member(f, admB), nil))
		if m, err := store.GetMembership(context.Background(), a.st.Q(), f.tenB, admB); err != nil || m.Role != "admin" || m.State != "active" {
			t.Fatalf("the administrator was changed: %+v %v", m, err)
		}
		// Someone who holds no more than the caller is theirs to manage: a plain member, a viewer.
		f.memB.do("PATCH", member(f, plain), map[string]any{"state": "suspended"}).want(t, 200, "")
		f.memB.do("PATCH", member(f, plain), map[string]any{"state": "active"}).want(t, 200, "")
		// The administrator does both.
		f.admB.do("PATCH", member(f, plain), map[string]any{"role": "admin", "state": "active"}).want(t, 200, "")
	})
}

// Row 3 again, by an approval of a request to join: a viewer who manages people lets in a viewer, not a member (a
// member's keys, tenant.spaces.create, are ones they lack).
func TestAJoinRequestIsApprovedOnlyWithRolesTheApproverHolds(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: "view-b", Role: "viewer", Password: pw, TenantID: f.tenB}); err != nil {
			t.Fatal(err)
		}
		grantRole(t, a, "RVIEW", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "view-b"), "tenant.users.read", "tenant.users.manage")
		viewer := a.newClient("")
		viewer.do("POST", "/api/login", good("view-b")).want(t, 200, "")
		path := "/api/admin/tenants/" + f.tenB + "/join-requests/" + f.joinB + "/approve"
		wantOutranked(t, viewer.do("POST", path, map[string]any{"role": "member"}))
		notOutranked(t, viewer.do("POST", path, map[string]any{"role": "viewer"}))
	})
}

// Row 4 and the group paths: putting people into a group that holds roles gives them the roles, and taking them out
// or deleting the group takes them away; an invitation that names such a group gives them when it is accepted.
func TestAManagerOfGroupsHoldsTheRolesOfTheGroupsTheyFill(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := managerFx(t, a)
		ops := f.admB.mkGroup(t, "Ops", "local")
		auditors := f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "Auditors", "keys": []string{"tenant.audit.read"}}).want(t, 201, "").body["role"].(map[string]any)["id"].(string)
		f.admB.do("PUT", holderPath(f.tenB, auditors, "group", ops), nil).want(t, 204, "")
		members := "/api/admin/groups/" + ops + "/members"
		wantOutranked(t, f.memB.do("POST", members, map[string]any{"userIds": []string{f.userDual}}))
		wantOutranked(t, f.memB.do("POST", members+"/batch", map[string]any{"rows": []any{map[string]any{"user": "dual"}}}))
		if n := countRows(t, a, `SELECT COUNT(*) FROM group_members WHERE group_id = ?`, ops); n != 0 {
			t.Fatalf("a refused add put %d people in the group", n)
		}
		// An invitation naming the group is refused for the row.
		r := f.memB.do("POST", "/api/admin/members/batch", map[string]any{"tenant": f.tenB, "dryRun": false, "rows": []any{
			map[string]any{"user": "new@acme-b.example", "groups": []string{"Ops"}}}}).want(t, 200, "")
		if row := r.body["results"].([]any)[0].(map[string]any); row["status"] != "invalid" {
			t.Fatalf("an invitation into a group of roles the inviter lacks: %s", r.raw)
		}
		// A group without roles is theirs to fill.
		f.memB.do("POST", "/api/admin/groups/"+f.groupB+"/members", map[string]any{"userIds": []string{f.userDual}}).want(t, 200, "")
		// The administrator fills it; the manager neither takes someone out nor deletes the group.
		f.admB.do("POST", members, map[string]any{"userIds": []string{f.userDual}}).want(t, 200, "")
		wantOutranked(t, f.memB.do("DELETE", members+"/"+f.userDual, nil))
		wantOutranked(t, f.memB.do("DELETE", "/api/admin/groups/"+ops, nil))
		if n := countRows(t, a, `SELECT COUNT(*) FROM group_members WHERE group_id = ?`, ops); n != 1 {
			t.Fatalf("a refused removal changed the group: %d", n)
		}
		f.admB.do("DELETE", members+"/"+f.userDual, nil).want(t, 204, "")
		f.admB.do("DELETE", "/api/admin/groups/"+ops, nil).want(t, 204, "")
	})
}

// What a sign-in provider of the organisation does by itself (its administrators' groups make administrators, the
// groups it maps hold roles, its issuer answers for the identities linked to it) is the administrator's alone: no
// custom role holds the key, so a manager by role changes no provider.
func TestNoCustomRoleChangesASignInProvider(t *testing.T) {
	t.Parallel()
	idp := proofIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newSSOFx(t, a, idp)
		own := f.orgProvider(t, f.admB, f.tenB, "acme-sso", nil)
		mgr := f.member(t, f.admB, "mgr")
		for _, k := range []string{"tenant.signin.manage", "tenant.mail.manage", "tenant.domains.manage"} {
			f.admB.do("POST", rolesPath(f.tenB), map[string]any{"name": "R " + k, "keys": []string{k}}).want(t, 400, "invalid_role")
		}
		grantRole(t, a, "RMGR", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "mgr"), "tenant.settings.read", "tenant.settings.write", "tenant.users.read", "tenant.users.manage")
		path := providersPath(f.tenB) + "/" + own
		for _, body := range []map[string]any{
			{"groups": map[string]any{"enabled": true, "claim": "groups", "adminGroups": []string{"ops"}}},
			{"groups": map[string]any{"claim": "dept"}},
			{"oidc": map[string]any{"issuer": "https://other.example"}},
		} {
			mgr.do("PATCH", path, body).want(t, 403, "forbidden")
		}
		mgr.do("POST", providersPath(f.tenB), map[string]any{"type": "oidc", "slug": "mine"}).want(t, 403, "forbidden")
		mgr.do("DELETE", path, nil).want(t, 403, "forbidden")
		// The administrator is not refused for the same change.
		if r := f.admB.do("PATCH", path, map[string]any{"groups": map[string]any{"enabled": true, "claim": "groups", "adminGroups": []string{"ops"}}}); r.code == 403 && r.body["code"] == "forbidden" {
			t.Fatalf("the administrator is refused: %s", r.raw)
		}
	})
}

// Designating an emergency account of an administrator is for who holds what an administrator does.
func TestAManagerDoesNotMakeAnEmergencyAccountOfAnAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := managerFx(t, a)
		admB := mustUserID(t, a, "adm-b")
		// Past the confirmation step (the plan is asked, then its token is used), the change is refused.
		plan := f.memB.do("POST", "/api/admin/confirm", map[string]any{"action": "set_emergency", "tenant": f.tenB, "users": []string{admB}, "emergency": true})
		plan.want(t, 200, "")
		wantOutranked(t, f.memB.do("PUT", member(f, admB)+"/emergency", map[string]any{"emergency": true, "confirm": plan.body["confirm"]}))
	})
}

// The same downwards on a person's account, by a caller who holds tenant.users.manage across the site but not
// the keys an administrator holds in an organisation (a role of the whole site, which no endpoint makes; the
// store holds it): the account is not changed by them. An organisation's administrators never reach an account
// (accounts are the site's), and the accounts of people in organisations are outside the personal home's scope, so
// the check stands behind those; here it is asked of the account functions directly.
func TestAnAccountIsChangedOnlyByWhoHoldsWhatItsPersonHoldsInEachOrganisation(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		ctx := context.Background()
		admB := mustUserID(t, a, "adm-b")
		root, err := store.GetUser(ctx, a.st.Q(), store.AllTenants(), mustUserID(t, a, "root"))
		if err != nil {
			t.Fatal(err)
		}
		weak := authz.Subject{Site: authz.Of(authz.TenantUsersManage, authz.TenantUsersRead)}
		name := "Renamed"
		_, err = a.auth.UpdateUser(ctx, *root, weak, "", admB, auth.UserPatch{Name: &name})
		var ae *auth.Error
		if !errors.As(err, &ae) || ae.Reason != "outranked" || ae.Status != 403 {
			t.Fatalf("a caller who holds less than the person: %v", err)
		}
		// Giving a role that holds more than they do is refused the same way.
		admin := "admin"
		_, err = a.auth.UpdateUser(ctx, *root, weak, "", f.userB, auth.UserPatch{Role: &admin})
		if !errors.As(err, &ae) || ae.Reason != "outranked" {
			t.Fatalf("a role that holds more than the caller: %v", err)
		}
		// A caller who holds every key does both.
		if _, err := a.auth.UpdateUser(ctx, *root, authz.SubjectOf(true, nil), "", admB, auth.UserPatch{Name: &name}); err != nil {
			t.Fatal(err)
		}
	})
}

// A secret of the organisation is its service's to whoever manages that service: the password of its mail sender
// goes with tenant.mail.manage (the administrator's alone), not with changing settings.
func TestAManagerOfSettingsDoesNotChangeTheMailSendersPassword(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := managerFx(t, a)
		path := "/api/admin/tenants/" + f.tenB + "/secrets/mail.password"
		f.memB.do("PUT", path, map[string]any{"value": "other"}).want(t, 403, "forbidden")
		f.memB.do("DELETE", path, nil).want(t, 403, "forbidden")
		if r := f.admB.do("PUT", path, map[string]any{"value": "theirs"}); r.code == 403 && r.body["code"] == "forbidden" {
			t.Fatalf("the administrator is refused: %s", r.raw)
		}
	})
}
