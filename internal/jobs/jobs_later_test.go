package jobs

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Waiting, progress in absolute values, turns, gates and admission.

// timers records what the runner asks of its clock.
type timers struct{ asked chan time.Duration }

func (tm *timers) after(d time.Duration) <-chan time.Time {
	tm.asked <- d
	return make(chan time.Time)
}

// settled waits until a job let go by its gate has released its slots, ended or
// not.
func (f *fix) settled(id string) {
	f.t.Helper()
	gate := f.k.gate(id)
	select {
	case <-gate:
		// It ran as soon as it was started, and its wake-up may be there already.
	default:
		f.drain()
		close(gate)
	}
	select {
	case <-f.r.wakeup:
	case <-time.After(10 * time.Second):
		f.t.Fatalf("%s did not release its slots", id)
	}
}

func TestADeferredJobFreesItsSlotAndStartsAtItsTime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		tm := &timers{asked: make(chan time.Duration, 8)}
		f := newFix(t, st, Bulk, func(o *Options) { o.After = tm.after })
		var at time.Time
		f.k.step = func(_ context.Context, j *store.Job, p *Progress) error {
			if j.ID == "J1" && j.Attempt == 1 {
				at = f.clk.Now().Add(30 * time.Second)
				return Later{At: at, Counted: true, Err: errors.New("offline")}
			}
			return nil
		}
		f.enqueue("J1", "")
		f.enqueue("J2", "")
		f.r.dispatch()
		f.settled("J1")
		if j := f.state("J1"); j.State != store.JobQueued || !j.NotBefore.Equal(at.Truncate(time.Millisecond)) || j.Stalled != 1 {
			t.Fatalf("after the wait was asked: %s, not before %v, stalled %d", j.State, j.NotBefore, j.Stalled)
		}
		select {
		case j := <-f.k.ended:
			t.Fatalf("a job that waits has not ended: %+v", j)
		default:
		}
		f.r.dispatch()
		if got := f.running(); got != "J2" {
			t.Fatalf("running %q; want J2 in the slot J1 left", got)
		}
		select {
		case d := <-tm.asked:
			if d != 30*time.Second {
				t.Fatalf("the timer is set for %v", d)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no timer")
		}
		f.finish("J2")
		f.r.dispatch()
		if got := f.running(); got != "" {
			t.Fatalf("%q started before its time", got)
		}
		f.clk.add(30 * time.Second)
		f.drain()
		f.r.dispatch()
		select {
		case j := <-f.k.ended:
			if j.ID != "J1" || j.State != store.JobDone || j.Attempt != 2 {
				t.Fatalf("%+v", j)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("J1 did not start at its time")
		}
	})
}

// A wait that is not counted leaves stalled as it was; progress clears it.
func TestStalledCountsTheClaimsSinceTheLastProgress(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFix(t, st, Bulk, nil)
		var seen []int
		f.k.step = func(_ context.Context, j *store.Job, p *Progress) error {
			seen = append(seen, j.Stalled)
			switch j.Attempt {
			case 1, 2:
				return Later{At: f.clk.Now(), Counted: true}
			case 3:
				return Later{At: f.clk.Now()}
			case 4:
				p.Advanced()
				if row := f.state(j.ID); row.Stalled != 0 {
					t.Errorf("stalled %d after progress", row.Stalled)
				}
				return Later{At: f.clk.Now()}
			}
			return nil
		}
		f.enqueue("S", "")
		var after []int
		for range 4 {
			f.r.dispatch()
			f.settled("S")
			after = append(after, f.state("S").Stalled)
		}
		f.drain()
		f.r.dispatch()
		<-f.k.ended
		if got := []int{after[0], after[1], after[2], after[3]}; got[0] != 1 || got[1] != 2 || got[2] != 2 || got[3] != 0 {
			t.Fatalf("stalled after each wait: %v", got)
		}
		if len(seen) != 5 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 || seen[3] != 3 || seen[4] != 1 {
			t.Fatalf("stalled in each run: %v", seen)
		}
	})
}

// A cancel that arrives as the wait is being recorded still cancels.
func TestCancelWhileAWaitIsRecorded(t *testing.T) {
	t.Parallel()
	var f *fix
	var once atomic.Bool
	f = newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.WriteFault = func(j *store.Job, state string, try int) error {
			if state == store.JobQueued && once.CompareAndSwap(false, true) {
				if err := f.r.Cancel(context.Background(), store.AllTenants(), j.ID); err != nil {
					t.Error(err)
				}
			}
			return nil
		}
	})
	f.k.step = func(context.Context, *store.Job, *Progress) error { return Later{At: f.clk.Now().Add(time.Hour)} }
	f.enqueue("C", "")
	f.r.dispatch()
	close(f.k.gate("C"))
	if j := waitEnded(t, f.k); j.State != store.JobCancelled {
		t.Fatalf("%+v", j)
	}
	if j := f.state("C"); j.State != store.JobCancelled {
		t.Fatalf("%s", j.State)
	}
}

