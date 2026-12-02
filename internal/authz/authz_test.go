package authz_test

import (
	"context"
	"slices"
	"testing"

	"petalbook.app/server/internal/authz"
	"petalbook.app/server/internal/perm"
)

func TestRegisterRefusesADuplicateAndAWrongScope(t *testing.T) {
	for name, f := range map[string]func(){
		"duplicate":   func() { authz.Register("tenant.users.read", authz.ScopeTenant, "", "again") },
		"wrong scope": func() { authz.Register("site.something", authz.ScopeTenant, "", "x") },
		"no desc":     func() { authz.Register("site.nothing", authz.ScopeSite, "", "") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

func TestASetIsCheckedByItsBits(t *testing.T) {
	s := authz.Of(authz.TenantUsersRead, authz.SpaceManage)
	if !s.Has(authz.TenantUsersRead) || !s.Has(authz.SpaceManage) || s.Has(authz.TenantUsersDelete) || s.Has(0) {
		t.Fatal(s)
	}
	if got := s.Names(); !slices.Equal(got, []string{"tenant.users.read", "space.manage"}) {
		t.Fatal(got)
	}
	if k, ok := authz.Lookup("tenant.users.read"); !ok || k != authz.TenantUsersRead {
		t.Fatal(k, ok)
	}
}

func TestBuiltInRoles(t *testing.T) {
	site := authz.SubjectOf(true, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	ten := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	mem := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}})
	none := authz.SubjectOf(false, nil)
	for _, in := range authz.All() {
		k, _ := authz.Lookup(in.Name)
		switch in.Scope {
		case authz.ScopeSite:
			if !site.Can(k, "") || ten.Can(k, "A") || mem.Can(k, "A") {
				t.Errorf("%s", in.Name)
			}
		case authz.ScopeTenant:
			// A site administrator holds every tenant key in every tenant; a
			// tenant's administrator in their own only.
			if !site.Can(k, "A") || !site.Can(k, "B") || !ten.Can(k, "A") || ten.Can(k, "B") {
				t.Errorf("%s", in.Name)
			}
		case authz.ScopeSpace:
			// Nobody holds a space key outside a space: admin keys never reach content.
			if site.Can(k, "A") || ten.Can(k, "A") || mem.Can(k, "A") {
				t.Errorf("%s is held outside a space", in.Name)
			}
		}
		if none.Can(k, "A") {
			t.Errorf("no role holds %s", in.Name)
		}
	}
	if got := mem.In("A").Names(); !slices.Equal(got, []string{"tenant.spaces.create"}) {
		t.Fatal(got)
	}
	if !ten.Can(authz.TenantSpacesTakeover, "A") {
		t.Fatal("a tenant administrator may take over a space explicitly")
	}
	if v, _ := authz.RoleSet(authz.RoleViewer); v.Has(authz.TenantSpacesCreate) {
		t.Fatal("a viewer creates no spaces")
	}
}

type featuresOff map[string]bool

func (c featuresOff) On(_ context.Context, _, feature string) bool { return !c[feature] }

func TestDecideAsksTheFeatureFirstAndASiteAdministratorIsNotBound(t *testing.T) {
	off := featuresOff{"features.adminView": true}
	site := authz.SubjectOf(true, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	ten := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	mem := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}})
	if d := authz.Decide(context.Background(), ten, authz.TenantDataView, "A", off); d != authz.FeatureOff {
		t.Fatal(d)
	}
	if d := authz.Decide(context.Background(), mem, authz.TenantDataView, "A", off); d != authz.FeatureOff {
		t.Fatal(d)
	}
	if d := authz.Decide(context.Background(), site, authz.TenantDataView, "A", off); d != authz.Allowed {
		t.Fatal(d)
	}
	if d := authz.Decide(context.Background(), ten, authz.TenantDataView, "A", nil); d != authz.Allowed {
		t.Fatal(d)
	}
	if d := authz.Decide(context.Background(), mem, authz.TenantUsersRead, "A", nil); d != authz.Denied {
		t.Fatal(d)
	}
	if d := authz.Decide(context.Background(), ten, authz.SiteSettingsManage, "A", nil); d != authz.Denied {
		t.Fatal(d)
	}
}

