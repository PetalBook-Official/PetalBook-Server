package connections_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Export waits for a renewal another server makes, for as long as the request
// lives, with no transaction open; and not for the lease an Export left itself.
func TestExportWaitsForARenewalAndNotForItself(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1")
		tk := e.tokens(nil)
		e.connect(tk, "U1")
		l := e.link("U1")
		until := e.clk.Now().Add(time.Minute)
		if ok, err := store.ClaimLinkRenewal(ctx, st.Q(), l.ID, l.Version, e.clk.Now(), until); err != nil || !ok {
			t.Fatal(ok, err)
		}
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if _, err := tk.Export(short, provider, "U1"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%v", err)
		}
		done := make(chan error, 1)
		go func() { _, err := tk.Export(ctx, provider, "U1"); done <- err }()
		time.Sleep(200 * time.Millisecond)
		// The database is free meanwhile, also for writers.
		if err := st.Tx(ctx, func(q store.Q) error { return store.ReleaseLinkRenewal(ctx, q, l.ID, until) }); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := tk.Export(ctx, provider, "U1"); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("it waited %v for its own lease", d)
		}
	})
}
