package dailyfetch

import (
	"context"
	"errors"
	"testing"
)

// A gate refuses a request before it goes out: nothing is sent, the interface
// is unavailable, and no wait is held against it, so it is asked again at once
// when the gate opens.
func TestAGateRefusesARequestBeforeItGoesOut(t *testing.T) {
	s := newSvc(t)
	a := s.api()
	open := false
	a.Gate = func(context.Context) bool { return open }
	f, _ := fetcher(nil)
	ctx := context.Background()
	if _, err := f.Get(ctx, a, "zh", "2026-11-23", 0); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	if s.hits.Load() != 0 || f.Sent() != 0 {
		t.Fatalf("a request went out through a closed gate: %d %d", s.hits.Load(), f.Sent())
	}
	open = true
	if r, err := f.Get(ctx, a, "zh", "2026-11-23", 0); err != nil || r.Text != "item 1" {
		t.Fatalf("%+v %v", r, err)
	}
}