func TestEverySpacePermissionHasAKey(t *testing.T) {
	for _, p := range []perm.Perm{perm.Read, perm.Write, perm.Members, perm.Manage} {
		if authz.SpaceKey(p).Scope() != authz.ScopeSpace {
			t.Fatal(p)
		}
	}
}

func TestRegisteringAfterTheRolesWereBuiltPanics(t *testing.T) {
	authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}})
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	authz.Register("site.late", authz.ScopeSite, "", "late")
}

func TestSetOfReportsTheNamesItDoesNotKnow(t *testing.T) {
	s, unknown := authz.SetOf([]string{"tenant.people.read", "tenant.gone", "site.status.read"})
	if s != authz.Of(authz.SiteStatusRead) || !slices.Equal(unknown, []string{"tenant.people.read", "tenant.gone"}) {
		t.Fatal(s.Names(), unknown)
	}
}

// The content of personal spaces is the built-in site administrator's alone: no
// stored role can hold it, whatever it lists.
func TestPersonalContentIsNotGrantable(t *testing.T) {
	if authz.SiteSpacesPersonalContent.Grantable() || !authz.SiteSpacesPersonalMeta.Grantable() || !authz.TenantUsersRead.Grantable() {
		t.Fatal("grantable marks")
	}
	if !authz.SubjectOf(true, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}}).Can(authz.SiteSpacesPersonalContent, "") {
		t.Fatal("the site administrator holds it")
	}
	got := authz.Subject{}.WithGrants([]authz.Grant{{Scope: authz.ScopeSite, Keys: authz.Of(authz.SiteSpacesPersonalContent, authz.SiteSpacesPersonalMeta)}})
	if got.Can(authz.SiteSpacesPersonalContent, "") || !got.Can(authz.SiteSpacesPersonalMeta, "") {
		t.Fatal(got)
	}
}

func TestCustomGrantsKeepToTheirScope(t *testing.T) {
	// A role is held in a tenant the person stands in (they are in B, as a member, too).
	mem := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}, {Tenant: "B", Role: "member", State: authz.MemberActive}})
	got := mem.WithGrants([]authz.Grant{
		// A tenant role naming a site key and a space key: only its tenant key counts.
		{Scope: authz.ScopeTenant, Tenant: "A", Keys: authz.Of(authz.TenantAuditRead, authz.SiteSettingsManage, authz.SpaceManage)},
		// A tenant role held nowhere adds nothing.
		{Scope: authz.ScopeTenant, Keys: authz.Of(authz.TenantUsersDelete)},
		// A site role across the site.
		{Scope: authz.ScopeSite, Keys: authz.Of(authz.SiteStatusRead, authz.TenantUsageRead, authz.SpaceRead)},
		// A site role held in one tenant: its tenant keys there only.
		{Scope: authz.ScopeSite, Tenant: "B", Keys: authz.Of(authz.SiteMailManage, authz.TenantTokensRead)},
		// A space role is the space level's.
		{Scope: authz.ScopeSpace, Tenant: "A", Keys: authz.Of(authz.TenantGroupsRead)},
	})
	if !got.Can(authz.TenantAuditRead, "A") || got.Can(authz.TenantAuditRead, "B") || got.Can(authz.SiteSettingsManage, "") ||
		got.Can(authz.TenantUsersDelete, "A") || got.Can(authz.TenantGroupsRead, "A") {
		t.Fatal(got)
	}
	if !got.Can(authz.SiteStatusRead, "") || !got.SiteWide(authz.TenantUsageRead) || !got.Can(authz.TenantUsageRead, "C") || got.Site.Has(authz.SpaceRead) {
		t.Fatal(got)
	}
	if !got.Can(authz.TenantTokensRead, "B") || got.Can(authz.TenantTokensRead, "A") || got.Can(authz.SiteMailManage, "") {
		t.Fatal(got)
	}
	if !got.Can(authz.TenantSpacesCreate, "A") {
		t.Fatal("the built-in role is kept")
	}
	if mem.Can(authz.TenantAuditRead, "A") {
		t.Fatal("the subject granted to was changed")
	}
}

