package ratelimit

import (
	"sync"
	"time"
)

// Bucket is a token bucket per key: burst tokens, refilled at perMinute a
// minute. Safe for concurrent use.
//
// A full table forgets its least recently used key only once that key has
// refilled to its burst (forgetting it then gives back nothing: a new bucket
// starts full too); until then the newcomer gets the table's Full mode.
type Bucket struct {
	mu    sync.Mutex
	m     map[string]*entry
	order list // least recently used first
	max   int
	rate  float64 // tokens a second
	burst float64
	full  Full
	spill budget
	now   Clock
	tidy  tidy
}

// NewBucket makes a table of at most maxKeys keys; a full one gives
// newcomers the Overflow bucket unless OnFull says otherwise.
func NewBucket(maxKeys, perMinute, burst int, now Clock) *Bucket {
	return &Bucket{m: map[string]*entry{}, max: maxKeys, rate: float64(perMinute) / 60, burst: float64(burst), spill: newBudget(maxKeys), now: now}
}

// NewBudget is NewBucket for amounts over a longer time: n tokens a per, all of
// them there at the start. A new key waits while the table is full.
func NewBudget(maxKeys, n int, per time.Duration, now Clock) *Bucket {
	return &Bucket{m: map[string]*entry{}, max: maxKeys, rate: float64(n) / per.Seconds(), burst: float64(n), full: Closed, spill: newBudget(maxKeys), now: now}
}

// OnFull sets what a new key gets when there is no room (see the package doc).
func (b *Bucket) OnFull(f Full) *Bucket {
	b.full = f
	return b
}

// Take spends a token; when none is left it returns how long to wait.
func (b *Bucket) Take(key string) (time.Duration, bool) { return b.TakeN(key, 1) }

// TakeN spends n tokens, all or none; when there are not enough it returns how
// long until there are (more than the burst never fits).
func (b *Bucket) TakeN(key string, n int) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.takeLocked(key, n)
}

// TakeRate spends a token at the rate and burst of perMinute for this call
// (1 or more), for a limit that is not the same for every key: a key's tokens
// are clamped to the burst when they are refilled, so a limit lowered later
// holds at the next call and one raised refills at the new rate.
func (b *Bucket) TakeRate(key string, perMinute int) (time.Duration, bool) {
	perMinute = max(perMinute, 1)
	b.mu.Lock()
	defer b.mu.Unlock()
	rate, burst := b.rate, b.burst
	b.rate, b.burst = float64(perMinute)/60, float64(perMinute)
	defer func() { b.rate, b.burst = rate, burst }()
	return b.takeLocked(key, 1)
}

// TakeOf spends n tokens of a budget of limit a per, for a limit that is not the
// same for every key (see TakeRate).
func (b *Bucket) TakeOf(key string, n, limit int, per time.Duration) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rate, burst := b.rate, b.burst
	b.rate, b.burst = float64(max(limit, 1))/per.Seconds(), float64(max(limit, 1))
	defer func() { b.rate, b.burst = rate, burst }()
	return b.takeLocked(key, n)
}

// GiveOf is Give for a budget taken from with TakeOf. The key is held for as
// long as before: it may have been asked for at another limit too.
func (b *Bucket) GiveOf(key string, n, limit int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.m[key]; e != nil {
		e.tokens = min(float64(max(limit, 1)), e.tokens+float64(n))
	}
}

// LeftOf is how many tokens of a budget of limit a per the key has, without
// taking any or making an entry.
func (b *Bucket) LeftOf(key string, limit int, per time.Duration) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	burst := float64(max(limit, 1))
	e := b.m[key]
	if e == nil {
		return int(burst)
	}
	return int(min(burst, e.tokens+b.now().Sub(e.start).Seconds()*burst/per.Seconds()))
}

// Give puts n tokens back that were taken for something that was not done.
func (b *Bucket) Give(key string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if e := b.m[key]; e != nil {
		e.tokens = min(b.burst, e.tokens+float64(n))
		e.until = e.start.Add(b.wait(b.burst, e.tokens))
	}
}

func (b *Bucket) takeLocked(key string, n int) (time.Duration, bool) {
	now := b.now()
	want := float64(n)
	e := b.m[key]
	if e == nil {
		for len(b.m) >= b.max {
			h := b.order.head
			if h == nil {
				break
			}
			if now.Before(h.until) {
				switch {
				case want > b.burst:
					return b.wait(want, 0), false
				case b.full == Open:
					return 0, true
				case b.full == Overflow:
					return b.spill.take(want, now)
				}
				return h.until.Sub(now), false
			}
			b.order.remove(h)
			delete(b.m, h.key)
		}
		e = &entry{key: key, tokens: b.burst, start: now}
		b.m[key] = e
		b.order.push(e)
		plan(b, &b.tidy)
	} else {
		b.order.toBack(e)
	}
	b.refill(e, now)
	b.lasts(e, now)
	if e.tokens < want {
		return b.wait(want, e.tokens), false
	}
	e.tokens -= want
	b.lasts(e, now)
	return 0, true
}

// forget drops up to n keys that have refilled. They go in the order they were
// last used, so one that was spent low may hold up others behind it: a key goes
// no later than an empty bucket takes to refill after its last use.
func (b *Bucket) forget(n int) forgot {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for ; n > 0; n-- {
		h := b.order.head
		if h == nil || now.Before(h.until) {
			break
		}
		b.order.remove(h)
		delete(b.m, h.key)
	}
	if len(b.m) == 0 {
		b.m = map[string]*entry{} // a map does not shrink
	}
	return b.tidy.after(n == 0, len(b.m))
}

// Len is the number of keys held.
func (b *Bucket) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.m)
}

func (b *Bucket) refill(e *entry, now time.Time) {
	e.tokens = min(b.burst, e.tokens+now.Sub(e.start).Seconds()*b.rate)
	e.start = now
}

// lasts moves the time the key is held for to when it is full again by the
// limit of this call, whether the call was let through or not. Never to an
// earlier time: a key asked for at two limits (TakeOf) has to refill under both.
// At a limit it was not asked for at, a forgotten key starts full.
func (b *Bucket) lasts(e *entry, now time.Time) {
	if full := now.Add(b.wait(b.burst, e.tokens)); full.After(e.until) {
		e.until = full
	}
}

// wait is how long until a bucket at tokens has want.
func (b *Bucket) wait(want, tokens float64) time.Duration {
	return time.Duration((want - tokens) / b.rate * float64(time.Second))
}
