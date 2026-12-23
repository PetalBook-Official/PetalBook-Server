package connections_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A host that cannot be asked for an early renewal does not fail a call while
// the token is still good.
func TestAFailedEarlyRenewalUsesTheTokenStillGood(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		tk := e.tokens(nil)
		e.user("U1")
		p := e.connect(tk, "U1")
		e.host.setHook(func(int) error { return errors.New("the host is down") })
		e.clk.Advance(57 * time.Minute)
		if got, err := tk.Token(ctx, provider, "U1"); err != nil || got != p.Access {
			t.Fatalf("%q %v", got, err)
		}
		e.clk.Advance(4 * time.Minute)
		if _, err := tk.Token(ctx, provider, "U1"); err == nil {
			t.Fatal("an ended token was handed out")
		}
	})
}

// Renew is asked because the host refused the token: it does not answer with
// what a renewal already in flight comes back with when that is the same token.
func TestRenewDoesNotJoinARenewalThatGivesTheSameTokenBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		tk := e.tokens(nil)
		e.user("U1")
		p := e.connect(tk, "U1")
		asked, joined := make(chan struct{}), make(chan struct{})
		connections.SetJoinHook(tk, func() { close(joined) })
		e.host.setHook(func(call int) error {
			if call == 1 { // the early renewal: held until Renew waits for it, then fails
				close(asked)
				<-joined
				return errors.New("the host is down")
			}
			return nil
		})
		e.clk.Advance(57 * time.Minute)
		early := make(chan error, 1)
		go func() { _, err := tk.Token(ctx, provider, "U1"); early <- err }()
		<-asked
		got, err := tk.Renew(ctx, provider, "U1")
		if err != nil || got == p.Access || e.host.Calls() != 2 {
			t.Fatalf("%q %v, %d calls", got, err, e.host.Calls())
		}
		<-early
	})
}
