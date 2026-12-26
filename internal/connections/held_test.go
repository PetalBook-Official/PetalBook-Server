package connections_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// On a restored site that is held, a link that came with the backup is used to the end of
// its access token and never renewed: a renewal would end the link of the server the backup
// was made from. A link made since is this server's own, and the release ends the rule.
func TestAHeldSiteDoesNotRenewTheLinksOfTheBackup(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newEnv(t, st)
		e.user("U1")
		e.user("U2")
		p := e.connect(e.tokens(nil), "U1")
		e.clk.Advance(time.Minute)
		if err := st.StartHold(ctx, store.Hold{Since: e.clk.Now(), Backup: e.clk.Now()}); err != nil {
			t.Fatal(err)
		}
		tk := e.tokens(nil)
		e.clk.Advance(time.Minute)
		e.connect(tk, "U2")
		e.host.setHook(func(call int) error {
			if _, held := st.Held(); held && e.clk.Now().After(p.AccessExpires.Add(time.Hour)) {
				t.Errorf("call %d: a refresh token of the backup was spent", call)
			}
			return nil
		})

		e.clk.Advance(p.AccessExpires.Sub(e.clk.Now()) - 2*time.Minute) // due, and still good
		if got, err := tk.Token(ctx, provider, "U1"); err != nil || got != p.Access {
			t.Errorf("a token that is still good: %q %v", got, err)
		}
		if n := e.host.Calls(); n != 0 {
			t.Fatalf("%d renewals", n)
		}
		e.clk.Advance(5 * time.Minute)
		_, err := tk.Token(ctx, provider, "U1")
		var ce *connections.Error
		if !errors.Is(err, connections.ErrHeld) || !errors.As(err, &ce) || ce.Code != connections.CodeUnavailable || ce.Msg == "" {
			t.Errorf("an ended token: %v", err)
		}
		if n := e.host.Calls(); n != 0 {
			t.Fatalf("%d renewals", n)
		}
		if e.link("U1").State != store.LinkOK || e.notes("U1") != 0 {
			t.Error("the link was given up, or its person told")
		}
		if _, err := tk.Token(ctx, provider, "U2"); err != nil || e.host.Calls() != 1 {
			t.Errorf("the link made after the restore: %v, %d renewals", err, e.host.Calls())
		}
		if _, err := st.ReleaseHold(ctx, false, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if got, err := tk.Token(ctx, provider, "U1"); err != nil || got == p.Access {
			t.Errorf("after the release: %q %v", got, err)
		}
	})
}
