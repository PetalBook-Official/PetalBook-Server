// Package lowprio keeps background work from burdening the server: it runs a
// function on a thread of its own at the lowest priority the system allows, and
// gives a Pacer that rests between the steps of the work, so that it spends only
// a share of one processor and rests more while the machine is busy.
package lowprio

import (
	"context"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// keepPriority, set by tests, leaves the thread's priority alone: a thread at nice 19
// gets almost nothing while a test suite keeps every processor busy.
var keepPriority atomic.Bool

// KeepPriority makes Run leave the priority of its thread as it is (for tests).
func KeepPriority(keep bool) { keepPriority.Store(keep) }

var ignoreLoad atomic.Bool

// IgnoreLoad makes a pacer without a Busy of its own not rest longer for the machine's
// load (for tests, which run when it is loaded by themselves).
func IgnoreLoad(ignore bool) { ignoreLoad.Store(ignore) }

// Run runs fn on its own thread at the lowest priority the operating system
// allows (nice 19 on Linux; elsewhere the thread's priority is not changed) and
// returns when it ends. The thread is never given back to the pool: it ends with
// the goroutine, so the lowered priority cannot leak into other work.
func Run(fn func()) {
	done := make(chan struct{})
	var caught any
	var panicked bool
	go func() {
		defer close(done)
		// A panic of fn goes back to the caller, whose own recover (the job runner's) ends the
		// job failed: it would end the program from a goroutine of its own.
		defer func() {
			if v := recover(); v != nil {
				caught, panicked = v, true
			}
		}()
		runtime.LockOSThread() // never unlocked: the thread ends with this goroutine
		if !keepPriority.Load() {
			lower()
		}
		fn()
	}()
	<-done
	if panicked {
		panic(caught)
	}
}

// Pacer rests between steps. After a step that took t, Wait sleeps t*(1-Duty)/Duty
// (so the work holds at most Duty of one processor), three times as long while the
// load of the machine is above its processors, and at most MaxRest. The rest is always
// in proportion to the step: one of a fixed length would add up to hours in work of many
// short steps, on a machine that is loaded all the time.
type Pacer struct {
	// Duty is the share of time spent working, in (0, 1]; 0 means DefaultDuty.
	Duty float64
	// MaxRest caps one rest; 0 means DefaultMaxRest.
	MaxRest time.Duration
	// Busy, when set, says the machine is loaded (a test's, or LoadHigh).
	Busy func() bool
	// Hold, when set, is called first by every Wait and returns when the work may go
	// on (it may wait, for room on a disk say) or with the context's error.
	Hold func(ctx context.Context) error
	// Sleep rests for d, or until ctx ends; nil means a timer.
	Sleep func(ctx context.Context, d time.Duration) error

	mu   sync.Mutex
	last time.Time
}

// DefaultMaxRest caps one rest (5 s): a step shorter than that, as a page or a chunk is,
// is rested in full proportion, so the share of the processor holds.
const DefaultMaxRest = 5 * time.Second

// busyFactor is how much longer a rest is while the machine is loaded.
const busyFactor = 3

// DefaultDuty is the share of one processor a job may use: half.
const DefaultDuty = 0.5

// Wait is called between steps. It rests as above and returns the context's error
// if it ended.
func (p *Pacer) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.Hold != nil {
		if err := p.Hold(ctx); err != nil {
			return err
		}
	}
	runtime.Gosched()
	p.mu.Lock()
	now := time.Now()
	last := p.last
	p.last = now
	p.mu.Unlock()
	rest := time.Duration(0)
	if !last.IsZero() {
		duty := p.Duty
		if duty <= 0 || duty > 1 {
			duty = DefaultDuty
		}
		rest = time.Duration(float64(now.Sub(last)) * (1 - duty) / duty)
		busy := p.Busy
		if busy == nil {
			busy = func() bool { return !ignoreLoad.Load() && LoadHigh() }
		}
		if busy() {
			rest *= busyFactor
		}
		maxRest := p.MaxRest
		if maxRest <= 0 {
			maxRest = DefaultMaxRest
		}
		rest = min(rest, maxRest)
	}
	if rest >= time.Millisecond {
		sleep := p.Sleep
		if sleep == nil {
			sleep = sleepFor
		}
		if err := sleep(ctx, rest); err != nil {
			return err
		}
	}
	p.mu.Lock()
	p.last = time.Now()
	p.mu.Unlock()
	return nil
}

func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Writer wraps w so that the writes are paced: after each Every bytes written
// (256 KiB by default) it calls pace, and it reports the bytes to progress. It is
// how a long copy of a big file rests too.
type Writer struct {
	W        io.Writer
	Ctx      context.Context
	Pacer    *Pacer
	Every    int64
	Progress func(n int64)
	acc      int64
}

// Write implements io.Writer.
func (w *Writer) Write(b []byte) (int, error) {
	n, err := w.W.Write(b)
	if n > 0 && w.Progress != nil {
		w.Progress(int64(n))
	}
	w.acc += int64(n)
	every := w.Every
	if every <= 0 {
		every = 256 << 10
	}
	if err == nil && w.acc >= every {
		w.acc = 0
		if w.Pacer != nil {
			err = w.Pacer.Wait(w.Ctx)
		}
	}
	return n, err
}
