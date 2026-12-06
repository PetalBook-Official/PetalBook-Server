package spaces

import (
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/remotehosts"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Partial sync is automatic (milestone 3.6): the host decides. The remotes of
// these tests are local bare repositories, each its own "host" (remotehosts.Key),
// that filter (uploadpack.allowFilter on: filterBare) or do not (bare).

func hostKey(remote string) string { return remotehosts.Key("file://" + remote) }

func hostState(t *testing.T, st *store.Store, remote string) remotehosts.Host {
	t.Helper()
	h, ok := remotehosts.Of(st).Get(ctx, hostKey(remote))
	if !ok {
		t.Fatalf("the host %s was never asked", hostKey(remote))
	}
	return h
}

func missingObjects(t *testing.T, f *rm, id string) string {
	t.Helper()
	return runGit(t, f.root(id), "rev-list", "--objects", "--missing=print", "--all")
}

func TestTheProbeIsOneQuestionAndItsAnswerIsKeptPerHost(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 2)
		in, h := f.connected("Notes", remote)
		defer h.Release()
		if n := f.r.probeCount(); n != 1 {
			t.Fatalf("%d questions to the host", n)
		}
		got := hostState(t, st, remote)
		if got.Partial != remotehosts.Yes || !got.Checked.Equal(f.clk.Now()) {
			t.Fatalf("%+v", got)
		}
		// The answer is stored, not only remembered: a server that starts again has it.
		rows, err := store.ListRemoteHosts(ctx, st.Q())
		if err != nil || len(rows) != 1 || rows[0].Host != got.Host || rows[0].Partial != "yes" {
			t.Fatalf("%+v %v", rows, err)
		}
		// Every later use of the host asks nothing: another connection to it, and
		// the restore of an evicted space (which goes to the host again).
		row, err := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
		if err != nil {
			t.Fatal(err)
		}
		if !f.m.wantPartial(ctx, "another-space", row) {
			t.Fatal("a host that filters is not cloned partially")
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
		defer h2.Release()
		if !h2.Space.Partial() {
			t.Fatal("restored in full from a host that filters")
		}
		if n := f.r.probeCount(); n != 1 {
			t.Fatalf("the host was asked %d times", n)
		}
	})
}

func TestAHostThatFiltersIsClonedPartiallyAndOneThatCannotInFull(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		can, cannot := filterBare(t), bare(t)
		seedRemote(t, can, 3)
		seedRemote(t, cannot, 3)
		inA, a := f.connected("Can", can)
		defer a.Release()
		inB, b := f.connected("Cannot", cannot)
		defer b.Release()
		if !a.Space.Partial() || !strings.Contains(missingObjects(t, f, inA.ID), "?") {
			t.Fatal("a host that filters is not cloned partially")
		}
		if b.Space.Partial() || strings.Contains(missingObjects(t, f, inB.ID), "?") {
			t.Fatal("a host that cannot filter is not cloned in full")
		}
		if hostState(t, st, can).Partial != remotehosts.Yes || hostState(t, st, cannot).Partial != remotehosts.No {
			t.Fatalf("%+v %+v", hostState(t, st, can), hostState(t, st, cannot))
		}
		time.Sleep(100 * time.Millisecond)
		if c := cacheOf(t, st, inA.ID); c != store.CachePartial {
			t.Fatalf("cache %q", c)
		}
		if c := cacheOf(t, st, inB.ID); c != store.CacheFull {
			t.Fatalf("cache %q", c)
		}
	})
}

func TestAFilterTheHostRefusesMarksItNoAndTheCloneIsFull(t *testing.T) {
	t.Parallel()
	connectAfterRefusal(t, filterBare, true) // the fetch with the filter fails
}

func TestAFilterGitIgnoresMarksTheHostNoToo(t *testing.T) {
	t.Parallel()
	connectAfterRefusal(t, bare, false) // "filtering not recognized by server": the fetch brings everything
}

// connectAfterRefusal connects to a host that was found to filter, which now refuses
// (or does not take) the filter: the host is marked no, the connection works
// and nothing of the space is missing.
func connectAfterRefusal(t *testing.T, mk func(*testing.T) string, refuse bool) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := mk(t)
		seedRemote(t, remote, 3)
		if err := remotehosts.Of(st).Put(ctx, hostKey(remote), remotehosts.Yes, f.clk.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		f.r.mu.Lock()
		f.r.refuseFilter = refuse
		f.r.mu.Unlock()
		in, h := f.connected("Notes", remote)
		defer h.Release()
		if got := hostState(t, st, remote); got.Partial != remotehosts.No || !got.Checked.Equal(f.clk.Now()) {
			t.Fatalf("%+v", got)
		}
		if m := missingObjects(t, f, in.ID); strings.Contains(m, "?") {
			t.Fatalf("objects are missing: %q", m)
		}
		items, _, err := h.Space.History(ctx, "SNAP000001", 30, "")
		if err != nil || len(items) != 3 {
			t.Fatalf("%d versions, %v", len(items), err)
		}
		if rs, _ := h.Space.Remote(); rs.State != "ok" {
			t.Fatalf("%+v", rs)
		}
		// The next connection to the host is in full, without asking again.
		row, _ := store.GetRemote(ctx, st.Q(), in.ID, store.RoleContent)
		if f.m.wantPartial(ctx, "other", row) {
			t.Fatal("a host marked no is cloned partially")
		}
	})
}

