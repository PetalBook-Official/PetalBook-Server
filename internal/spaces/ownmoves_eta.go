package spaces

import "time"

// The time the moves of a person still take. The speed is that of the last 30
// seconds, what else is waited for is added, and it is told only when two
// estimates in a row are within a quarter of each other.

const etaWindow = 30 * time.Second

type etaSample struct {
	at   time.Time
	done int64
}

type etaTracker struct {
	samples []etaSample
	last    int64 // the estimate before, 0 for none
}

// estimate takes in that done bytes are sent at now, and says the seconds left
// for left bytes and a wait of extra; ok is false while that is not known.
func (e *etaTracker) estimate(now time.Time, done, left int64, extra time.Duration) (seconds int64, ok bool) {
	e.samples = append(e.samples, etaSample{now, done})
	// The oldest kept is the last that is not newer than the window allows.
	for len(e.samples) > 1 && now.Sub(e.samples[0].at) > etaWindow {
		e.samples = e.samples[1:]
	}
	first := e.samples[0]
	span, sent := now.Sub(first.at), done-first.done
	if span < time.Second || sent <= 0 {
		e.last = 0
		return 0, false
	}
	now1 := int64(span.Seconds()*float64(left)/float64(sent)) + int64(extra.Seconds())
	before := e.last
	e.last = now1
	if before == 0 || abs(now1-before)*4 > max(now1, before) {
		return 0, false
	}
	return now1, true
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
