package store_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Two people sign in on one device at the same moment: the address is one of theirs, and neither is refused.
func TestTwoRegistrationsOfOneAddressAtOnce(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx, now := context.Background(), time.Now()
		people := []string{"u1", "u2"}
		for _, u := range people {
			mkUser(t, st, u, "name-"+u, "member")
			mkSession(t, st, "s-"+u, u, now)
		}
		for i := range 40 {
			address := fmt.Sprint("https://web.push.apple.com/", i)
			var wg sync.WaitGroup
			for _, u := range people {
				wg.Go(func() {
					if err := store.SetPushTarget(ctx, st.Q(), store.PushTarget{UserID: u, SessionID: "s-" + u, Kind: store.PushWeb, Address: address, Keys: "k-" + u, Created: now}); err != nil {
						t.Errorf("%s: %v", u, err)
					}
				})
			}
			wg.Wait()
			got, err := store.GetPushTarget(ctx, st.Q(), store.PushTargetID(store.PushWeb, address))
			if err != nil {
				t.Fatal(err)
			}
			if got.SessionID != "s-"+got.UserID || got.Keys != "k-"+got.UserID {
				t.Errorf("a row of both: %+v", got)
			}
		}
	})
}
