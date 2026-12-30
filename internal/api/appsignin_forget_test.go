package api

import (
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"petalbook.app/server/internal/auth"
)

// idleAttempts are attempts that forget by themselves, as on a server that runs.
func idleAttempts() *appAttempts {
	l := newAppAttempts(time.Now)
	l.forgets = func() bool { return true }
	return l
}

func (l *appAttempts) held() (attempts, addresses, ids, links int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m), len(l.of), len(l.byID), len(l.links)
}

func begun(l *appAttempts, secret, addr string) *appAttempt {
	now := time.Now()
	a := &appAttempt{addr: addr, id: "id " + secret, expires: now.Add(auth.SignInLifetime)}
	l.put(secret, a, now)
	return a
}

func TestAnIdleServerForgetsTheSignInsOfApps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := idleAttempts()
		begun(l, "first", "192.0.2.1").inUse.Store(true)
		l.putLink("device", &appLink{ticket: "t", expires: time.Now().Add(appLinkTTL)}, time.Now())
		time.Sleep(20 * time.Minute)
		begun(l, "second", "192.0.2.2")
		time.Sleep(10*time.Minute - time.Second)
		synctest.Wait()
		if m, of, ids, links := l.held(); m != 2 || of != 2 || ids != 2 || links != 0 {
			t.Fatalf("%d attempts, %d addresses, %d ids, %d links while both sign-ins last", m, of, ids, links)
		}
		if l.get("first", time.Now()) == nil {
			t.Fatal("a sign-in ended early")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if m, of, ids, _ := l.held(); m != 1 || of != 1 || ids != 1 {
			t.Fatalf("%d attempts, %d addresses, %d ids after the first is over", m, of, ids)
		}
		if l.get("second", time.Now()) == nil {
			t.Fatal("the second sign-in ended with the first")
		}
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if m, of, ids, _ := l.held(); m+of+ids != 0 {
			t.Fatalf("%d attempts, %d addresses, %d ids with nobody asking", m, of, ids)
		}
		begun(l, "later", "192.0.2.3") // what was emptied begins again
		time.Sleep(auth.SignInLifetime + 2*time.Minute)
		synctest.Wait()
		if m, _, _, _ := l.held(); m != 0 {
			t.Fatal("attempts that were empty once are kept")
		}
	})
}

// Forgetting beside requests, for -race.
func TestForgettingSignInsBesideRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := idleAttempts()
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := range 200 {
					s := strconv.Itoa(g) + "/" + strconv.Itoa(i)
					begun(l, s, "192.0.2."+strconv.Itoa(i%50))
					l.putLink(s, &appLink{ticket: "t", expires: time.Now().Add(appLinkTTL)}, time.Now())
					time.Sleep(time.Minute)
					if l.get(s, time.Now()) == nil || l.named("id "+s, time.Now()) == nil || l.takeLink(s, "t", time.Now()) == nil {
						t.Error("a sign-in or a link ended early")
						return
					}
				}
			})
		}
		wg.Wait()
		time.Sleep(auth.SignInLifetime + 2*time.Minute)
		synctest.Wait()
		if m, of, ids, links := l.held(); m+of+ids+links != 0 {
			t.Fatalf("%d attempts, %d addresses, %d ids, %d links are left", m, of, ids, links)
		}
	})
}
