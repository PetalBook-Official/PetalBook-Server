package settings_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space's automatic cleanup is held by the layers above it: the site's and the
// tenant's defaults flow down, and a lock or a restriction bounds the space.
func TestAutoCleanupRuleFollowsTheLayersAbove(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s := setup(t, st)
		tenant := "T000000001"
		if err := st.CreateTenant(ctx, store.Tenant{ID: tenant, Slug: "org", Name: "Org", Created: time.Now(), Updated: time.Now()}); err != nil {
			t.Fatal(err)
		}
		r, err := s.AutoCleanupRule(ctx, tenant)
		if err != nil || r.Enabled || r.EnabledLocked || r.Days != 30 || r.DaysLocked || r.Max() != 365 || r.EnabledBy != "" || r.DaysBy != "" {
			t.Fatalf("default: %+v %v", r, err)
		}
		// The site's default flows down unless the tenant says otherwise.
		if _, err := s.SetSite(ctx, settings.AttachmentsAutoCleanup, settings.Change{HasValue: true, Value: true}); err != nil {
			t.Fatal(err)
		}
		if r, _ = s.AutoCleanupRule(ctx, tenant); !r.Enabled || r.EnabledLocked {
			t.Fatalf("site default on: %+v", r)
		}
		// A lock at the site, then the days restricted to at most 90.
		if _, err := s.SetSite(ctx, settings.AttachmentsAutoCleanup, settings.Change{HasLower: true, Lower: lower(settings.Lock)}); err != nil {
			t.Fatal(err)
		}
		max := int64(90)
		if _, err := s.SetSite(ctx, settings.AttachmentsAutoCleanupDays, settings.Change{HasLower: true, Lower: &settings.Lower{Mode: settings.Restrict, Max: &max}}); err != nil {
			t.Fatal(err)
		}
		r, _ = s.AutoCleanupRule(ctx, tenant)
		if !r.Enabled || !r.EnabledLocked || r.DaysLocked || r.Max() != 90 || r.EnabledBy != "site" {
			t.Fatalf("locked and restricted: %+v", r)
		}
		// The tenant's own default is read for the tenant, not for the site.
		if _, err := s.SetSite(ctx, settings.AttachmentsAutoCleanup, settings.Change{HasLower: true, Lower: lower(settings.Allow)}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetTenant(ctx, tenant, settings.AttachmentsAutoCleanupDays, settings.Change{HasValue: true, Value: int64(60)}); err != nil {
			t.Fatal(err)
		}
		if r, _ = s.AutoCleanupRule(ctx, tenant); r.Days != 60 || r.DaysBy != "tenant" || r.EnabledLocked {
			t.Fatalf("tenant days: %+v", r)
		}
	})
}
