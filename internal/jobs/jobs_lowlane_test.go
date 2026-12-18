package jobs

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A person's export of a space is the server's lowest priority: one at a time
// whoever asked (a second tenant's waits), and only while no job of the limited
// classes (a bulk action, an administration's move) is running; those never wait
// for it.
func TestTheLowLaneRunsOneAtATimeBehindTheLimitedClasses(t *testing.T) {
	t.Parallel()
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.MaxRunning = func() int { return 10 }
		o.PerTenant = func(string) int { return 5 }
	})
	f.tenant("TB")
	low := newKind(ExportLow)
	f.r.Register("low", low)
	enqueue := func(id, kind, tenant string) {
		t.Helper()
		f.clk.add(time.Millisecond)
		if tenant == "" {
			tenant = store.DefaultTenantID
		}
		if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: tenant, Kind: kind, Total: 1}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("B1", "test", "")
	enqueue("L1", "low", "")
	enqueue("L2", "low", "TB")
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "B1" {
		t.Fatalf("the low lane waits behind a running bulk job: %s", got)
	}
	f.finish("B1")
	f.r.dispatch()
	if got := f.running(); got != "L1" {
		t.Fatalf("one low job, though two tenants asked: %s", got)
	}
	// A bulk job starts while a low one runs: it never waits for it.
	enqueue("B2", "test", "")
	f.drain()
	f.r.dispatch()
	if got := f.running(); got != "B2,L1" {
		t.Fatalf("bulk is not held by the low lane: %s", got)
	}
	close(low.gate("L1"))
	<-low.ended
	<-f.r.wakeup
	f.r.dispatch()
	if got := f.running(); got != "B2" {
		t.Fatalf("L2 waits for B2: %s", got)
	}
	f.finish("B2")
	f.r.dispatch()
	if got := f.running(); got != "L2" {
		t.Fatalf("L2 starts alone: %s", got)
	}
	close(low.gate("L2"))
	<-low.ended
}