// NarrowTo is a subject cut to one tenant's keys there: never more than it
// held, and no site key, so a site administrator in a tenant's scope holds
// exactly what that tenant's administrator does, and features bind them.
func TestNarrowToKeepsOnlyTheTenantKeysHeldThere(t *testing.T) {
	site := authz.SubjectOf(true, []authz.Membership{{Tenant: "t0", Role: "admin", State: authz.MemberActive}})
	tenantAdmin, _ := authz.RoleSet(authz.RoleTenantAdmin)
	n := site.NarrowTo("t1")
	if !n.In("t1").Has(authz.TenantUsersRead) || n.In("t1") != tenantAdmin {
		t.Fatalf("a site administrator narrowed to t1 holds %v there, want the tenant administrator's keys", n.In("t1").Names())
	}
	if n.Can(authz.SiteTenantsManage, "t1") || n.SiteWide(authz.TenantUsersRead) || n.Can(authz.SiteSpacesPersonalMeta, "") {
		t.Fatal("a narrowed subject keeps a site key or a key across the site")
	}
	if n.Can(authz.TenantUsersRead, "t0") || n.Can(authz.TenantUsersRead, "t2") {
		t.Fatal("a narrowed subject holds keys in another tenant")
	}
	// It never widens: a tenant administrator of t0 narrowed to t1 holds nothing.
	if got := authz.SubjectOf(false, []authz.Membership{{Tenant: "t0", Role: "admin", State: authz.MemberActive}}).NarrowTo("t1").In("t1"); !got.Empty() {
		t.Fatalf("narrowing widened: %v", got.Names())
	}
	member := authz.SubjectOf(false, []authz.Membership{{Tenant: "t0", Role: "member", State: authz.MemberActive}})
	if got := member.NarrowTo("t0").In("t0"); got != member.In("t0") {
		t.Fatalf("a member narrowed to their own tenant holds %v, want %v", got.Names(), member.In("t0").Names())
	}
	// Features bind a narrowed site administrator.
	off := offFeatures{}
	if d := authz.Decide(context.Background(), n, authz.TenantDataView, "t1", off); d != authz.FeatureOff {
		t.Fatalf("a narrowed site administrator was not bound by the tenant's feature: %v", d)
	}
}

type offFeatures struct{}

func (offFeatures) On(context.Context, string, string) bool { return false }

func TestSubjectOfHoldsARolePerTenant(t *testing.T) {
	s := authz.SubjectOf(false, []authz.Membership{
		{Tenant: "A", Role: "admin", State: authz.MemberActive},
		{Tenant: "B", Role: "member", State: authz.MemberActive},
		{Tenant: "C", Role: "viewer", State: authz.MemberActive},
		{Tenant: "D", Role: "admin", State: authz.MemberSuspended, Emergency: true},
	})
	if !s.Can(authz.TenantUsersRead, "A") || s.Can(authz.TenantUsersRead, "B") || s.Can(authz.TenantUsersRead, "C") {
		t.Fatal("the administrator of A reads A's people, and nobody else's")
	}
	if !s.Can(authz.TenantSpacesCreate, "B") || s.Can(authz.TenantSpacesCreate, "C") {
		t.Fatal("a member creates spaces, a viewer does not")
	}
	// A suspended membership holds nothing, and stays in Members.
	if s.Can(authz.TenantUsersRead, "D") || !s.In("D").Empty() {
		t.Fatal("a suspended membership holds nothing")
	}
	if m := s.Members["D"]; m.Role != "admin" || m.State != authz.MemberSuspended || !m.Emergency {
		t.Fatalf("%+v", m)
	}
	// Being an administrator of A gives nothing in a tenant the person is not in.
	if s.Can(authz.TenantUsersRead, "Z") || s.Active("Z") || !s.Active("A") || s.Active("D") {
		t.Fatal("standing is the active memberships")
	}
	// A site administrator holds the site keys; the site flag alone is a subject.
	site := authz.SubjectOf(true, nil)
	if !site.Can(authz.TenantUsersRead, "Z") || !site.Can(authz.SiteSettingsManage, "") {
		t.Fatal("a site administrator holds every key")
	}
	if got := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "nonsense", State: authz.MemberActive}}); !got.In("A").Empty() {
		t.Fatal("a role this build does not know holds nothing")
	}
}

