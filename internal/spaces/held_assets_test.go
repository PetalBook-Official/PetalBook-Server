package spaces

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// netCounter counts the commands of Git that ask a remote.
type netCounter struct {
	gitstore.Runner
	calls atomic.Int64
}

func (n *netCounter) Run(c context.Context, cmd gitstore.Cmd) (string, string, error) {
	if sub, _ := gitstore.Subcommand(cmd.Args); sub == "fetch" || sub == "push" || sub == "ls-remote" || sub == "clone" {
		n.calls.Add(1)
	}
	return n.Runner.Run(c, cmd)
}

// A restored site that is held asks no remote by itself: background work that opens a space
// starts no refresh of its attachments. A person who opens it does.
func TestAHeldSiteRefreshesAttachmentsOnlyForPeople(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		a := newAssetFixture(t, st)
		a.connectAssets()
		a.h.Release()
		if err := a.m.Close(); err != nil {
			t.Fatal(err)
		}
		if err := st.StartHold(ctx, store.Hold{Since: a.clk.Now(), Backup: a.clk.Now()}); err != nil {
			t.Fatal(err)
		}
		n := &netCounter{Runner: a.r}
		m := a.open(func(o *Options) { o.RemoteRunner = n })
		_, release, err := m.AcquireQuiet(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if n := n.calls.Load(); n != 0 {
			t.Errorf("a background open asked a remote %d times", n)
		}
		release()
		_, release, err = m.Acquire(ctx, a.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		deadline := time.Now().Add(10 * time.Second)
		for n.calls.Load() == 0 {
			if time.Now().After(deadline) {
				t.Fatal("a person's open did not refresh the attachments")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}
