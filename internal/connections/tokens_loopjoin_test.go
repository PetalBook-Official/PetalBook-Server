package connections_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The loop may find a due link while a request is already renewing it early.
// When that renewal fails, the request goes on with the present token, and the
// loop still has a retry to make.
func TestTheLoopRetriesAfterARequestsEarlyRenewalFailed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		sl := newSleeps()
		tk := e.tokens(sl.after)
		e.user("U1")
		p := e.host.issue()
		p.AccessExpires = e.clk.Now().Add(28 * 24 * time.Hour)
		if err := tk.Put(ctx, connections.Account{ProviderID: provider, UserID: "U1", Subject: "s", Login: "l"}, p); err != nil {
			t.Fatal(err)
		}
		due := e.link("U1").RenewAt
		// The access token is in its last minutes when the link comes due.
		if _, err := st.Q().Exec(ctx, `UPDATE linked_accounts SET access_expires = ?`, due.Add(3*time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(due.Sub(e.clk.Now()) + time.Second)
		asked, joined := make(chan struct{}), make(chan struct{})
		connections.SetJoinHook(tk, func() { close(joined) })
		e.host.setHook(func(c int) error {
			if c == 1 {
				close(asked)
				<-joined
			}
			return errors.New("down")
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			if _, err := tk.Token(ctx, provider, "U1"); err != nil {
				t.Error(err)
			}
		}()
		<-asked
		stop := runLoop(tk)
		defer stop()
		select {
		case <-sl.asked:
		case <-time.After(10 * time.Second):
			t.Fatal("no retry is scheduled for a link that is due")
		}
		<-done
	})
}