func TestNarrowedSubjectStandsInItsTenant(t *testing.T) {
	site := authz.SubjectOf(true, nil)
	n := site.NarrowTo("A")
	if !n.Active("A") || n.Active("B") || !n.Can(authz.TenantUsersRead, "A") || n.Can(authz.TenantUsersRead, "B") {
		t.Fatal("narrowed to A")
	}
}

func TestGrantsAndNarrowingNeverMakeAStandingUp(t *testing.T) {
	s := authz.SubjectOf(false, []authz.Membership{
		{Tenant: "A", Role: "member", State: authz.MemberActive},
		{Tenant: "B", Role: "member", State: authz.MemberSuspended},
	})
	keys := authz.Of(authz.TenantUsersRead)
	s = s.WithGrants([]authz.Grant{{Scope: authz.ScopeTenant, Keys: keys, Tenant: "A"}, {Scope: authz.ScopeTenant, Keys: keys, Tenant: "B"}, {Scope: authz.ScopeTenant, Keys: keys, Tenant: "C"}})
	if !s.Can(authz.TenantUsersRead, "A") || s.Can(authz.TenantUsersRead, "B") || s.Can(authz.TenantUsersRead, "C") {
		t.Fatal("a role is held where the person stands")
	}
	if n := s.NarrowTo("B"); n.Active("B") || n.Can(authz.TenantUsersRead, "B") || n.Members["B"].State != authz.MemberSuspended {
		t.Fatalf("narrowing keeps the real membership: %+v", n.Members)
	}
	if n := s.NarrowTo("C"); n.Active("C") || !n.In("C").Empty() {
		t.Fatalf("no membership, no standing: %+v", n.Members)
	}
}

// Covers is the one rule of "nobody gives more than they hold": every key asked for is held in the tenant, a site
// key in every tenant.
func TestSubjectCovers(t *testing.T) {
	t.Parallel()
	manager := authz.Subject{Tenant: map[string]authz.Set{"A": authz.Of(authz.TenantUsersManage, authz.TenantAuditRead)}}
	if !manager.Covers("A", authz.Of(authz.TenantAuditRead)) || !manager.Covers("A", authz.Set{}) {
		t.Fatal("a caller does not cover what they hold, or nothing")
	}
	if manager.Covers("A", authz.Of(authz.TenantAuditRead, authz.TenantUsersDelete)) {
		t.Fatal("a caller covers a key they lack")
	}
	if manager.Covers("B", authz.Of(authz.TenantAuditRead)) {
		t.Fatal("a key held in one tenant covers another")
	}
	site := authz.Subject{Site: authz.Of(authz.TenantAuditRead)}
	if !site.Covers("B", authz.Of(authz.TenantAuditRead)) {
		t.Fatal("a key held across the site is not held in a tenant")
	}
	// The built-in roles: an administrator covers everyone's, a member does not cover an administrator's.
	admin := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	member := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}})
	for _, r := range []string{"admin", "member", "viewer"} {
		if !admin.CoversRole("A", r) {
			t.Errorf("an administrator does not cover %s", r)
		}
	}
	if member.CoversRole("A", "admin") || !member.CoversRole("A", "member") || !member.CoversRole("A", "viewer") {
		t.Fatal("a member covers the wrong roles")
	}
	if !member.CoversRole("A", "robot") {
		t.Fatal("a name that is no role holds nothing")
	}
}

