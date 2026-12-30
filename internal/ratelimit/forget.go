package ratelimit

import (
	"sync/atomic"
	"time"
	"weak"
)

const (
	// forgetEvery is how often a table that holds keys looks for those that
	// are over (see the package doc).
	forgetEvery = time.Minute
	// forgetAtOnce is how many keys a table drops in one hold of its lock.
	forgetAtOnce = 256
)

var forgetting atomic.Bool

// ForgetIdle makes every table of the process forget, from the next key it
// adds, the keys that are over without being asked for them again (see the
// package doc). The server calls it once when it starts. It is not on by
// itself because a table reads its Clock when it forgets, at a time of its
// own, and the fake clock of a test is not made for that.
func ForgetIdle() { forgetting.Store(true) }

// Forgetting says whether ForgetIdle was called.
func Forgetting() bool { return forgetting.Load() }

// forgot is what a table says after it dropped some keys.
type forgot uint8

const (
	forgetEmpty forgot = iota // no key is left, and nothing is planned any more
	forgetLater               // what is left still matters
	forgetMore                // there may be more to drop now
)

// tidy is the plan of a table to forget, guarded by the table's lock.
type tidy struct{ planned bool }

// after says what comes next for a table with left keys, under its lock.
func (d *tidy) after(more bool, left int) forgot {
	switch {
	case left == 0:
		d.planned = false
		return forgetEmpty
	case more:
		return forgetMore
	}
	return forgetLater
}

type table[T any] interface {
	*T
	forget(n int) forgot
}

// plan sees to it that a table that has just got a key forgets it later. The
// caller holds the table's lock.
func plan[T any, P table[T]](t P, d *tidy) {
	if !d.planned && forgetting.Load() {
		d.planned = true
		forgetIn[T, P](weak.Make((*T)(t)))
	}
}

// forgetIn runs a round of forgetting after forgetEvery, and then again for as
// long as the table holds keys. The timer does not keep the table alive.
func forgetIn[T any, P table[T]](w weak.Pointer[T]) {
	time.AfterFunc(forgetEvery, func() {
		for {
			t := w.Value()
			if t == nil {
				return
			}
			switch P(t).forget(forgetAtOnce) {
			case forgetEmpty:
				return
			case forgetLater:
				forgetIn[T, P](w)
				return
			}
		}
	})
}
