package auth

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Two requests that lift one hold (the second sees a stale cache, still held)
// run the sign-in steps once.
func TestReleaseHeldRunsTheSignInStepsOnceForOneSession(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: "u1", Username: "tang", Name: "tang", Role: "member", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		now := time.UnixMilli(time.Now().UnixMilli()).UTC()
		if err := store.InsertSession(ctx, st.Q(), store.Session{ID: "s1", UserID: "u1", Created: now, LastUsed: now, Held: true}); err != nil {
			t.Fatal(err)
		}
		calls := 0
		s := &Service{st: st, sessions: map[string]*cachedSession{"s1": {held: true}}}
		s.OnSignIn(func(context.Context, string) { calls++ })
		p := &Principal{User: store.User{ID: "u1"}, SessionID: "s1", Held: true}
		for i := 0; i < 2; i++ {
			// The cache says held each time, as a request that read it before the other lifted it.
			s.sessions["s1"].held = true
			if err := s.releaseHeld(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		if calls != 1 {
			t.Fatalf("the sign-in steps ran %d times", calls)
		}
	})
}