func TestEveryHostIsCheckedAgainEveryThirtyDaysOneAtATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		a, b := filterBare(t), filterBare(t)
		seedRemote(t, a, 1)
		seedRemote(t, b, 1)
		_, ha := f.connected("A", a)
		defer ha.Release()
		f.clk.Advance(time.Hour)
		_, hb := f.connected("B", b)
		defer hb.Release()
		if f.r.probeCount() != 2 {
			t.Fatalf("%d questions", f.r.probeCount())
		}
		f.clk.Advance(28 * 24 * time.Hour)
		if n := f.m.CheckHosts(ctx); n != 0 || f.r.probeCount() != 2 {
			t.Fatalf("checked %d hosts before a month", n)
		}
		// Host A is a month old; B is not yet. Only A is asked, and it now says no.
		runGit(t, a, "config", "uploadpack.allowFilter", "false")
		f.clk.Advance(2*24*time.Hour - 30*time.Minute)
		if n := f.m.CheckHosts(ctx); n != 1 || f.r.probeCount() != 3 {
			t.Fatalf("checked %d hosts, %d questions", n, f.r.probeCount())
		}
		if got := hostState(t, st, a); got.Partial != remotehosts.No || !got.Checked.Equal(f.clk.Now()) {
			t.Fatalf("%+v", got)
		}
		if got := hostState(t, st, b); got.Partial != remotehosts.Yes {
			t.Fatalf("%+v", got)
		}
		// An hour on, B is due too; both hosts were asked one after the other, once each.
		f.clk.Advance(time.Hour)
		if n := f.m.CheckHosts(ctx); n != 1 || f.r.probeCount() != 4 {
			t.Fatalf("checked %d hosts, %d questions", n, f.r.probeCount())
		}
		if n := f.m.CheckHosts(ctx); n != 0 {
			t.Fatalf("a host that was just checked was checked again (%d)", n)
		}
	})
}

func TestWithGitOlderThan244EverySpaceIsFullAndNoHostIsAsked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		no := false
		f := remoteManager(t, st, func(o *Options) { o.GitSupportsPartial = &no })
		remote := filterBare(t)
		seedRemote(t, remote, 3)
		in, h := f.connected("Notes", remote)
		defer h.Release()
		if h.Space.Partial() || strings.Contains(missingObjects(t, f, in.ID), "?") {
			t.Fatal("a partial clone with Git older than 2.44")
		}
		if n := f.r.probeCount(); n != 0 {
			t.Fatalf("the host was asked %d times with a Git that cannot use the answer", n)
		}
		if n := f.m.CheckHosts(ctx); n != 0 {
			t.Fatal(n)
		}
	})
}

func TestAPinnedSpaceIsAFullCloneWhateverTheHostCanDo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		remote := filterBare(t)
		seedRemote(t, remote, 3)
		in, h := f.space("Pinned")
		defer h.Release()
		if err := f.m.SetPinned(ctx, in.ID, true); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.Connect(ctx, h, fileTokenReq(remote)); err != nil {
			t.Fatal(err)
		}
		if h.Space.Partial() || strings.Contains(missingObjects(t, f, in.ID), "?") {
			t.Fatal("a pinned space was cloned partially")
		}
	})
}

func TestTheAdvertisementIsReadFromThePacketTrace(t *testing.T) {
	t.Parallel()
	const sha = "5438d7f3824891dd6b3e71b1af52178bf80d42dc"
	for _, tc := range []struct{ name, trace, want string }{
		{"v2 with filter", "packet:  ls-remote< version 2\npacket:  ls-remote< fetch=shallow wait-for-done filter\npacket:  ls-remote< 0000\n", "yes"},
		{"v2 without", "packet:  ls-remote< version 2\npacket:  ls-remote< fetch=shallow wait-for-done\npacket:  ls-remote< server-option\n", "no"},
		{"v2 from a server's side", "packet:  upload-pack> fetch=shallow filter\n", "yes"},
		{"v0 with filter", "packet:  git< " + sha + " HEAD\\0multi_ack thin-pack side-band side-band-64k filter agent=git/2\n", "yes"},
		{"v0 without", "packet:  git< " + sha + " HEAD\\0multi_ack thin-pack side-band side-band-64k agent=git/2\n", "no"},
		{"nothing", "", "unknown"},
		{"a word that only contains filter", "packet:  ls-remote< fetch=shallow filtering\n", "no"},
	} {
		a := &advRunner{trace: tc.trace}
		if got := a.answer(); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := stripTrace("packet: x< y\nfatal: nope\n"); got != "fatal: nope\n" {
		t.Errorf("%q", got)
	}
}
