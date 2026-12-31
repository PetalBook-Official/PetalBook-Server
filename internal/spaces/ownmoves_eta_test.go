package spaces

import (
	"testing"
	"time"
)

// The time left is told only when two estimates in a row are within a quarter of
// each other, from the speed of the last 30 seconds.
func TestTheTimeLeftIsToldOnlyWhenEstimatesAgree(t *testing.T) {
	t.Parallel()
	start := time.Unix(1000, 0)
	type sample struct {
		at          int   // seconds
		done, left  int64 // bytes
		extra, want int   // seconds; want -1 is none
	}
	for name, samples := range map[string][]sample{
		"one sample says nothing":         {{0, 0, 1000, 0, -1}},
		"the first estimate is not told":  {{0, 0, 1000, 0, -1}, {10, 100, 900, 0, -1}},
		"two that agree":                  {{0, 0, 1000, 0, -1}, {10, 100, 900, 0, -1}, {20, 200, 800, 0, 80}},
		"two that do not":                 {{0, 0, 1000, 0, -1}, {10, 100, 900, 0, -1}, {20, 800, 200, 0, -1}},
		"the wait is counted":             {{0, 0, 1000, 60, -1}, {10, 100, 900, 60, -1}, {20, 200, 800, 60, 140}},
		"no speed, no time":               {{0, 100, 900, 0, -1}, {10, 100, 900, 0, -1}, {20, 100, 900, 0, -1}},
		"only the last 30 seconds count":  {{0, 0, 10000, 0, -1}, {10, 5000, 5000, 0, -1}, {50, 5100, 4900, 0, -1}, {60, 5200, 4800, 0, -1}, {70, 5300, 4700, 0, 470}},
		"a silence longer than that ends": {{0, 0, 1000, 0, -1}, {10, 100, 900, 0, -1}, {100, 200, 800, 0, -1}},
	} {
		t.Run(name, func(t *testing.T) {
			e := &etaTracker{}
			for i, s := range samples {
				got, ok := e.estimate(start.Add(time.Duration(s.at)*time.Second), s.done, s.left, time.Duration(s.extra)*time.Second)
				if ok != (s.want >= 0) || ok && got != int64(s.want) {
					t.Fatalf("sample %d: %d %v, want %d", i, got, ok, s.want)
				}
			}
		})
	}
}
