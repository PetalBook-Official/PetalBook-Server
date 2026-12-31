package settings_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The default organisation (the server's own) has no settings layer: it follows the site. Every setting reads as the
// site's own value there (registration.mode, whose value for an organisation without a rule is its own default, too),
// and every write of an organisation's layer for it (its own value, the site's rule for it, a plan, billing) is refused
// with default_follows_site.
func TestTheDefaultOrganisationFollowsTheSite(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, _ := withClock(t, st)
		// The site's own values, away from the defaults: the paths that read the site's for the default organisation
		// (the welcome template, an administrator's view of a person, appointing a group's administrators) and the
		// registration mode.
		for key, v := range map[string]any{
			settings.RegistrationMode:    settings.RegClosed,
			settings.GroupsAdminsAppoint: true,
			settings.AdminViewAsApproval: true,
			settings.AdminViewAsNotify:   settings.ViewAsBefore,
			settings.WelcomeSpace:        "6WELCOME01",
		} {
			if _, err := s.SetSite(ctx, key, settings.Change{HasValue: true, Value: v}); err != nil {
				t.Fatalf("%s: %v", key, err)
			}
		}
		site, err := s.For(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		home, err := s.For(ctx, store.DefaultTenantID)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range s.Defs() {
			if !reflect.DeepEqual(home[d.Key].Value, site[d.Key].Value) {
				t.Errorf("%s: the default organisation has %v, the site %v", d.Key, home[d.Key].Value, site[d.Key].Value)
			}
			if home[d.Key].Tenant != nil {
				t.Errorf("%s: the default organisation shows a layer of its own: %+v", d.Key, home[d.Key].Tenant)
			}
		}
		if v1, _ := s.Version(ctx, ""); func() string { v2, _ := s.Version(ctx, store.DefaultTenantID); return v2 }() != v1 {
			t.Error("the default organisation's settings have a version of their own")
		}

		refused := func(what string, err error) {
			t.Helper()
			var se *settings.Error
			if !errors.As(err, &se) || se.Code != settings.CodeDefaultFollowsSite {
				t.Errorf("%s: %v", what, err)
			}
		}
		_, err = s.SetTenantResult(ctx, store.DefaultTenantID, settings.QuotaSpaces, settings.Change{HasValue: true, Value: int64(3), Site: true})
		refused("its own value", err)
		_, err = s.SetTenantResult(ctx, store.DefaultTenantID, settings.QuotaSpaces, settings.Change{HasSiteRule: true, SiteRule: &settings.Rule{Value: int64(3)}, Site: true})
		refused("the site's rule for it", err)
		_, err = s.SetTenantResult(ctx, store.DefaultTenantID, settings.FeatureAdminView, settings.Change{HasSiteLock: true, SiteLock: true, Value: false, Site: true})
		refused("the site's lock for it", err)
		_, err = s.TenantSwitchesOff(ctx, store.DefaultTenantID, settings.FeatureAdminView, settings.Change{HasSiteLock: true, SiteLock: true, Value: false, Site: true})
		refused("the preview of a lock for it", err)
		if err := store.InsertPlan(ctx, st.Q(), store.Plan{ID: "P1", Slug: "team", Name: "Team"}); err != nil {
			t.Fatal(err)
		}
		_, err = s.SetTenantPlan(ctx, store.DefaultTenantID, "P1")
		refused("a plan", err)
		_, err = s.SetTenantPlan(ctx, store.DefaultTenantID, "")
		refused("no plan", err)
		_, err = s.SetBilling(ctx, store.DefaultTenantID, "billing", map[string]*settings.Rule{settings.QuotaSpaces: {Value: int64(3)}})
		refused("billing", err)

		// An organisation is not affected.
		if err := st.CreateTenant(ctx, store.Tenant{ID: "T000000009", Slug: "other", Name: "Other", Created: time.Now(), Updated: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetTenantResult(ctx, "T000000009", settings.QuotaSpaces, settings.Change{HasValue: true, Value: int64(3), Site: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetTenantPlan(ctx, "T000000009", "P1"); err != nil {
			t.Fatal(err)
		}
	})
}

// Rows of the default organisation's layer that were stored before it followed the site (the schema does not refuse
// them) are ignored everywhere: its values are the site's, and they make no feature possible that the site rules out.
func TestStrayRowsOfTheDefaultOrganisationAreIgnored(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, _ := withClock(t, st)
		q := st.Q()
		at := time.Now()
		for _, r := range []store.LayeredRow{
			{Layer: store.LayeredTenant, Key: settings.RegistrationMode, Value: `"open"`},
			{Layer: store.LayeredTenant, Key: settings.GroupsAdminsAppoint, Value: `true`},
			{Layer: store.LayeredSite, Key: settings.QuotaSpaces, Value: `9`, Lower: `{"mode":"lock"}`},
			{Layer: store.LayeredSite, Key: settings.ThirdPartyAccess, Value: `"write"`, Lower: `{"mode":"lock"}`},
		} {
			r.LayerID, r.Source, r.Updated = store.DefaultTenantID, store.SourceManual, at
			if err := store.PutLayered(ctx, q, r); err != nil {
				t.Fatal(err)
			}
		}
		// A plan given to it before, with a rule.
		if err := store.InsertPlan(ctx, q, store.Plan{ID: "P1", Slug: "team", Name: "Team"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPlanRules(ctx, "P1", "U1", map[string]*settings.Rule{settings.QuotaPages: {Value: int64(5), Lower: &settings.Lower{Mode: settings.Lock}}}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTenantPlan(ctx, q, store.DefaultTenantID, "P1"); err != nil {
			t.Fatal(err)
		}
		if err := st.TenantStateReload(ctx); err != nil {
			t.Fatal(err)
		}
		// The site rules MCP out for everyone; the stray rule would have turned it on for the default organisation.
		siteMCP(t, s, "off", offOnly)
		if _, err := s.SetSite(ctx, settings.RegistrationMode, settings.Change{HasValue: true, Value: settings.RegClosed}); err != nil {
			t.Fatal(err)
		}
		site, err := s.For(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		home, err := s.For(ctx, store.DefaultTenantID)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{settings.RegistrationMode, settings.GroupsAdminsAppoint, settings.QuotaSpaces, settings.QuotaPages, settings.ThirdPartyAccess} {
			if !reflect.DeepEqual(home[k].Value, site[k].Value) || home[k].Tenant != nil {
				t.Errorf("%s: the default organisation has %v (%+v), the site %v", k, home[k].Value, home[k].Tenant, site[k].Value)
			}
		}
		if mayBeOn(t, s) {
			t.Error("a stray rule of the default organisation made MCP possible")
		}
		// Its stray plan has no tenant, and the plan can be deleted.
		if n := s.PlanTenants()["P1"]; n != 0 || len(s.TenantsOfPlan("P1")) != 0 {
			t.Errorf("the plan counts the default organisation: %d %v", n, s.TenantsOfPlan("P1"))
		}
		if err := store.DeletePlan(ctx, q, "P1"); err != nil {
			t.Fatalf("deleting the plan: %v", err)
		}
		if err := st.TenantStateReload(ctx); err != nil {
			t.Fatal(err)
		}
		if ref, _ := st.TenantRefOf(store.DefaultTenantID); ref.PlanID != "" {
			t.Errorf("the default organisation still has plan %q", ref.PlanID)
		}
		// Its stray value is no organisation's value the site's new rule overrides.
		if n, err := s.SetSite(ctx, settings.GroupsAdminsAppoint, settings.Change{HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil || n != 0 {
			t.Errorf("affected: %d, %v", n, err)
		}
	})
}
