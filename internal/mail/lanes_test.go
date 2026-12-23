package mail_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

func urgent(to string, u mail.Urgency) mail.Message {
	m := msg(to)
	m.Urgency = u
	return m
}

// hang makes the server hang on every message to one of these addresses until the test ends; it says when it has one.
func hang(t *testing.T, srv *mailtest.Server, to ...string) (holds chan string) {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	holds = make(chan string, 100)
	srv.SetFate(func(a string) mailtest.Fate {
		if !slices.Contains(to, a) {
			return mailtest.Fate{}
		}
		holds <- a
		return mailtest.Fate{Hold: release, Refuse: true, Drop: true}
	})
	return holds
}

func waitHold(t *testing.T, holds chan string) {
	t.Helper()
	select {
	case <-holds:
	case <-time.After(5 * time.Second):
		t.Fatal("the message was not handed over")
	}
}

// What hangs in one lane holds nothing in another, by the site's sender and by a tenant's own; and among what a
// person waits for one that hangs does not hold the next.
func TestAMessageThatHangsHoldsOnlyItsLane(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	holds := hang(t, srv, "ordinary@example.test", "soon@example.test", "now@example.test")
	s := mail.New(mail.Options{})
	s.Configure(settings(srv, mail.None))
	c := settings(srv, mail.None)
	s.SetTenant("TENANT0001", &c)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	add := func(route, to string, u mail.Urgency) {
		t.Helper()
		if err := s.EnqueueVia(route, route, u != mail.Ordinary, urgent(to, u)); err != nil {
			t.Fatal(err)
		}
	}
	add("", "ordinary@example.test", mail.Ordinary)
	for i := range 100 {
		add("", fmt.Sprintf("n%d@example.test", i), mail.Ordinary)
	}
	waitHold(t, holds)
	add("", "invite@example.test", mail.UrgencySoon)
	srv.Wait(1)
	add("", "soon@example.test", mail.UrgencySoon)
	add("", "now@example.test", mail.UrgencyNow)
	waitHold(t, holds)
	waitHold(t, holds)
	add("", "code@example.test", mail.UrgencyNow)
	srv.Wait(2)
	add("TENANT0001", "ordinary@example.test", mail.Ordinary)
	waitHold(t, holds)
	add("TENANT0001", "invite2@example.test", mail.UrgencySoon)
	got := srv.Wait(3)
	if len(got) != 3 || got[0].To != "invite@example.test" || got[1].To != "code@example.test" || got[2].To != "invite2@example.test" {
		t.Fatalf("%+v", got)
	}
}

// Stopping while the mail server hangs: before the hand-over the message stays kept, for the next start; after it the
// answer is waited for a moment, and the message is finished with whether or not it comes.
func TestStoppingWhileAMessageIsBeingSent(t *testing.T) {
	run := func(t *testing.T, port int, sent func()) (*ended, *claims, time.Duration) {
		s := mail.New(mail.Options{})
		s.Configure(mail.Settings{Enabled: true, Host: "127.0.0.1", Port: port, Security: mail.None, From: "a@example.test"})
		e, c := &ended{}, &claims{}
		s.SetEnded(e.add)
		s.SetClaim(c.set)
		if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		sent()
		start := time.Now()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("it did not stop")
		}
		return e, c, time.Since(start)
	}
	t.Run("before the hand-over", func(t *testing.T) {
		port, conns := tarpit(t)
		e, c, d := run(t, port, func() {
			for end := time.Now().Add(5 * time.Second); conns.Load() == 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
			}
		})
		if len(e.list()) != 0 || len(c.list()) != 0 || d > 2*time.Second {
			t.Fatalf("reported %v, claimed %v, took %v", e.list(), c.list(), d)
		}
	})
	t.Run("after the hand-over", func(t *testing.T) {
		srv := mailtest.New(t, mailtest.Options{})
		holds := hang(t, srv, "a@example.test")
		e, c, d := run(t, srv.Port(), func() { waitHold(t, holds) })
		// The caller of Run (auth.Service.Run) waits 5 seconds for it.
		if !slices.Equal(e.list(), []string{"m1"}) || !slices.Equal(c.list(), []string{"m1 true"}) || d > 4500*time.Millisecond {
			t.Fatalf("reported %v, claimed %v, took %v", e.list(), c.list(), d)
		}
	})
}

// claims records what SetClaim's function was told; fail makes the next ones fail.
type claims struct {
	mu   sync.Mutex
	said []string
	fail int
}

func (c *claims) set(id string, claimed bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail > 0 {
		c.fail--
		return errors.New("disk full")
	}
	c.said = append(c.said, fmt.Sprint(id, " ", claimed))
	return nil
}
func (c *claims) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.said)
}

// A kept message is claimed before the server has it, the claim is taken back when it was refused, and one that cannot
// be claimed is not sent until it can, without the mail server being blamed.
func TestAKeptMessageIsClaimedBeforeItIsHandedOver(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	c := &claims{fail: mail.MaxAttempts} // as often as a mail server may refuse it: these are not its refusals
	refuse := true
	srv.SetFate(func(string) mailtest.Fate {
		if said := c.list(); len(said) == 0 || said[len(said)-1] != "m1 true" {
			t.Errorf("handed over unclaimed: %v", c.list())
		}
		f := mailtest.Fate{}
		if refuse {
			f = mailtest.Fate{Refuse: true, Reply: "451 try later"}
		}
		refuse = false
		return f
	})
	s := mail.New(mail.Options{Backoff: [2]time.Duration{5 * time.Millisecond, 5 * time.Millisecond}})
	s.Configure(settings(srv, mail.None))
	var e ended
	s.SetEnded(e.add)
	s.SetClaim(c.set)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	e.waitEnded(t, 1)
	waitStats(t, s, 1, 1)
	// A claim that failed may have been written all the same, so it is taken back too.
	got := slices.Compact(c.list())
	if len(got) > 0 && got[0] == "m1 false" {
		got = got[1:]
	}
	if !slices.Equal(got, []string{"m1 true", "m1 false", "m1 true"}) || len(srv.Messages()) != 1 {
		t.Fatalf("%v, %d messages", got, len(srv.Messages()))
	}
}
