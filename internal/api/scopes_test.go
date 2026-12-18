package api_test

import (
	"context"
	"slices"
	"testing"

	"petalbook.app/server/internal/store"
)

// scopeList is GET /api/admin/scopes as rows of "kind:id=capacity".
func scopeList(t *testing.T, c *client, hdr ...string) []string {
	t.Helper()
	var out []string
	for _, it := range c.do("GET", "/api/admin/scopes", nil, hdr...).want(t, 200, "").body["scopes"].([]any) {
		m := it.(map[string]any)
		id, _ := m["id"].(string)
		out = append(out, m["kind"].(string)+":"+id+"="+m["capacity"].(string))
	}
	return out
}

// The console's scope selector lists exactly the places the person may act in:
// the site for whoever holds the tenant keys across it, then every tenant they
// administer, by name; nothing for a person who administers nothing.
func TestTheScopeListHoldsExactlyWhatThePersonAdministers(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		eq := func(what string, got, want []string) {
			t.Helper()
			if !slices.Equal(got, want) {
				t.Errorf("%s: got %v, want %v", what, got, want)
			}
		}
		// A site administrator holds the site and the default organisation (the server's own); other tenants are
		// entered from the tenant list, not listed here.
		eq("root", scopeList(t, f.root), []string{"site:=site_admin", "tenant:" + store.DefaultTenantID + "=site_admin"})
		// A tenant's administrator holds their own tenant alone.
		eq("adm-b", scopeList(t, f.admB), []string{"tenant:" + f.tenB + "=tenant_admin"})
		eq("adm-a", scopeList(t, f.admA), []string{"tenant:" + f.tenA + "=tenant_admin"})
		// Nothing to administer: no console.
		f.memB.do("GET", "/api/admin/scopes", nil).want(t, 403, "forbidden")
		a.newClient("").do("GET", "/api/admin/scopes", nil).want(t, 401, "")

		// One person who administers several tenants, and the site.
		grantRole(t, a, "RB", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "adm-a"), "tenant.settings.read", "tenant.users.read")
		eq("adm-a with a role in B", scopeList(t, f.admA), []string{
			"tenant:" + f.tenB + "=tenant_admin", "tenant:" + f.tenA + "=tenant_admin"})
		// Holding only a narrow role in B, a site administrator acts there with the site's keys: a site_admin.
		grantRole(t, a, "RC", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "root"), "tenant.settings.read")
		eq("root with a role in B", scopeList(t, f.root), []string{"site:=site_admin", "tenant:" + store.DefaultTenantID + "=site_admin", "tenant:" + f.tenB + "=site_admin"})

		// A role that holds no settings key there lists nothing of that tenant.
		grantRole(t, a, "RD", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userA, "tenant.users.read")
		f.memA.do("GET", "/api/admin/scopes", nil).want(t, 403, "forbidden")
	})
}

// Acting in a tenant the list does not hold is refused as an unknown tenant,
// and a role in a tenant is acted on as that tenant's administrator, even for
// a site administrator who holds the key across the site too.
func TestAnotherTenantsIdInTheScopeIsRefusedAndACapacityFollowsTheList(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA := []string{scopeHeader, "tenant:" + f.tenA}
		inB := []string{scopeHeader, "tenant:" + f.tenB}
		f.admB.do("GET", "/api/users", nil, inA...).want(t, 404, "not_found")
		f.admA.do("GET", "/api/users", nil, inB...).want(t, 404, "not_found")
		// The list is a person's own route: it takes no scope and answers their own.
		f.admA.do("GET", "/api/admin/scopes", nil, inB...).want(t, 400, "invalid")
		f.admB.do("GET", "/api/users", nil, inB...).want(t, 200, "")

		// Once adm-a holds a role in B, B's scope opens.
		grantRole(t, a, "RB", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "adm-a"), "tenant.settings.read", "tenant.users.read")
		f.admA.do("GET", "/api/users", nil, inB...).want(t, 200, "")

		// A site administrator who also holds a key in B acts there as its administrator.
		grantRole(t, a, "RC", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "root"), "tenant.settings.read", "tenant.users.manage")
		f.root.do("PATCH", "/api/admin/tenants/"+f.tenB+"/members/"+f.userB, map[string]any{"role": "viewer"}, inB...).want(t, 200, "")
		a.auth.FlushAudit(context.Background())
		if rows := f.admB.audit(t, "member_changed"); len(rows) == 0 || rows[len(rows)-1]["capacity"] != "tenant_admin" {
			t.Fatalf("a role held in B is a tenant administrator's: %v", rows)
		}
		if rows := f.admB.audit(t, "tenant_console_opened"); len(rows) != 0 {
			t.Fatalf("entering a tenant one administers is no site action: %v", rows)
		}
	})
}

// Someone who is only a member of their own tenant and administers another
// one through a role gets the console for that tenant alone: the list holds
// it and nothing else, they act there and not in their own, and the list asks
// for no key in their own tenant.
func TestAMemberOfOneTenantWhoAdministersAnotherGetsItsConsole(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inA := []string{scopeHeader, "tenant:" + f.tenA}
		inB := []string{scopeHeader, "tenant:" + f.tenB}
		// Before the role: nothing to administer, no console.
		f.memA.do("GET", "/api/admin/scopes", nil).want(t, 403, "forbidden")
		f.memA.do("GET", "/api/users", nil, inB...).want(t, 404, "not_found")

		grantRole(t, a, "RB", store.RoleScopeTenant, f.tenB, store.GrantToUser, f.userA, "tenant.settings.read", "tenant.users.read")
		if got := scopeList(t, f.memA); !slices.Equal(got, []string{"tenant:" + f.tenB + "=tenant_admin"}) {
			t.Fatalf("the member's list: %v", got)
		}
		// They act in B, as its administrator, and not in A (their own).
		f.memA.do("GET", "/api/users", nil, inB...).want(t, 200, "")
		f.memA.do("GET", "/api/users", nil, inA...).want(t, 404, "not_found")
		// Without a header the console defaults to the one tenant they administer (3.7).
		f.memA.do("GET", "/api/users", nil).want(t, 200, "")
		f.memA.do("PATCH", "/api/users/"+f.userB, map[string]any{"name": "nope"}, inB...).want(t, 403, "forbidden")

		// The scopes list is a person's own route: it never takes the scope header.
		f.memA.do("GET", "/api/admin/scopes", nil, inB...).want(t, 400, "invalid")
	})
}