// At gives absolute values: a resumed run does not count twice.
func TestAtAfterAResumeDoesNotCountTwice(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFix(t, st, Bulk, nil)
		f.k.step = func(_ context.Context, j *store.Job, p *Progress) error {
			if j.Attempt == 1 {
				p.At("upload", 1, 10, 10, 100)
				p.At("upload", 3, 10, 30, 100) // within the second
				return Later{At: f.clk.Now()}
			}
			if j.Done != 3 || j.BytesDone != 30 || j.Step != "upload" {
				t.Errorf("resumed with %d done, %d bytes, step %q", j.Done, j.BytesDone, j.Step)
			}
			p.At("upload", 5, 10, 50, 100)
			return nil
		}
		f.enqueue("A", "")
		f.r.dispatch()
		f.settled("A")
		if j := f.state("A"); j.Step != "upload" || j.Done != 3 || j.BytesDone != 30 || j.Total != 10 || j.BytesTotal != 100 {
			t.Fatalf("while it waits: %+v", j)
		}
		f.drain()
		f.r.dispatch()
		if j := waitEnded(t, f.k); j.Done != 5 || j.BytesDone != 50 {
			t.Fatalf("%+v", j)
		}
		if j := f.state("A"); j.Done != 5 || j.BytesDone != 50 || j.Total != 10 || j.BytesTotal != 100 {
			t.Fatalf("%+v", j)
		}
	})
}

// At is throttled, a new step and Advanced and a checkpoint are written at once.
func TestWhatIsWrittenAtOnce(t *testing.T) {
	t.Parallel()
	var writes atomic.Int32
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.WriteFault = func(j *store.Job, state string, try int) error {
			if state == store.JobRunning {
				writes.Add(1)
			}
			return nil
		}
	})
	f.k.step = func(_ context.Context, j *store.Job, p *Progress) error {
		for i := range int64(1000) {
			p.At("history", i, 1000, i, 1000)
		}
		if n := writes.Load(); n < 1 || n > 2 {
			t.Errorf("%d writes for 1000 calls in one instant", n)
		}
		writes.Store(0)
		p.At("upload", 0, 3, 0, 300)
		if row := f.state(j.ID); writes.Load() != 1 || row.Step != "upload" || row.Total != 3 {
			t.Errorf("a new step: %d writes, %+v", writes.Load(), row)
		}
		p.At("upload", 1, 3, 100, 300)
		p.Advanced()
		if row := f.state(j.ID); writes.Load() != 2 || row.Done != 1 || row.Stalled != 0 {
			t.Errorf("progress: %d writes, %+v", writes.Load(), row)
		}
		if err := p.Checkpoint(map[string]string{"pushing": "abc"}); err != nil {
			t.Error(err)
		}
		if row := f.state(j.ID); !strings.Contains(string(row.Result), `"pushing":"abc"`) {
			t.Errorf("checkpoint: %s", row.Result)
		}
		return nil
	}
	f.enqueue("W", "")
	f.r.dispatch()
	close(f.k.gate("W"))
	if j := waitEnded(t, f.k); j.State != store.JobDone || !strings.Contains(string(j.Result), "abc") {
		t.Fatalf("%+v", j)
	}
}

type turnKind struct{ *kind }

func (turnKind) Turn(j *store.Job) string { return j.MadeBy }

