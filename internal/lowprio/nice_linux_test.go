package lowprio

import (
	"syscall"
	"testing"
)

// Inside Run the thread's nice value is 19; a goroutine started after it ends has the
// value the process had (the lowered thread is not given back to the pool).
func TestRunSetsNiceOnlyOnItsOwnThread(t *testing.T) {
	// Not parallel: the process's priority is read around the call.
	own := func() int {
		// The raw system call answers 20 - nice.
		p, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
		if err != nil {
			t.Fatal(err)
		}
		return 20 - p
	}
	read := func() int {
		out := make(chan int)
		go func() { out <- own() }()
		return <-out
	}
	before := read()
	if before == 19 {
		t.Skip("the process is at nice 19 already: nothing to tell apart")
	}
	var inside int
	Run(func() { inside = own() })
	if inside != 19 {
		t.Fatalf("inside Run: nice %d", inside)
	}
	for i := 0; i < 50; i++ { // new goroutines land on other threads, and on any thread the pool has
		if got := read(); got != before {
			t.Fatalf("a goroutine after Run runs at nice %d, not %d", got, before)
		}
	}
}
