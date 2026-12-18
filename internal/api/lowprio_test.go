package api_test

import "petalbook.app/server/internal/lowprio"

// The tests run on machines that are busy running them: a job at the lowest priority would wait for them.
func init() {
	lowprio.KeepPriority(true)
	lowprio.IgnoreLoad(true)
}
