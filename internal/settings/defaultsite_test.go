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
// with default_follows_site. The schema holds no row of such a layer and no plan for it.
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

		// The schema holds none of it.
		now := time.Now().UnixMilli()
		for _, layer := range []string{store.LayeredTenant, store.LayeredSite} {
			if err := store.PutLayered(ctx, st.Q(), store.LayeredRow{Layer: layer, LayerID: store.DefaultTenantID, Key: settings.QuotaSpaces,
				Source: store.SourceManual, Value: "3", Updated: time.UnixMilli(now)}); err == nil {
				t.Errorf("a row of layer %s for the default organisation was stored", layer)
			}
		}
		if err := store.SetTenantPlan(ctx, st.Q(), store.DefaultTenantID, "P1"); err == nil {
			t.Error("a plan was stored for the default organisation")
		}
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
