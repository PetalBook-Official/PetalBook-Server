package spaces

// What storage.partial.unsupported asks of a new connection where the host
// cannot send contents on demand. "Refuse" keeps the server from taking a
// whole copy, so a host nobody has asked yet is asked before anything is cloned.

import (
	"context"
	"errors"
	"testing"
	"time"

	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func partialPolicy(t *testing.T, st *store.Store, value string) {
	t.Helper()
	if _, err := settings.Of(st).SetSite(ctx, settings.StoragePartialUnsupported, settings.Change{HasValue: true, Value: value}); err != nil {
		t.Fatal(err)
	}
}

func refusedAsPartial(t *testing.T, err error) {
	t.Helper()
	var part *PartialUnsupportedError
	if !errors.As(err, &part) || part.Host == "" {
		t.Fatalf("not refused for partial sync: %v", err)
	}
}

func notConnected(t *testing.T, st *store.Store, id string) {
	t.Helper()
	row, err := store.GetRemote(ctx, st.Q(), id, store.RoleContent)
	if err == nil && row.Connected() {
		t.Fatalf("connected to %s", row.URL)
	}
}

func TestAHostNobodyAskedIsAskedAtConnectingAndRefusedBeforeAnythingIsCopied(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		partialPolicy(t, st, "refuse")
		in, h := f.space("Notes")
		defer h.Release()
		cannot := bare(t)
		_, err := f.m.Connect(ctx, h, tokenReq(cannot))
		refusedAsPartial(t, err)
		notConnected(t, st, in.ID)
		if got := hostState(t, st, cannot); got.Partial != remotehosts.No {
			t.Fatalf("%+v", got)
		}
		if refs := runGit(t, cannot, "for-each-ref"); refs != "" {
			t.Fatalf("history was sent to a refused host: %q", refs)
		}
		// Asked once: the answer is used the next time.
		n := f.r.probeCount()
		_, err = f.m.Connect(ctx, h, tokenReq(cannot))
		refusedAsPartial(t, err)
		if f.r.probeCount() != n {
			t.Fatal("the host was asked again")
		}
		// One that can is connected.
		if _, err := f.m.Connect(ctx, h, tokenReq(filterBare(t))); err != nil {
			t.Fatal(err)
		}
	})
}

func TestANewSpaceOnAHostThatCannotFilterIsNotMade(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		partialPolicy(t, st, "refuse")
		cannot := bare(t)
		seedRemote(t, cannot, 2)
		_, err := f.m.CreateWithRemote(ctx, f.user.ID, "Followed", "", tokenReq("file://"+cannot))
		refusedAsPartial(t, err)
		all, err := store.ListUserSpaces(ctx, st.Q(), f.user.ID)
		if err != nil || len(all) != 0 {
			t.Fatalf("%+v %v", all, err)
		}
		partialPolicy(t, st, "allow")
		if _, err := f.m.CreateWithRemote(ctx, f.user.ID, "Followed", "", tokenReq("file://"+cannot)); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAHostWhoseAnswerSaysNothingIsNotCopiedInFullUnasked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.RemoteRunner = silentAbout{o.RemoteRunner} })
		partialPolicy(t, st, "refuse")
		in, h := f.space("Notes")
		defer h.Release()
		_, err := f.m.Connect(ctx, h, tokenReq(filterBare(t)))
		refusedAsPartial(t, err)
		notConnected(t, st, in.ID)
	})
}

// silentAbout drops what "ls-remote" prints beside its answer, the trace among it.
type silentAbout struct{ inner gitstore.Runner }

func (s silentAbout) Run(c_ context.Context, c gitstore.Cmd) (string, string, error) {
	out, errOut, err := s.inner.Run(c_, c)
	if sub, _ := gitstore.Subcommand(c.Args); sub == "ls-remote" && err == nil {
		errOut = ""
	}
	return out, errOut, err
}

func TestASpaceConnectedAlreadyGoesOnWhenThePolicyTurns(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		partialPolicy(t, st, "allow")
		cannot := bare(t)
		seedRemote(t, cannot, 2)
		in, h := f.connected("Old", cannot)
		defer h.Release()
		partialPolicy(t, st, "refuse")
		if rs, _ := h.Space.Remote(); rs.State != "ok" {
			t.Fatalf("%+v", rs)
		}
		h.Release()
		f.idle(72 * time.Hour)
		if err := f.m.Evict(ctx, in.ID, EvictOptions{}); err != nil {
			t.Fatal(err)
		}
		h2, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h2.Release()
	})
}

// Refusing is for a new connection: the settings of one that is there may still
// be changed on its host, and after a disconnect it is new again.
func TestAConnectionThatIsThereMayBeChangedOnItsHost(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		partialPolicy(t, st, "allow")
		cannot := bare(t)
		seedRemote(t, cannot, 2)
		in, h := f.connected("Old", cannot)
		defer h.Release()
		partialPolicy(t, st, "refuse")
		req := tokenReq(cannot)
		req.Token, req.Branch = "another", "drafts"
		if _, err := f.m.Connect(ctx, h, req); err != nil {
			t.Fatalf("new credentials and branch: %v", err)
		}
		row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
		if err != nil || row.Branch != "drafts" || !row.Connected() {
			t.Fatalf("%+v %v", row, err)
		}
		// Another host is a new connection.
		_, err = f.m.Connect(ctx, h, tokenReq(bare(t)))
		refusedAsPartial(t, err)
		if err := f.m.Disconnect(ctx, h); err != nil {
			t.Fatal(err)
		}
		_, err = f.m.Connect(ctx, h, tokenReq(cannot))
		refusedAsPartial(t, err)
		notConnected(t, st, in.ID)
	})
}
