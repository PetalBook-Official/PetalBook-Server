package auth

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

// Hashes take half of the cores at most; more than the queue holds are refused, with a wait.
func TestTheQueueOfPasswordChecksIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, err := newHasher(fast, 2)
	if err != nil {
		t.Fatal(err)
	}
	h.sem <- struct{}{}
	h.sem <- struct{}{} // both places are taken
	n := hashQueue * 2
	out := make(chan error, n)
	for range n {
		go func() { _, _, err := h.verify(ctx, h.dummy, "a password"); out <- err }()
	}
	for deadline := time.Now().Add(10 * time.Second); h.waiting.Load() < int64(n); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatalf("%d wait", h.waiting.Load())
		}
	}
	ops := h.ops.Load()
	var e *Error
	if _, _, err := h.verify(ctx, h.dummy, "a password"); !errors.As(err, &e) || e.Kind != RateLimited || e.RetryAfter <= 0 {
		t.Fatalf("one more than the queue holds: %v", err)
	}
	if h.ops.Load() != ops {
		t.Fatal("the refused one was hashed")
	}
	<-h.sem
	<-h.sem
	for range n {
		if err := <-out; err != nil {
			t.Fatal(err)
		}
	}
	if h.waiting.Load() != 0 || h.peak.Load() > 2 {
		t.Fatalf("%d wait, %d at once", h.waiting.Load(), h.peak.Load())
	}
	// Whoever goes away leaves the queue.
	h.sem <- struct{}{}
	h.sem <- struct{}{}
	cancel()
	if _, _, err := h.verify(ctx, h.dummy, "a password"); !errors.Is(err, context.Canceled) || h.waiting.Load() != 0 {
		t.Fatal(err, h.waiting.Load())
	}

	own, err := newHasher(fast, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := cap(own.sem); n != min(max(1, runtime.GOMAXPROCS(0)/2), maxHashesAtOnce) {
		t.Fatalf("%d at once on %d cores", n, runtime.GOMAXPROCS(0))
	}
}
