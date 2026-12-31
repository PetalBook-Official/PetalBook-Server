// Package ratelimit is the server's one in-memory rate limiter. It has three
// kinds of table, each keyed by a string (an address, a username, a person):
//
//   - Window counts what a key spends in a fixed window that starts at its
//     first spending (requests a minute, messages an hour, rows of batches).
//   - Lockout counts failures in a window that starts at the first failure,
//     caps them, and can lock a key for a while (sign-in, tokens, OAuth).
//   - Bucket is a token bucket per key (starts of single sign-on).
//
// # Bounds
//
// Every table holds at most its MaxKeys entries, in this one process, so
// made-up keys cannot grow memory. An entry is about 150 bytes plus its key
// and the map's share (roughly 200 bytes and the key all told), so a table of
// 10,000 keys holds about 2–3 MB at most. Each check is O(1) and allocates
// only when it adds a key, as the limiters this package replaced did.
//
// # Forgetting
//
// Once ForgetIdle has been called, a table forgets a key by itself about a
// minute after the key stops mattering: its window or its lock is over, or its
// bucket is full again. Nobody has to ask for the key, so an address or a name
// does not stay in the memory of an idle server. The keys of a Bucket go in the
// order of their last use, each at the latest when it would be full again had
// that use emptied it: a minute for the limits per minute, up to a day for the
// budgets of a day. A table that holds keys has one timer, whatever their
// number, an empty one has none; and it drops a few hundred keys in one hold of
// its lock, then lets requests through. A key that still counts for a limit is
// never dropped by it.
//
// # Eviction
//
// A full table must make room for a new key, and the room must never be
// taken from the state that holds an attacker back. So a full table frees, in
// this order:
//
//  1. an entry whose window (or lock) is over: forgetting it changes nothing;
//  2. the entry of least weight that is not held: in a Window the one whose
//     window is nearest its end, in a Lockout the one with the fewest failures
//     (oldest first among equals), in a Bucket the least recently used one
//     once it has refilled to its burst;
//  3. nothing: when every entry is held — locked, at its cap, or a bucket
//     below its burst — existing state is never dropped to let a newcomer in.
//
// A held entry is one that refuses its key now. Flooding the table with new
// keys therefore cannot wipe a victim's lockout or failure count: new keys
// carry one failure each and go before any key with more.
//
// # A full table is not a denial of service
//
// Filling a table with held entries must not lock everyone else out, so a new
// key that finds no room is not simply refused. What it gets is the table's
// Full mode (OnFull):
//
//   - Overflow (the default): all such keys share one overflow bucket of
//     max(16, MaxKeys/100) tokens, refilled at that many a minute. While it
//     has tokens they pass; when it is spent they wait.
//   - Open: they pass. For limits on a first request that must never be
//     turned away (the per-minute allowance of the sign-in endpoints, the
//     starts of single sign-on, bearer-token checks).
//   - Closed: they are refused until an entry runs out. Only for caps that
//     must fail closed and guard no sign-in (a Window made with KeepLive,
//     which also never forgets a live entry). Unchanged by the sketch below.
//
// The caps of outgoing mail are Windows made with KeepLive and Open: no live
// entry is forgotten, and a new key is counted in the sketch, so filling a
// table stops nobody's mail.
//
// # The overflow sketch
//
// A key that passes without an entry is still counted against its own limit.
// A Window (Open, Overflow) and a Lockout count such keys in a fixed-size
// count-min sketch (sketch.go): 4 rows of 65,536 uint16 cells, a keyed hash
// with a seed of the table's own, in two halves, the current window and the
// one before: when a window ends the older half is zeroed and reused, so a
// cell holds at most two windows of traffic, however long an attack lasts.
// 1 MiB, made the first time the table is full; when neither half has been
// used the sketch is idle and keys are not looked up in it. A key's count is
// never below its failures of the last window, so it is held back at its cap
// no later than an entry would be (a collision or the older half can only
// hold it earlier or longer: one to two windows). A Lockout "locks" a key
// there by topping its count up to the cap: it is held to the end of the next
// window, one to two windows whatever the lock (the sketch's window is always
// the table's, so a long lock cannot make noise last), so a key with no entry
// can try about its cap a window, never without limit; a key with an entry
// keeps its whole lock. There is no lock state that another key could share. LockedFor, Blocked, Count, Reserve and
// LockIfAtCap read it for keys with no entry, and a free entry forgotten to
// make room hands its failures to it. Nobody can aim collisions at a chosen
// key without the seed. Without this, a table filled with locks let one known
// name be guessed without limit. A Bucket (Open) has no sketch: it guards no
// secret (the starts of single sign-on).
//
// A Lockout never refuses a new key's attempt below its own count, whatever
// its mode: Reserve and Blocked let it try (a correct sign-in gets through),
// and only a failure spends the overflow bucket; once it is spent, the
// failure is answered as at its cap (an immediate short lock, the bucket's
// wait).
package ratelimit

