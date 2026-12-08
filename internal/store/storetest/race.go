package storetest

import (
	"context"
	"sync"
	"testing"

	"petalbook.app/server/internal/store"
)

// Race runs fn(0) … fn(n-1) on n goroutines released at the same moment and
// returns their errors, in order. It is for a test that a limit holds when
// several changes are decided at once. On PostgreSQL the pool first opens n
// connections together, so the changes do not reach the database one after
// another while new connections are being opened. SQLite has one writer: there
// the changes queue, and the test shows the decision is right when they do.
func Race(t testing.TB, st *store.Store, n int, fn func(i int) error) []error {
	t.Helper()
	if st.Dialect() == store.Postgres {
		if max := st.Stats().MaxOpenConnections; max > 0 && n > max {
			t.Fatalf("storetest.Race: %d at once, the pool holds %d", n, max)
		}
		ctx := context.Background()
		var held sync.WaitGroup
		release := make(chan struct{})
		errs := make(chan error, n)
		held.Add(n)
		for i := 0; i < n; i++ {
			go func() {
				var in sync.Once // a failed begin counts as there, or the wait would never end
				err := st.Tx(ctx, func(q store.Q) error {
					var one int
					err := q.QueryRow(ctx, `SELECT 1`).Scan(&one)
					in.Do(held.Done)
					<-release
					return err
				})
				in.Do(held.Done)
				errs <- err
			}()
		}
		held.Wait()
		close(release)
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
	}
	start := make(chan struct{})
	out := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = fn(i)
		}()
	}
	close(start)
	wg.Wait()
	return out
}
