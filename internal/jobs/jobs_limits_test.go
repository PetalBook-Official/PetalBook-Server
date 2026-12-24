package jobs

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The limits are read at each dispatch: raising the per-tenant limit lets a
// second job of a tenant start, a rule for one tenant applies to it only, and
// lowering the server's limit holds jobs queued without stopping any.
func TestTheLimitsAreReadAtEachDispatch(t *testing.T) {
	t.Parallel()
	var perDefault, perTB, maxRun atomic.Int64
	perDefault.Store(1)
	perTB.Store(1)
	maxRun.Store(10)
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.MaxRunning = func() int { return int(maxRun.Load()) }
		o.PerTenant = func(tn string) int {
			if tn == "TB" {
				return int(perTB.Load())
			}
			return int(perDefault.Load())
		}
	})
	f.tenant("TB")
	for _, id := range []string{"A1", "A2"} {
		f.enqueue(id, "")
	}
	for _, id := range []string{"B1", "B2"} {
		f.enqueue(id, "TB")
	}
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "A1,B1" {
		t.Fatalf("one per tenant: %s", got)
	}
	perTB.Store(2)
	f.r.dispatch()
	if got := f.running(); got != "A1,B1,B2" {
		t.Fatalf("TB raised to 2: %s", got)
	}
	perDefault.Store(2)
	f.r.dispatch()
	if got := f.running(); got != "A1,A2,B1,B2" {
		t.Fatalf("all raised: %s", got)
	}
	// Lowering the server's limit stops nothing; the jobs that end are not replaced.
	maxRun.Store(1)
	f.enqueue("A3", "")
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "A1,A2,B1,B2" {
		t.Fatalf("lowered: %s", got)
	}
	for _, id := range []string{"A1", "A2", "B1"} {
		f.finish(id)
	}
	f.r.dispatch()
	if got := f.running(); got != "B2" {
		t.Fatalf("one running at a limit of 1, A3 held: %s", got)
	}
	f.finish("B2")
	f.r.dispatch()
	if got := f.running(); got != "A3" {
		t.Fatalf("A3 starts when there is room: %s", got)
	}
	f.finish("A3")
}

// jobs.perTenant applies to each class on its own: a tenant's long bulk action
// does not hold its export, while jobs.maxRunning stays the server's total of
// both classes.
func TestThePerTenantLimitIsPerClassAndTheServersIsTheTotal(t *testing.T) {
	t.Parallel()
	var maxRun atomic.Int64
	maxRun.Store(10)
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.MaxRunning = func() int { return int(maxRun.Load()) }
		o.PerTenant = func(string) int { return 1 }
	})
	io := newKind(IO)
	f.r.Register("io", io)
	enqueue := func(id, kind string) {
		t.Helper()
		f.clk.add(time.Millisecond)
		if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: store.DefaultTenantID, Kind: kind, Total: 1}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("B1", "test")
	enqueue("B2", "test")
	enqueue("E1", "io")
	enqueue("E2", "io")
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "B1,E1" {
		t.Fatalf("one of each class for the tenant: %s", got)
	}
	// The server's total counts both classes.
	f.finish("B1")
	maxRun.Store(2)
	f.r.dispatch()
	if got := f.running(); got != "B2,E1" {
		t.Fatalf("%s", got)
	}
	close(io.gate("E1"))
	<-io.ended
	<-f.r.wakeup
	maxRun.Store(1)
	f.r.dispatch()
	if got := f.running(); got != "B2" {
		t.Fatalf("a total of 1 holds E2 while B2 runs: %s", got)
	}
	f.finish("B2")
	f.r.dispatch()
	if got := f.running(); got != "E2" {
		t.Fatalf("%s", got)
	}
	close(io.gate("E2"))
	<-io.ended
}

