package ratelimit

import (
	"runtime"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"
)

// forgets turns the forgetting on for a test, as the server does when it starts.
func forgets(t *testing.T) {
	was := forgetting.Load()
	forgetting.Store(true)
	t.Cleanup(func() { forgetting.Store(was) })
}

// rest lets d pass on the fake clock of the test, and what was due run.
func rest(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestAnIdleWindowForgetsItsKeys(t *testing.T) {
	forgets(t)
	synctest.Test(t, func(t *testing.T) {
		w := NewWindow(10, 10*time.Minute, KeepLive, time.Now)
		w.Take("early", 1, 5)
		rest(5 * time.Minute)
		w.Take("capped", 5, 5)
		rest(4 * time.Minute)
		if w.Len() != 2 {
			t.Fatalf("%d keys while both windows last", w.Len())
		}
		rest(2 * time.Minute)
		if w.Len() != 1 {
			t.Fatalf("%d keys, the first window is over", w.Len())
		}
		if _, ok, _ := w.Take("capped", 1, 5); ok {
			t.Fatal("a key at its limit was let go early")
		}
		rest(5 * time.Minute)
		if w.Len() != 0 {
			t.Fatalf("%d keys with nobody asking", w.Len())
		}
		w.Take("later", 1, 5) // an emptied table begins again
		rest(11 * time.Minute)
		if w.Len() != 0 {
			t.Fatal("a table that was empty once forgets no more")
		}
	})
}

func TestAnIdleLockoutForgetsItsKeys(t *testing.T) {
	forgets(t)
	synctest.Test(t, func(t *testing.T) {
		f := NewLockout(10, time.Now)
		for range 3 {
			f.Fail("locked", 3, 10*time.Minute, time.Hour)
		}
		f.Fail("once", 3, 10*time.Minute, time.Hour)
		for range 3 {
			f.Fail("capped", 3, 10*time.Minute, 0)
		}
		rest(9 * time.Minute)
		if _, blocked := f.Blocked("capped", 3, 10*time.Minute); !blocked || f.Len() != 3 {
			t.Fatal("a window that lasts was forgotten")
		}
		// The lock began first and outlasts the others: they do not wait for it.
		rest(2 * time.Minute)
		if f.Len() != 1 {
			t.Fatalf("%d keys, only the lock lasts", f.Len())
		}
		rest(48 * time.Minute)
		if _, locked := f.LockedFor("locked", 10*time.Minute); !locked {
			t.Fatal("a lock was let go early")
		}
		rest(2 * time.Minute)
		if f.Len() != 0 {
			t.Fatal("a lock that is over is still held")
		}
	})
}

func TestAnIdleBucketForgetsItsKeys(t *testing.T) {
	forgets(t)
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget(10, 60, time.Hour, time.Now)
		b.TakeN("spent", 60)
		b.TakeN("little", 1)
		rest(50 * time.Minute)
		if b.Len() != 2 {
			t.Fatalf("%d keys, the first has not refilled", b.Len())
		}
		if _, ok := b.TakeN("spent", 55); ok {
			t.Fatal("a spent key got its budget back early")
		}
		rest(11 * time.Minute)
		if b.Len() != 0 {
			t.Fatalf("%d keys, all have refilled", b.Len())
		}
	})
}

// A key whose limit differs from call to call is held until it has refilled
// under each of them: a small limit that is soon full again does not hand back
// what was spent of a large one, to the sweep or to a full table.
func TestABucketOfTwoLimitsIsHeldForTheLonger(t *testing.T) {
	forgets(t)
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget(1, 1, time.Hour, time.Now)
		b.TakeOf("p", 900, 1000, time.Hour)
		b.TakeOf("p", 1, 100, time.Hour)
		rest(10 * time.Minute)
		if _, ok := b.TakeOf("other", 1, 1, time.Hour); ok || b.Len() != 1 {
			t.Fatal("a full table let go of a key that has not refilled")
		}
		if _, ok := b.TakeOf("p", 900, 1000, time.Hour); ok {
			t.Fatal("the budget came back early")
		}
		rest(time.Hour)
		if b.Len() != 0 {
			t.Fatal("a refilled key is still held")
		}
	})
}

// The same when the large limit only refused: the key waits for that one too.
func TestARefusalAtALargerLimitHoldsTheKey(t *testing.T) {
	c := newClock()
	for _, full := range []bool{false, true} {
		b := NewBudget(1, 1, time.Hour, c.now)
		b.TakeOf("p", 1, 10, time.Hour)
		c.t = c.t.Add(time.Minute)
		wait, ok := b.TakeOf("p", 500, 1000, time.Hour)
		if ok {
			t.Fatal("the small budget became the large one")
		}
		c.t = c.t.Add(7 * time.Minute)
		if full {
			b.TakeOf("other", 1, 1000, time.Hour)
		} else {
			b.forget(forgetAtOnce)
		}
		if _, ok := b.TakeOf("p", 500, 1000, time.Hour); ok {
			t.Fatalf("let through after 7 minutes, told to wait %v", wait)
		}
	}
}

