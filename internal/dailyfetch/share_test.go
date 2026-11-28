package dailyfetch

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A built-in provider is one for the whole server: its limit is the provider's
// own, the site may use all of it, and the organisations together a half, each
// of them a fraction of that.

func builtinOf(s *svc, id, tenant string, rps float64) API {
	a := s.api()
	a.ID, a.Builtin, a.RPS, a.Headers = id, true, rps, nil
	if tenant != "" {
		a.RateKey, a.Tenant = id, tenant
		a.ID = "tenant:" + tenant + ":" + id
	}
	return a
}

// flood asks for many days nobody asked yet and says how many were let through.
func flood(f *Fetcher, a API) int {
	n := 0
	for day := 1; day <= 28; day++ {
		if r, err := f.Get(context.Background(), a, "zh", fmt.Sprintf("2026-11-%02d", day), 0); err == nil && !r.Stale {
			n++
		}
	}
	return n
}

func TestAnOrganisationFloodingAProviderLeavesTheSiteItsShare(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	if n := flood(f, builtinOf(s, "hitokoto", "T1", 20)); n < 1 || n > 5 {
		t.Fatalf("one organisation got %d requests of a burst of 20", n)
	}
	// What is left of the burst is the site's, and the site is not limited by a share.
	if n := flood(f, builtinOf(s, "hitokoto", "", 20)); n < 10 {
		t.Fatalf("the site got %d requests after one organisation's flood", n)
	}
}

func TestAllOrganisationsTogetherLeaveTheSiteHalf(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	total := 0
	for i := 0; i < 8; i++ {
		total += flood(f, builtinOf(s, "hitokoto", fmt.Sprintf("T%d", i), 20))
	}
	if total > 10 {
		t.Fatalf("organisations together got %d requests of a half burst of 10", total)
	}
	if n := flood(f, builtinOf(s, "hitokoto", "", 20)); n < 10 {
		t.Fatalf("the site got %d requests after the organisations' flood", n)
	}
}

func TestOneOrganisationCannotTakeAnothersShare(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	flood(f, builtinOf(s, "hitokoto", "T1", 20))
	if n := flood(f, builtinOf(s, "hitokoto", "T2", 20)); n < 1 {
		t.Fatal("another organisation was left with nothing of the organisations' share")
	}
}

// What an interface is set to ask at never changes the burst or the rate of the
// provider's bucket: an organisation's low rps does not shrink the site's burst.
func TestACallersRpsDoesNotChangeTheSharedBucket(t *testing.T) {
	s := newSvc(t)
	f, _ := fetcher(nil)
	if _, err := f.Get(context.Background(), builtinOf(s, "hitokoto", "T1", 0.01), "zh", "2026-11-01", 0); err != nil {
		t.Fatal(err)
	}
	if n := flood(f, builtinOf(s, "hitokoto", "", 20)); n < 15 {
		t.Fatalf("the site's burst was cut to %d by another's rps", n)
	}
	// And a site that sets a lower rate than the provider's has it for itself only.
	g, _ := fetcher(nil)
	if n := flood(g, builtinOf(s, "hitokoto", "", 2)); n != 2 {
		t.Fatalf("the site's own lower rate gave %d requests", n)
	}
}

// Where the burst is one, an organisation may ask only while the site has not
// asked within two refills.
func TestOrganisationsWaitWhileTheSiteAsksAProviderThatIsSlow(t *testing.T) {
	s := newSvc(t)
	f, c := fetcher(nil)
	ctx := context.Background()
	if _, err := f.Get(ctx, builtinOf(s, "animechan", "", 1.0/60), "en", "2026-11-23", 0); err != nil {
		t.Fatal(err)
	}
	t1 := builtinOf(s, "animechan", "T1", 1.0/60)
	c.add(61 * time.Second) // a token is back, and the site asked a moment ago
	if _, err := f.Get(ctx, t1, "en", "2026-11-23", 0); err == nil {
		t.Fatal("an organisation asked a slow provider while the site had just asked it")
	}
	c.add(2 * time.Minute)
	if _, err := f.Get(ctx, t1, "en", "2026-11-23", 0); err != nil {
		t.Fatalf("a quiet provider: %v", err)
	}
}
