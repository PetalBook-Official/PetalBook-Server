package dailyfetch

import (
	"context"
	"errors"
	"testing"
)

// Built-in interfaces are one provider for the whole server: the site's and
// every organisation's, under different ids, count against one rate limit.
func TestInterfacesWithOneRateKeyShareOneRateLimit(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	ctx := context.Background()
	site := s.api()
	site.ID, site.RPS, site.RateKey = "provider", 1, "provider"
	other := site
	other.ID = "tenant:T:provider"
	if _, err := f.Get(ctx, site, "zh", "2026-11-23", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, other, "zh", "2026-11-23", 0); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("the provider's limit was not shared: %v", err)
	}
	if s.hits.Load() != 1 {
		t.Fatalf("%d requests", s.hits.Load())
	}
	// Without the key an interface has a limit of its own.
	own := s.api()
	own.ID, own.RPS = "own", 1
	if _, err := f.Get(ctx, own, "zh", "2026-11-23", 0); err != nil {
		t.Fatal(err)
	}
}

// A trial is limited by the trial limit of whose it is, before the gate (what it
// costs the one who tries) is asked, and one organisation's trials never use up
// another's or the site's.
func TestTrialsHaveALimitForEachKeyAndAskTheGateAfter(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	ctx := context.Background()
	asked := 0
	a := s.api()
	a.TrialKey = "T"
	a.Gate = func(context.Context) bool { asked++; return true }
	for i := 0; i < 2; i++ {
		if _, err := f.Probe(ctx, a, "en", "2026-11-23"); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if _, err := f.Probe(ctx, a, "en", "2026-11-23"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("%v", err)
	}
	if asked != 2 {
		t.Fatalf("a trial that was turned away was charged: %d", asked)
	}
	// The site's, and another organisation's, are their own.
	site := s.api()
	if _, err := f.Probe(ctx, site, "en", "2026-11-23"); err != nil {
		t.Fatalf("the site's trial: %v", err)
	}
	b := a
	b.TrialKey = "U"
	if _, err := f.Probe(ctx, b, "en", "2026-11-23"); err != nil {
		t.Fatalf("another organisation's trial: %v", err)
	}
	// A gate that refuses refuses the trial.
	b.Gate = func(context.Context) bool { return false }
	if _, err := f.Probe(ctx, b, "en", "2026-11-23"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("%v", err)
	}
}