func TestWhatIsGivenBackIsNotHeld(t *testing.T) {
	c := newClock()
	b := NewBudget(10, 60, time.Hour, c.now)
	b.TakeN("p", 60)
	b.Give("p", 60)
	if b.forget(forgetAtOnce) != forgetEmpty {
		t.Fatal("a full key is still held")
	}
}

// A lock that a change of settings made shorter does not wait for the longer
// ones before it.
func TestAShorterLockGoesFirst(t *testing.T) {
	c := newClock()
	f := NewLockout(4, c.now).OnFull(Closed)
	for i, h := range []int{24, 3, 1, 2} {
		f.Fail(strconv.Itoa(i), 1, time.Minute, time.Duration(h)*time.Hour)
	}
	for left := 3; left >= 1; left-- {
		c.t = c.t.Add(time.Hour)
		if f.forget(forgetAtOnce); f.Len() != left || f.locked.n != left {
			t.Fatalf("%d locks, want %d", f.Len(), left)
		}
	}
	if _, locked := f.LockedFor("0", time.Minute); !locked {
		t.Fatal("the long lock was let go early")
	}
}

// Many keys go in many short holds of the lock, all of them in one round.
func TestAFullTableIsForgottenInParts(t *testing.T) {
	c := newClock()
	w := NewWindow(3*forgetAtOnce, time.Minute, KeepLive, c.now)
	for i := range 2*forgetAtOnce + 1 {
		w.Take(strconv.Itoa(i), 1, 5)
	}
	c.t = c.t.Add(time.Minute)
	for _, left := range []int{forgetAtOnce + 1, 1, 0} {
		if more := w.forget(forgetAtOnce); w.Len() != left || (more == forgetMore) != (left > 0) {
			t.Fatalf("%d keys left, want %d", w.Len(), left)
		}
	}
	forgets(t)
	synctest.Test(t, func(t *testing.T) {
		w := NewWindow(3*forgetAtOnce, time.Minute, KeepLive, time.Now)
		for i := range 3 * forgetAtOnce {
			w.Take(strconv.Itoa(i), 1, 5)
		}
		rest(2 * forgetEvery)
		if w.Len() != 0 {
			t.Fatalf("%d keys left after a round", w.Len())
		}
	})
}

// A table nobody uses any more goes, whatever it still held.
func TestForgettingDoesNotKeepATable(t *testing.T) {
	forgets(t)
	w := NewWindow(10, 24*time.Hour, KeepLive, time.Now)
	w.Take("k", 1, 5)
	p := weak.Make(w)
	w = nil
	for range 10 {
		runtime.GC()
		if p.Value() == nil {
			return
		}
	}
	t.Fatal("the timer keeps the table")
}

// Forgetting beside requests, for -race: a lock that lasts stays, and in the
// end every list is empty.
func TestForgettingBesideRequests(t *testing.T) {
	c := newClock()
	var mu sync.Mutex
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return c.t }
	f := NewLockout(50, now)
	w := NewWindow(50, time.Second, EvictFree, now)
	b := NewBucket(50, 60, 5, now)
	for range 3 {
		f.Fail("held", 3, time.Hour, 24*time.Hour)
	}
	var asking, sweeping sync.WaitGroup
	stop := make(chan struct{})
	sweeping.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				f.forget(3)
				w.forget(3)
				b.forget(3)
				mu.Lock()
				c.t = c.t.Add(10 * time.Millisecond)
				mu.Unlock()
			}
		}
	})
	for g := range 4 {
		asking.Go(func() {
			for i := range 2000 {
				k := strconv.Itoa((g*7 + i) % 90)
				f.Fail(k, 3, time.Second, time.Second)
				f.Reserve("r"+k, 3, time.Second)
				f.Refund("r" + k)
				w.Take(k, 1, 3)
				b.Take(k)
				if i%50 == 0 {
					if _, locked := f.LockedFor("held", time.Second); !locked {
						t.Error("a lock was lost")
						return
					}
				}
			}
		})
	}
	asking.Wait()
	close(stop)
	sweeping.Wait()
	mu.Lock()
	c.t = c.t.Add(25 * time.Hour)
	mu.Unlock()
	for f.forget(100) == forgetMore || w.forget(100) == forgetMore || b.forget(100) == forgetMore {
	}
	if f.Len()+w.Len()+b.Len() != 0 || f.low != nil || f.age.n+f.locked.n+w.age.n+w.free.n+b.order.n != 0 {
		t.Fatal("something is left over")
	}
}