import (
	"time"
)

// Clock is the time source of a table; tests give a fake one.
type Clock func() time.Time

// entry is one key of any table. Each table uses the fields of its kind.
type entry struct {
	key    string
	start  time.Time // window start (Window, Lockout); last refill (Bucket)
	until  time.Time // Lockout: the lock ends, zero when not locked; Bucket: refilled to its burst
	tokens float64   // Bucket
	n      int       // spent (Window) or failures (Lockout)
	warned bool      // the first refusal of the window has been reported
	held   bool      // refuses its key now: never evicted before free entries
	age    links     // Window: every entry; Lockout: those not locked; oldest start first
	cls    links     // the free entries or the entry's group; Lockout: the locked ones; Bucket: recency
	g      *group    // Lockout: the group of a free entry
}

type links struct{ prev, next *entry }

// list is an intrusive doubly linked list of entries over one of their links.
type list struct {
	head, tail *entry
	n          int
	age        bool // over entry.age, else entry.cls
}

func (l *list) at(e *entry) *links {
	if l.age {
		return &e.age
	}
	return &e.cls
}

func (l *list) push(e *entry) {
	k := l.at(e)
	k.prev, k.next = l.tail, nil
	if l.tail != nil {
		l.at(l.tail).next = e
	} else {
		l.head = e
	}
	l.tail = e
	l.n++
}

// insertAfter puts an entry behind at, or first when at is nil.
func (l *list) insertAfter(at, e *entry) {
	if at == l.tail {
		l.push(e)
		return
	}
	next := l.head
	if at != nil {
		next = l.at(at).next
		l.at(at).next = e
	} else {
		l.head = e
	}
	k := l.at(e)
	k.prev, k.next = at, next
	l.at(next).prev = e
	l.n++
}

func (l *list) remove(e *entry) {
	k := l.at(e)
	if k.prev != nil {
		l.at(k.prev).next = k.next
	} else {
		l.head = k.next
	}
	if k.next != nil {
		l.at(k.next).prev = k.prev
	} else {
		l.tail = k.prev
	}
	k.prev, k.next = nil, nil
	l.n--
}

// toBack moves an entry to the tail (most recent).
func (l *list) toBack(e *entry) {
	if l.tail == e {
		return
	}
	l.remove(e)
	l.push(e)
}

// Full is what a new key gets from a table that has no room for it (see the
// package doc).
type Full uint8

const (
	Overflow Full = iota // a share of one overflow bucket; when it is spent, a wait
	Open                 // passes, uncounted
	Closed               // refused until an entry runs out
)

// budget is the shared overflow bucket of a table.
type budget struct {
	tokens, rate, burst float64
	last                time.Time
}

func newBudget(maxKeys int) budget {
	b := float64(max(16, maxKeys/100))
	return budget{tokens: b, burst: b, rate: b / 60}
}

// take spends n tokens; when there are not enough it says how long to wait.
func (b *budget) take(n float64, now time.Time) (time.Duration, bool) {
	d, ok := b.enough(n, now)
	if ok {
		b.tokens -= n
	}
	return d, ok
}

// has says whether a token is left, without spending it.
func (b *budget) has(now time.Time) (time.Duration, bool) { return b.enough(1, now) }

func (b *budget) enough(n float64, now time.Time) (time.Duration, bool) {
	if !b.last.IsZero() {
		b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	}
	b.last = now
	if b.tokens < n {
		return time.Duration((n - b.tokens) / b.rate * float64(time.Second)), false
	}
	return 0, true
}

// fullWait is what a refused newcomer is told: until the first entry may go,
// never less than a second.
func fullWait(at, now time.Time) time.Duration {
	return max(at.Sub(now), time.Second)
}
