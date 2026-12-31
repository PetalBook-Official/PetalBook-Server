package settings_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func mayBeOn(t *testing.T, s *settings.Service) bool {
	t.Helper()
	on, err := s.MayBeOn(ctx, settings.ThirdPartyAccess)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

func siteMCP(t *testing.T, s *settings.Service, v string, l *settings.Lower) {
	t.Helper()
	if _, err := s.SetSite(ctx, settings.ThirdPartyAccess, settings.Change{HasValue: true, Value: v, HasLower: true, Lower: l}); err != nil {
		t.Fatal(err)
	}
}

func mcpRule(t *testing.T, s *settings.Service, r *settings.Rule) {
	t.Helper()
	if err := s.SetTenant(ctx, ten, settings.ThirdPartyAccess, settings.Change{Site: true, HasSiteRule: true, SiteRule: r, By: "U1"}); err != nil {
		t.Fatal(err)
	}
}

var offOnly = &settings.Lower{Mode: settings.Restrict, Options: []any{"off"}}

// MayBeOn is true while some tenant can have the feature on: the site's value,
// off but allowed, or a rule (the site's for one tenant, or a plan's) that
// gives it or lets the tenant switch it on. The site's lock over everyone
// beats every rule.
func TestMayBeOnFollowsTheSiteAndEveryRule(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		s, c := withClock(t, st)
		if !mayBeOn(t, s) {
			t.Fatal("on by default")
		}
		siteMCP(t, s, "off", lower(settings.Allow))
		if !mayBeOn(t, s) {
			t.Fatal("off but allowed")
		}
		siteMCP(t, s, "off", lower(settings.Lock))
		if mayBeOn(t, s) {
			t.Fatal("off and locked")
		}
		siteMCP(t, s, "off", offOnly)
		if mayBeOn(t, s) {
			t.Fatal("off and restricted to off")
		}

		// A site rule for one tenant: on and locked, then off but the tenant may switch it on.
		mcpRule(t, s, &settings.Rule{Value: "write", Lower: lower(settings.Lock)})
		if !mayBeOn(t, s) {
			t.Fatal("a rule turns it on for a tenant")
		}
		mcpRule(t, s, &settings.Rule{Value: "off", Lower: lower(settings.Allow)})
		if !mayBeOn(t, s) {
			t.Fatal("a rule lets a tenant switch it on")
		}
		mcpRule(t, s, &settings.Rule{Value: "off", Lower: lower(settings.Lock)})
		if mayBeOn(t, s) {
			t.Fatal("a rule that keeps it off")
		}
		mcpRule(t, s, &settings.Rule{Value: "write", Lower: lower(settings.Lock)})
		mcpRule(t, s, nil)
		if mayBeOn(t, s) {
			t.Fatal("the rule removed")
		}

		// The site's lock over everyone beats a rule.
		mcpRule(t, s, &settings.Rule{Value: "write", Lower: lower(settings.Lock)})
		siteMCP(t, s, "off", lower(settings.Lock))
		if mayBeOn(t, s) {
			t.Fatal("the site's lock beats the rule")
		}
		siteMCP(t, s, "off", offOnly)
		if !mayBeOn(t, s) {
			t.Fatal("the rule is back when the lock is lifted")
		}
		mcpRule(t, s, nil)

		// A dated rule: from its start up to its end, on the clock alone.
		now := c.Now()
		mcpRule(t, s, &settings.Rule{Value: "write", Lower: lower(settings.Lock), From: now.Add(time.Hour), Until: now.Add(2 * time.Hour)})
		if mayBeOn(t, s) {
			t.Fatal("before the window")
		}
		c.advance(time.Hour)
		if !mayBeOn(t, s) {
			t.Fatal("in the window")
		}
		c.advance(time.Hour)
		if mayBeOn(t, s) {
			t.Fatal("after the window")
		}
		mcpRule(t, s, nil)

		// A plan's rule counts through the tenants that have the plan.
		if err := store.InsertPlan(ctx, st.Q(), store.Plan{ID: "P1", Slug: "team", Name: "Team"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPlanRules(ctx, "P1", "U1", map[string]*settings.Rule{settings.ThirdPartyAccess: {Value: "write", Lower: lower(settings.Lock)}}); err != nil {
			t.Fatal(err)
		}
		if mayBeOn(t, s) {
			t.Fatal("a plan nobody has")
		}
		if _, err := s.SetTenantPlan(ctx, ten, "P1"); err != nil {
			t.Fatal(err)
		}
		if !mayBeOn(t, s) {
			t.Fatal("a plan's rule turns it on for its tenant")
		}
		// A manual rule of the tenant covers the plan's.
		mcpRule(t, s, &settings.Rule{Value: "off", Lower: lower(settings.Lock)})
		if mayBeOn(t, s) {
			t.Fatal("the manual rule covers the plan's")
		}
		mcpRule(t, s, nil)
		if err := s.SetPlanRules(ctx, "P1", "U1", map[string]*settings.Rule{settings.ThirdPartyAccess: nil}); err != nil {
			t.Fatal(err)
		}
		if mayBeOn(t, s) {
			t.Fatal("the plan's rule removed")
		}
		if err := s.SetPlanRules(ctx, "P1", "U1", map[string]*settings.Rule{settings.ThirdPartyAccess: {Value: "write", Lower: lower(settings.Lock)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetTenantPlan(ctx, ten, ""); err != nil {
			t.Fatal(err)
		}
		if mayBeOn(t, s) {
			t.Fatal("the plan taken away")
		}
		// Not a feature of tenants.
		if _, err := s.MayBeOn(ctx, settings.FeatureTenancy); code(err) != settings.CodeNotFound {
			t.Fatalf("%v", err)
		}
	})
}

// A rule another process writes or removes is seen after the revision check,
// as every other setting is; warm, MayBeOn reads nothing from the database.
func TestMayBeOnSeesAnotherProcessAfterTheRevisionCheck(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a, c := withClock(t, st)
		b := settings.New(st) // another process on the same database
		b.SetClock(c.Now)
		siteMCP(t, a, "off", offOnly)
		c.advance(settings.RevCheck)
		if mayBeOn(t, b) {
			t.Fatal("off everywhere")
		}
		mcpRule(t, a, &settings.Rule{Value: "write", Lower: lower(settings.Lock)})
		if mayBeOn(t, b) {
			t.Fatal("seen before the check is due")
		}
		c.advance(settings.RevCheck)
		if !mayBeOn(t, b) {
			t.Fatal("the other process's rule")
		}
		n := settings.ComputeCounter(b)
		for range 3 {
			mayBeOn(t, b)
		}
		if n.Load() != 0 {
			t.Fatalf("warm reads computed %d times", n.Load())
		}
		mcpRule(t, a, nil)
		c.advance(settings.RevCheck)
		if mayBeOn(t, b) {
			t.Fatal("the other process removed its rule")
		}
	})
}
