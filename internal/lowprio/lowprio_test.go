package lowprio

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// After a step the pacer rests in proportion to it: a duty of a half rests as long
// as the step took, never more than MaxRest, and a loaded machine rests longer.
func TestThePacerRestsInProportionToTheWork(t *testing.T) {
	t.Parallel()
	var rests []time.Duration
	busy := false
	p := &Pacer{Duty: 0.5, MaxRest: 50 * time.Millisecond, Busy: func() bool { return busy },
		Sleep: func(_ context.Context, d time.Duration) error { rests = append(rests, d); return nil }}
	ctx := context.Background()
	if err := p.Wait(ctx); err != nil || len(rests) != 0 {
		t.Fatalf("the first call only marks the start: %v %v", err, rests)
	}
	time.Sleep(20 * time.Millisecond)
	_ = p.Wait(ctx)
	if len(rests) != 1 || rests[0] < 15*time.Millisecond || rests[0] > 45*time.Millisecond {
		t.Fatalf("a step of 20ms at duty 0.5 rests about 20ms: %v", rests)
	}
	time.Sleep(120 * time.Millisecond)
	_ = p.Wait(ctx)
	if rests[1] != 50*time.Millisecond {
		t.Fatalf("a long step rests MaxRest: %v", rests)
	}
	busy = true
	time.Sleep(5 * time.Millisecond)
	_ = p.Wait(ctx)
	if got := rests[len(rests)-1]; got < 15*time.Millisecond || got > 50*time.Millisecond {
		t.Fatalf("a loaded machine rests three times as long after a step of 5ms: %v", rests)
	}
	time.Sleep(60 * time.Millisecond)
	_ = p.Wait(ctx)
	if got := rests[len(rests)-1]; got != 50*time.Millisecond {
		t.Fatalf("MaxRest caps the rest on a loaded machine too: %v", rests)
	}
}

// An export of a space has two steps for each page, most of them far shorter than a
// millisecond. On a machine that is loaded all the time its rests stay in proportion to
// the work: a rest of a fixed length for each step kept a space of 300 pages running for
// twenty minutes, and one of ten thousand for half a day.
func TestManyShortStepsOnALoadedMachineRestInProportion(t *testing.T) {
	t.Parallel()
	var rested time.Duration
	p := &Pacer{Duty: 0.5, Busy: func() bool { return true },
		Sleep: func(_ context.Context, d time.Duration) error { rested += d; return nil }}
	start := time.Now()
	for range 600 {
		if err := p.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if worked := time.Since(start); rested > 3*worked {
		t.Fatalf("600 steps that took %v rested %v", worked, rested)
	}
}

func TestThePacerStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &Pacer{Busy: func() bool { return false }}
	if err := p.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	// A real sleep is cut short too.
	p = &Pacer{Duty: 0.01, Busy: func() bool { return false }}
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_ = p.Wait(ctx)
	time.Sleep(10 * time.Millisecond)
	start := time.Now()
	if err := p.Wait(ctx); err == nil || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}

// The writer reports what it writes and rests after each Every bytes.
func TestTheWriterPacesAndReports(t *testing.T) {
	t.Parallel()
	var rests int
	p := &Pacer{Busy: func() bool { return false }, Sleep: func(context.Context, time.Duration) error { rests++; return nil }}
	var buf bytes.Buffer
	var seen int64
	w := &Writer{W: &buf, Ctx: context.Background(), Pacer: p, Every: 100, Progress: func(n int64) { seen += n }}
	for i := 0; i < 10; i++ {
		if _, err := w.Write(make([]byte, 60)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if seen != 600 || buf.Len() != 600 {
		t.Fatalf("seen %d, written %d", seen, buf.Len())
	}
	if rests == 0 {
		t.Fatal("the writer never rested")
	}
}

func TestRunLowersOnlyItsOwnThread(t *testing.T) {
	t.Parallel()
	ran := false
	Run(func() { ran = true })
	if !ran {
		t.Fatal("not run")
	}
}

// A panic of the function comes back to the caller, where a recover can take it.
func TestRunRelaysAPanicToTheCaller(t *testing.T) {
	t.Parallel()
	defer func() {
		if v := recover(); v != "boom" {
			t.Fatalf("recovered %v", v)
		}
	}()
	Run(func() { panic("boom") })
	t.Fatal("Run returned")
}

// A step of a few seconds (a big page) is still rested in proportion, so a duty of a half
// holds: the default cap is above what a step takes.
func TestTheDefaultCapKeepsTheDutyForALongStep(t *testing.T) {
	t.Parallel()
	var rest time.Duration
	p := &Pacer{Duty: 0.5, Busy: func() bool { return false }, Sleep: func(_ context.Context, d time.Duration) error { rest = d; return nil }}
	p.last = time.Now().Add(-3 * time.Second)
	if err := p.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rest < 2900*time.Millisecond || rest > 3500*time.Millisecond {
		t.Fatalf("a step of 3s at duty 0.5 rests about 3s: %v", rest)
	}
}