// BeyondMember says whether the subject holds a key of the tenant that the member role does not.
func TestSubjectBeyondMember(t *testing.T) {
	t.Parallel()
	member := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "member", State: authz.MemberActive}})
	if member.BeyondMember("A") {
		t.Fatal("a plain member holds beyond a member")
	}
	viewer := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "viewer", State: authz.MemberActive}})
	if viewer.BeyondMember("A") {
		t.Fatal("a viewer holds beyond a member")
	}
	with := member.WithGrants([]authz.Grant{{Scope: authz.ScopeTenant, Tenant: "A", Keys: authz.Of(authz.TenantAuditRead)}})
	if !with.BeyondMember("A") || with.BeyondMember("B") {
		t.Fatal("a member with a role holds beyond a member in its tenant only")
	}
	admin := authz.SubjectOf(false, []authz.Membership{{Tenant: "A", Role: "admin", State: authz.MemberActive}})
	if !admin.BeyondMember("A") {
		t.Fatal("an administrator holds beyond a member")
	}
}

// tenant.roles.manage is built-in only: the administrator holds it, no custom role may.
func TestRolesManageIsBuiltInOnly(t *testing.T) {
	t.Parallel()
	if authz.TenantRolesManage.Grantable() || authz.GrantableKeys().Has(authz.TenantRolesManage) {
		t.Fatal("a custom role may hold tenant.roles.manage")
	}
	admin, _ := authz.RoleSet(authz.RoleTenantAdmin)
	if !admin.Has(authz.TenantRolesManage) {
		t.Fatal("the administrator does not hold tenant.roles.manage")
	}
	if authz.TenantRolesManage.Feature() != "features.customRoles" {
		t.Fatalf("its capability is %q", authz.TenantRolesManage.Feature())
	}
	got := authz.Subject{Tenant: map[string]authz.Set{"A": {}}, Members: map[string]authz.Member{"A": {Role: "member", State: authz.MemberActive}}}.
		WithGrants([]authz.Grant{{Scope: authz.ScopeTenant, Tenant: "A", Keys: authz.Of(authz.TenantRolesManage)}})
	if got.Can(authz.TenantRolesManage, "A") {
		t.Fatal("the subject builder lets a role hold tenant.roles.manage")
	}
}

// The keys that decide who signs in to an organisation, and as whom, are built-in only: its sign-in providers (who
// answers for an identity), its mail sender (who carries the links and codes) and its domains (whose addresses are
// its own). A custom role that held one could sign in as an administrator.
func TestTheKeysOfSigningInAreBuiltInOnly(t *testing.T) {
	t.Parallel()
	admin, _ := authz.RoleSet(authz.RoleTenantAdmin)
	for _, k := range []authz.Key{authz.TenantSigninManage, authz.TenantMailManage, authz.TenantDomainsManage} {
		if k.Grantable() || authz.GrantableKeys().Has(k) {
			t.Errorf("a custom role may hold %s", k)
		}
		if !admin.Has(k) {
			t.Errorf("the administrator does not hold %s", k)
		}
		got := authz.Subject{Tenant: map[string]authz.Set{"A": {}}, Members: map[string]authz.Member{"A": {Role: "member", State: authz.MemberActive}}}.
			WithGrants([]authz.Grant{{Scope: authz.ScopeTenant, Tenant: "A", Keys: authz.Of(k)}})
		if got.Can(k, "A") {
			t.Errorf("the subject builder lets a role hold %s", k)
		}
	}
}
