package auth

import (
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// idleCodes are codes that are forgotten by themselves, as on a server that runs.
func idleCodes() *emailCodes {
	c := newEmailCodes(time.Now)
	c.forgets = func() bool { return true }
	return c
}

func (c *emailCodes) held() (codes, tickets int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.codes), len(c.tickets)
}

func TestAnIdleServerForgetsTheMailedCodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := idleCodes()
		c.put("a@example.org", "a@example.org", "123456")
		tok, _ := c.ticket(signupTicket{email: "b@example.org"}, 15*time.Minute)
		time.Sleep(5 * time.Minute)
		c.put("c@example.org", "c@example.org", "234567")
		time.Sleep(5*time.Minute - time.Second)
		synctest.Wait()
		if codes, tickets := c.held(); codes != 2 || tickets != 1 {
			t.Fatalf("%d codes and %d tickets while all last", codes, tickets)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if codes, tickets := c.held(); codes != 1 || tickets != 1 {
			t.Fatalf("%d codes and %d tickets after the first code is over", codes, tickets)
		}
		if _, ok := c.check("c@example.org", "c@example.org", "234567"); !ok || c.findTicket(tok) == nil {
			t.Fatal("a code or a ticket ended early")
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if codes, tickets := c.held(); codes+tickets != 0 {
			t.Fatalf("%d codes and %d tickets with nobody asking", codes, tickets)
		}
		c.put("d@example.org", "d@example.org", "345678") // what was emptied begins again
		time.Sleep(emailCodeTTL + 2*time.Minute)
		synctest.Wait()
		if codes, _ := c.held(); codes != 0 {
			t.Fatal("codes that were empty once are kept")
		}
	})
}

// A ticket that is put back is forgotten too, though nothing else is held.
func TestAnIdleServerForgetsATicketPutBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := idleCodes()
		c.restoreTicket("ticket", signupTicket{email: "a@example.org", expires: time.Now().Add(10 * time.Minute)})
		time.Sleep(12 * time.Minute)
		synctest.Wait()
		if _, tickets := c.held(); tickets != 0 {
			t.Fatal("the ticket is kept")
		}
	})
}

func TestAnIdleServerForgetsTheCodesOfTheStepUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newReverifyCodes(time.Now)
		c.forgets = func() bool { return true }
		held := func() int {
			c.mu.Lock()
			defer c.mu.Unlock()
			return len(c.m)
		}
		c.put("one", "123456", "a@example.org", "")
		time.Sleep(reverifyCodeTTL / 2)
		c.put("two", "234567", "b@example.org", "")
		time.Sleep(reverifyCodeTTL/2 + 2*time.Minute)
		synctest.Wait()
		if n := held(); n != 1 {
			t.Fatalf("%d codes after the first is over", n)
		}
		if _, ok := c.check("two", "234567"); !ok {
			t.Fatal("a code ended early")
		}
		c.put("three", "345678", "c@example.org", "")
		time.Sleep(reverifyCodeTTL + 2*time.Minute)
		synctest.Wait()
		if n := held(); n != 0 {
			t.Fatalf("%d codes with nobody asking", n)
		}
	})
}

// Forgetting beside requests, for -race.
func TestForgettingCodesBesideRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := idleCodes()
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := range 200 {
					addr := strconv.Itoa(g) + "." + strconv.Itoa(i) + "@example.org"
					c.put(addr, addr, "123456")
					tok, _ := c.ticket(signupTicket{email: addr}, 15*time.Minute)
					time.Sleep(time.Minute)
					if _, ok := c.check(addr, addr, "123456"); !ok || c.findTicket(tok) == nil {
						t.Error("a code or a ticket ended early")
						return
					}
				}
			})
		}
		wg.Wait()
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if codes, tickets := c.held(); codes+tickets != 0 {
			t.Fatalf("%d codes and %d tickets are left", codes, tickets)
		}
	})
}