// A job that fails in the queue (its kind broke before it could start) wakes
// WaitIdle like a job that ran: it returns instead of waiting for an end that
// already happened.
func TestWaitIdleReturnsAfterAQueuedJobFails(t *testing.T) {
	t.Parallel()
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, nil)
	f.r.Register("class", &panicky{kind: f.k, at: "class"})
	if err := store.InsertJob(context.Background(), f.st.Q(), store.Job{ID: "class", TenantID: store.DefaultTenantID, Kind: "class", State: store.JobQueued, Created: f.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	// What WaitIdle waits on once it has seen the queued job.
	f.r.mu.Lock()
	ch := f.r.idle
	f.r.mu.Unlock()
	f.r.dispatch()
	<-f.k.ended
	select {
	case <-ch:
	default:
		t.Fatal("the queued job failed and WaitIdle was not woken")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.r.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
}

// A class with Own slots has a cap on the server of its own: it never waits for
// the settings' jobs (bulk actions, exports and moves), and they never wait for it.
func TestAClassWithItsOwnCapIsCountedApartFromTheSettingsLimits(t *testing.T) {
	t.Parallel()
	own := Class{Name: "own", Own: 2}
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.MaxRunning = func() int { return 1 }
		o.PerTenant = func(string) int { return 1 }
	})
	k := newKind(own)
	f.r.Register("own", k)
	enqueue := func(id, kind string) {
		t.Helper()
		f.clk.add(time.Millisecond)
		if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: store.DefaultTenantID, Kind: kind, Total: 1}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("B1", "test")
	enqueue("O1", "own")
	enqueue("O2", "own")
	enqueue("O3", "own")
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "B1,O1,O2" {
		t.Fatalf("the bulk action runs at its limit of 1, two of the own class run beside it, the third waits: %s", got)
	}
	close(k.gate("O1"))
	<-k.ended
	<-f.r.wakeup
	f.r.dispatch()
	if got := f.running(); got != "B1,O2,O3" {
		t.Fatalf("a slot of the own class is freed for O3: %s", got)
	}
	close(k.gate("O2"))
	<-k.ended
	close(k.gate("O3"))
	<-k.ended
}

// Nobody keeps the connections of the others waiting: one person's take two of
// the eight slots at most, one organisation's four, and among those who wait the
// ones who were served longest ago come first.
func TestConnectionsAreSharedOutAmongPeopleAndOrganisations(t *testing.T) {
	t.Parallel()
	f := newFix(t, storetest.Open(t, "sqlite"), Connect, nil)
	f.r.Register("connect", turnKind{f.k})
	f.tenant("ORG")
	add := func(tenant, by string, n int) {
		t.Helper()
		for i := range n {
			f.clk.add(time.Millisecond)
			id := fmt.Sprintf("%s%02d", by, i+1)
			if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: tenant, Kind: "connect", MadeBy: by}); err != nil {
				t.Fatal(err)
			}
		}
	}
	expect := func(want string) {
		t.Helper()
		f.r.dispatch()
		if got := f.running(); got != want {
			t.Fatalf("running %s; want %s", got, want)
		}
	}
	// The organisation's three people, one of them with many.
	add("ORG", "a", 16)
	expect("a01,a02")
	add("ORG", "b", 3)
	add("ORG", "c", 3)
	expect("a01,a02,b01,c01")
	// People of the default organisation, which has everybody's own spaces, have
	// nothing to do with one another.
	for _, by := range []string{"p", "q", "r", "s"} {
		add(store.DefaultTenantID, by, 1)
	}
	expect("a01,a02,b01,c01,p01,q01,r01,s01")
	add(store.DefaultTenantID, "t", 1)
	expect("a01,a02,b01,c01,p01,q01,r01,s01")
	// a asked long before t, and was served.
	f.finish("a01")
	expect("a02,b01,c01,p01,q01,r01,s01,t01")
	f.finish("p01")
	f.finish("a02")
	expect("a03,b01,b02,c01,q01,r01,s01,t01")
	for _, id := range strings.Split(f.running(), ",") {
		f.finish(id)
	}
	expect("a04,b03,c02,c03")
}

// The turns of one class say nothing of another's.
func TestTurnsAreCountedForEachClass(t *testing.T) {
	t.Parallel()
	f := newFix(t, storetest.Open(t, "sqlite"), Class{Name: "one", Own: 1}, nil)
	k2 := newKind(Class{Name: "two", Own: 1})
	f.r.Register("one", turnKind{f.k})
	f.r.Register("two", turnKind{k2})
	add := func(id, kind, by string) {
		t.Helper()
		f.clk.add(time.Millisecond)
		if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: store.DefaultTenantID, Kind: kind, MadeBy: by}); err != nil {
			t.Fatal(err)
		}
	}
	add("1A", "one", "a")
	f.r.dispatch()
	add("2A", "two", "a")
	add("2B", "two", "b")
	f.r.dispatch()
	if got := f.running(); got != "1A,2A" {
		t.Fatalf("running %s: a was served in another class, and asked first here", got)
	}
}