// The default organisation (the server's own, store.DefaultTenantID) is a scope of its own beside the whole site: a
// site administrator finds it in the list, right after the site, and in it sees the default organisation's people,
// spaces and groups only, as for any organisation. Nobody else may send its id, and nothing of another organisation
// is reached through it.
func TestTheDefaultOrganisationIsAScopeOfItsOwn(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		inD := []string{scopeHeader, "tenant:" + store.DefaultTenantID}
		// Listed for the site administrator, after the site and before the organisations they hold a role in.
		if got := scopeList(t, f.root); !slices.Equal(got, []string{"site:=site_admin", "tenant:" + store.DefaultTenantID + "=site_admin"}) {
			t.Fatalf("root: %v", got)
		}
		grantRole(t, a, "RB", store.RoleScopeTenant, f.tenB, store.GrantToUser, mustUserID(t, a, "root"), "tenant.settings.read")
		if got := scopeList(t, f.root); !slices.Equal(got, []string{"site:=site_admin", "tenant:" + store.DefaultTenantID + "=site_admin", "tenant:" + f.tenB + "=site_admin"}) {
			t.Fatalf("root with a role in B: %v", got)
		}
		// Nobody else has it listed.
		if got := scopeList(t, f.admA); !slices.Equal(got, []string{"tenant:" + f.tenA + "=tenant_admin"}) {
			t.Fatalf("adm-a: %v", got)
		}
		f.memB.do("GET", "/api/admin/scopes", nil).want(t, 403, "forbidden")

		// A person of no organisation, with a shared space and a group in the default organisation.
		plain := a.addUser("plain", pw, "member")
		spaceD := plain.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		personalD := plain.personalSpace()
		groupD := f.root.mkGroup(t, "Group D", "local")

		// The site administrator acts there: the default organisation's people, spaces and groups, and nothing else.
		users := names(t, f.root.do("GET", "/api/users", nil, inD...).want(t, 200, ""), "users", "username")
		if !slices.Contains(users, "plain") {
			t.Fatalf("users in the default organisation's scope: %v", users)
		}
		for _, other := range []string{"mem-a", "adm-a", "mem-b", "adm-b", "dual"} {
			if slices.Contains(users, other) {
				t.Fatalf("users in the default organisation's scope hold %s: %v", other, users)
			}
		}
		spaces := names(t, f.root.do("GET", "/api/admin/spaces", nil, inD...).want(t, 200, ""), "items", "id")
		if !slices.Contains(spaces, spaceD) || slices.Contains(spaces, f.spaceA) || slices.Contains(spaces, f.spaceB) || slices.Contains(spaces, personalD) {
			t.Fatalf("spaces in the default organisation's scope: %v", spaces)
		}
		groups := names(t, f.root.do("GET", "/api/admin/groups", nil, inD...).want(t, 200, ""), "items", "id")
		if !slices.Contains(groups, groupD) || slices.Contains(groups, f.groupA) || slices.Contains(groups, f.groupB) {
			t.Fatalf("groups in the default organisation's scope: %v", groups)
		}
		// Another organisation's things, by id or by ?tenant=, are not there; nor are the site's own pages.
		for _, p := range []string{
			"/api/users/" + f.userB, "/api/users/" + f.userA, "/api/admin/spaces/" + f.spaceA, "/api/admin/spaces/" + f.spaceB,
			"/api/admin/spaces/" + personalD, "/api/admin/groups/" + f.groupA, "/api/admin/groups/" + f.groupB,
			"/api/admin/spaces?tenant=" + f.tenB, "/api/admin/tenants/" + f.tenB,
		} {
			f.root.do("GET", p, nil, inD...).want(t, 404, "")
		}
		for _, p := range []string{"/api/admin/settings", "/api/admin/tenants", "/api/admin/status", "/api/admin/plans"} {
			f.root.do("GET", p, nil, inD...).want(t, 403, "forbidden")
		}
		// The whole site still lists everyone: the default organisation's people among the rest.
		all := names(t, f.root.do("GET", "/api/users", nil).want(t, 200, ""), "users", "username")
		for _, who := range []string{"plain", "mem-a", "mem-b"} {
			if !slices.Contains(all, who) {
				t.Fatalf("the site's list lacks %s: %v", who, all)
			}
		}

		// Nobody who is not its administrator may name it: an organisation's administrator, a member, a person of none.
		for _, c := range []*client{f.admA, f.admB, f.memB, plain} {
			c.do("GET", "/api/users", nil, inD...).want(t, 404, "not_found")
		}

		// Entering it is the site administrator's act, recorded on the default organisation's row.
		a.auth.FlushAudit(context.Background())
		if rows := f.root.audit(t, "tenant_console_opened"); !slices.ContainsFunc(rows, func(r map[string]any) bool {
			d, _ := r["detail"].(map[string]any)
			return d["tenant"] == store.DefaultTenantID && r["capacity"] == "site_admin"
		}) {
			t.Fatalf("tenant_console_opened: %v", rows)
		}
	})
}
