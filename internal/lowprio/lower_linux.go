package lowprio

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// lower sets the calling thread's nice value to 19 (who 0 is the thread on
// Linux). A failure is ignored: the pacing still holds.
func lower() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 19) }

var loadAt atomic.Int64 // unix nanoseconds of the last read
var loadHigh atomic.Bool

// LoadHigh says whether the machine's one-minute load is above its processors.
// /proc/loadavg is read at most every two seconds.
func LoadHigh() bool {
	now := time.Now().UnixNano()
	if at := loadAt.Load(); now-at < int64(2*time.Second) {
		return loadHigh.Load()
	}
	loadAt.Store(now)
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return false
	}
	high := v > float64(runtime.NumCPU())
	loadHigh.Store(high)
	return high
}