// Jobs of a Turner go to the persons in turn, whoever asked first and most.
func TestPersonsTakeTurns(t *testing.T) {
	t.Parallel()
	for _, slots := range []int{1, 2} {
		f := newFix(t, storetest.Open(t, "sqlite"), Class{Name: "turns", PerServer: slots}, nil)
		f.r.Register("turns", turnKind{f.k})
		for _, id := range []string{"A1", "A2", "A3", "B1", "B2"} {
			f.clk.add(time.Millisecond)
			if _, err := f.r.Enqueue(context.Background(), store.Job{ID: id, TenantID: store.DefaultTenantID, Kind: "turns", MadeBy: id[:1]}); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		for range 5 {
			f.r.dispatch()
			now := strings.Split(f.running(), ",")
			got = append(got, f.running())
			for _, id := range now {
				f.finish(id)
			}
			if len(got)*slots >= 5 {
				break
			}
		}
		want := "A1 B1 A2 B2 A3"
		if slots == 2 {
			want = "A1,B1 A2,B2 A3"
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("%d slots: %v; want %s", slots, got, want)
		}
	}
}

type gateKind struct {
	*kind
	until func() time.Time
}

func (g gateKind) NotBefore(*store.Job, time.Time) time.Time { return g.until() }

// A gated job is not claimed: nothing is written for it while it waits.
func TestAGatedJobCausesNoWrite(t *testing.T) {
	t.Parallel()
	var claims atomic.Int32
	tm := &timers{asked: make(chan time.Duration, 8)}
	f := newFix(t, storetest.Open(t, "sqlite"), Bulk, func(o *Options) {
		o.After = tm.after
		o.Fault = func(op string) error {
			if op == "claim" {
				claims.Add(1)
			}
			return nil
		}
	})
	until := f.clk.Now().Add(time.Minute)
	f.r.Register("test", gateKind{f.k, func() time.Time { return until }})
	f.enqueue("G", "")
	f.r.dispatch()
	f.r.dispatch()
	if j := f.state("G"); claims.Load() != 0 || j.State != store.JobQueued || j.Attempt != 0 || !j.NotBefore.IsZero() {
		t.Fatalf("%d claims, %+v", claims.Load(), j)
	}
	select {
	case <-tm.asked:
	case <-time.After(10 * time.Second):
		t.Fatal("no timer for the gate")
	}
	select {
	case d := <-tm.asked:
		t.Fatalf("a second timer for the same time: %v", d)
	default:
	}
	f.clk.add(time.Minute)
	f.r.dispatch()
	if got := f.running(); got != "G" {
		t.Fatalf("running %q", got)
	}
	f.finish("G")
}

type admitKind struct {
	*kind
	refuse error
}

func (a admitKind) Admit(ctx context.Context, q store.Q, j *store.Job) error {
	if _, err := store.GetJob(ctx, q, store.AllTenants(), j.ID); err != nil {
		return err // the row is there, in this transaction
	}
	return a.refuse
}

func TestARefusedAdmissionLeavesNoRow(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := newFix(t, st, Bulk, nil)
		no := errors.New("too soon")
		f.r.Register("no", admitKind{f.k, no})
		f.r.Register("yes", admitKind{kind: f.k})
		j := store.Job{ID: "N", TenantID: store.DefaultTenantID, Kind: "no"}
		if _, err := f.r.Enqueue(context.Background(), j); !errors.Is(err, no) {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetJob(context.Background(), st.Q(), store.AllTenants(), "N"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a row is left: %v", err)
		}
		if _, _, err := f.r.EnqueueWait(context.Background(), j, func(store.Q) error {
			t.Error("the record of a refused job was made")
			return nil
		}); !errors.Is(err, no) {
			t.Fatalf("%v", err)
		}
		j.ID, j.Kind = "Y", "yes"
		if _, err := f.r.Enqueue(context.Background(), j); err != nil {
			t.Fatal(err)
		}
		f.state("Y")
	})
}

// A write of progress that was lost is made up for by a later one: the job is
// neither failed for it nor kept from waiting, and what it advanced is not lost.
func TestALostProgressWriteIsMadeUpFor(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var faults atomic.Int32
		f := newFix(t, st, Bulk, func(o *Options) {
			o.WriteFault = func(_ *store.Job, state string, _ int) error {
				if state == store.JobRunning && faults.Add(-1) >= 0 {
					return errors.New("the database is away")
				}
				return nil
			}
		})
		f.k.step = func(_ context.Context, j *store.Job, p *Progress) error {
			if j.Attempt > 1 {
				faults.Store(writeTries)
				p.At("switch", 1, 2, 1, 2)
				p.At("done", 2, 2, 2, 2) // this one is written
				return nil
			}
			faults.Store(writeTries)
			p.Advanced()
			p.At("upload", 1, 2, 1, 2)
			if row := f.state(j.ID); row.Stalled != 0 {
				t.Errorf("stalled %d after progress", row.Stalled)
			}
			faults.Store(writeTries)
			p.At("confirm", 1, 2, 1, 2)
			return Later{At: f.clk.Now()}
		}
		f.enqueue("L", "")
		f.r.dispatch()
		f.settled("L")
		if j := f.state("L"); j.State != store.JobQueued {
			t.Fatalf("after the lost writes: %s %q", j.State, j.Error)
		}
		f.drain()
		f.r.dispatch()
		if j := waitEnded(t, f.k); j.State != store.JobDone {
			t.Fatalf("%+v", j)
		}
	})
}
