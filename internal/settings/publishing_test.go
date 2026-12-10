package settings_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func TestPublishingIsOffUntilALayerOffersIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		svc := settings.Of(st)
		yes, no := true, false
		r, err := svc.PublishingRule(ctx, "", settings.PublishingSite)
		if err != nil || r.Default || r.Locked || r.OnlyOff || !r.Offered() || r.On(nil) || !r.On(&yes) || r.On(&no) {
			t.Fatalf("%+v %v", r, err)
		}
		// The site turns it on for everyone who has no value of their own.
		if _, err := svc.SetSite(ctx, settings.PublishingSite, settings.Change{HasValue: true, Value: true}); err != nil {
			t.Fatal(err)
		}
		r, _ = svc.PublishingRule(ctx, "", settings.PublishingSite)
		if !r.On(nil) || r.On(&no) {
			t.Fatalf("%+v", r)
		}
		// Locked off: nothing is offered, whatever the space says.
		if _, err := svc.SetSite(ctx, settings.PublishingSite, settings.Change{HasValue: true, Value: false, HasLower: true, Lower: &settings.Lower{Mode: settings.Lock}}); err != nil {
			t.Fatal(err)
		}
		r, _ = svc.PublishingRule(ctx, "", settings.PublishingSite)
		if r.Offered() || r.On(&yes) {
			t.Fatalf("%+v", r)
		}
		// Restricted to off: the space may not turn it on.
		if _, err := svc.SetSite(ctx, settings.PublishingSite, settings.Change{HasValue: true, Value: false, HasLower: true, Lower: &settings.Lower{Mode: settings.Restrict, Options: []any{false}}}); err != nil {
			t.Fatal(err)
		}
		r, _ = svc.PublishingRule(ctx, "", settings.PublishingSite)
		if r.Offered() || r.On(&yes) || !r.OnlyOff {
			t.Fatalf("%+v", r)
		}
		// GitHub Pages is its own setting.
		if g, _ := svc.PublishingRule(ctx, "", settings.PublishingGithubPages); !g.Offered() {
			t.Fatalf("%+v", g)
		}
	})
}
