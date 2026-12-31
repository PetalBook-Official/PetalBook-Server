package assetrepo

import (
	"context"
	"sync"
	"time"
)

// Budget is how long one caller is ready to wait for fetches, all of them
// together. A fetch it no longer waits for goes on by itself, except one made
// for a single file (openAlone), which ends with the wait; a file in the cache
// is had without waiting.
type Budget struct {
	mu   sync.Mutex
	left time.Duration
}

type budgetKey struct{}

// WithBudget gives the reads made with ctx that long to wait, together.
func WithBudget(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, budgetKey{}, &Budget{left: d})
}

// WithoutBudget gives each read made with ctx its own time again.
func WithoutBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, budgetKey{}, (*Budget)(nil))
}

type patientKey struct{}

// stallTimeout ends a fetch of a Patient caller when nothing arrives for that long.
const stallTimeout = time.Minute

// Patient gives the reads made with ctx as long as a file needs, however large
// it is or slow its host: for a job that must have the file, not for a reader. A
// fetch ends when nothing arrives for a while, not when it takes long.
func Patient(ctx context.Context) context.Context {
	return context.WithValue(WithoutBudget(ctx), patientKey{}, true)
}

func patient(ctx context.Context) bool { return ctx.Value(patientKey{}) != nil }

// FetchWait is how long a read with ctx waits for a fetch, at most most, and
// the function that counts what it did wait.
func FetchWait(ctx context.Context, most time.Duration) (time.Duration, func()) {
	b, _ := ctx.Value(budgetKey{}).(*Budget)
	if b == nil {
		if patient(ctx) {
			most = max(most, batchLimit)
		}
		return most, func() {}
	}
	b.mu.Lock()
	wait := min(most, b.left)
	b.mu.Unlock()
	start := time.Now()
	return wait, func() {
		b.mu.Lock()
		b.left = max(b.left-time.Since(start), 0)
		b.mu.Unlock()
	}
}
