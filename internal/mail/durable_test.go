package mail_test

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

// ended records the ids the queue reports as finished with.
type ended struct {
	mu  sync.Mutex
	ids []string
}

func (e *ended) add(id string) { e.mu.Lock(); e.ids = append(e.ids, id); e.mu.Unlock() }
func (e *ended) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := append([]string(nil), e.ids...)
	sort.Strings(out)
	return out
}

// waitEnded waits until n ids were reported and then a moment more, so that a
// second report of one of them would show.
func (e *ended) waitEnded(t *testing.T, n int) []string {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); len(e.list()) < n && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	time.Sleep(50 * time.Millisecond)
	got := e.list()
	if len(got) != n {
		t.Fatalf("reported %v, want %d ids", got, n)
	}
	return got
}

func durable(to, id string) mail.Message {
	m := msg(to)
	m.ID = id
	return m
}

func TestADurableMessageIsReportedOnceWhenDelivered(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	s := mail.New(mail.Options{})
	s.Configure(settings(srv, mail.None))
	var e ended
	s.SetEnded(e.add)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	// A message without an id is never reported.
	if err := s.Enqueue(msg("b@example.test")); err != nil {
		t.Fatal(err)
	}
	srv.Wait(2)
	if got := e.waitEnded(t, 1); got[0] != "m1" {
		t.Fatalf("%v", got)
	}
}

func TestADurableMessageIsReportedOnceWhenGivenUp(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
	ck := &clk{t: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)}
	s := mail.New(mail.Options{Now: ck.Now, Backoff: [2]time.Duration{20 * time.Millisecond, 20 * time.Millisecond}})
	s.Configure(settings(srv, mail.None))
	var e ended
	s.SetEnded(e.add)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		// The clock moves on only when the failure is counted and the mail is back in the queue.
		requeued := 1
		if i == 2 {
			requeued = 0
		}
		for end := time.Now().Add(10 * time.Second); !(s.Stats().FailedLastHour == i+1 && s.Waiting() == requeued) && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		if i < 2 && len(e.list()) != 0 {
			t.Fatalf("reported after attempt %d: %v", i+1, e.list())
		}
		ck.Advance(time.Minute)
	}
	if got := e.waitEnded(t, 1); got[0] != "m1" {
		t.Fatalf("%v", got)
	}
}

func TestADurableMessageIsReportedOnceWhenItGrowsTooOld(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
	ck := &clk{t: time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)}
	s := mail.New(mail.Options{Now: ck.Now, Backoff: [2]time.Duration{time.Hour, time.Hour}})
	s.Configure(settings(srv, mail.None))
	var e ended
	s.SetEnded(e.add)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !(s.Stats().FailedLastHour == 1 && s.Waiting() == 1) && time.Now().Before(end); time.Sleep(time.Millisecond) {
	}
	if len(e.list()) != 0 {
		t.Fatalf("reported while waiting: %v", e.list())
	}
	ck.Advance(mail.MaxAge + time.Minute)
	s.Enqueue(msg("poke@example.test")) // wakes the loop, which drops what is too old
	if got := e.waitEnded(t, 1); got[0] != "m1" {
		t.Fatalf("%v", got)
	}
}

func TestADurableMessageIsReportedOnceWhenDropped(t *testing.T) {
	s := mail.New(mail.Options{})
	s.Configure(mail.Settings{Enabled: true, Host: "127.0.0.1", Port: 1, Security: mail.None, From: "a@example.test"})
	s.SetTenant("t1", &mail.Settings{Enabled: true, Host: "127.0.0.1", Port: 1, Security: mail.None, From: "t@example.test"})
	var e ended
	s.SetEnded(e.add)
	// Nothing runs, so everything waits.
	for _, c := range []struct{ route, id string }{{"", "site1"}, {"", "site2"}, {"t1", "ten1"}} {
		if err := s.EnqueueDurable(c.route, "", true, durable("a@example.test", c.id), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.EnqueueVia("", "", true, msg("a@example.test")); err != nil { // no id
		t.Fatal(err)
	}
	s.SetTenant("t1", nil)
	if got := e.waitEnded(t, 1); got[0] != "ten1" {
		t.Fatalf("%v", got)
	}
	s.Configure(mail.Settings{})
	if got := e.waitEnded(t, 3); got[0] != "site1" || got[1] != "site2" || got[2] != "ten1" {
		t.Fatalf("%v", got)
	}
	s.Configure(mail.Settings{})
	e.waitEnded(t, 3)
}

func TestAMessageTheQueueRefusesIsNotKept(t *testing.T) {
	s := mail.New(mail.Options{})
	s.Configure(mail.Settings{Enabled: true, Host: "127.0.0.1", Port: 1, Security: mail.None, From: "a@example.test"})
	var e ended
	s.SetEnded(e.add)
	kept := 0
	keep := func() error { kept++; return nil }
	for i := 0; i < mail.MaxQueue; i++ {
		if err := s.Enqueue(msg("a@example.test")); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), keep); !errors.Is(err, mail.ErrQueueFull) {
		t.Fatal(err)
	}
	if err := s.EnqueueDurable("t-none", "", true, durable("a@example.test", "m2"), keep); !errors.Is(err, mail.ErrNotEnabled) {
		t.Fatal(err)
	}
	if kept != 0 || len(e.list()) != 0 {
		t.Fatalf("kept %d, reported %v", kept, e.list())
	}
}

// The row is written before the message can be delivered, so that its removal
// can never come before it; a failed write does not stop the send.
func TestAMessageIsKeptBeforeItIsDeliveredAndAFailedWriteDoesNotStopIt(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	s := mail.New(mail.Options{})
	s.Configure(settings(srv, mail.None))
	var e ended
	s.SetEnded(e.add)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)

	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { <-release; return nil })
	}()
	time.Sleep(100 * time.Millisecond)
	if n := len(srv.Messages()); n != 0 {
		t.Fatalf("delivered before it was kept (%d)", n)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	srv.Wait(1)
	e.waitEnded(t, 1)

	// The write fails: the mail goes, and nothing is reported (there is no row to remove).
	if err := s.EnqueueDurable("", "", true, durable("b@example.test", "m2"), func() error { return errors.New("disk full") }); err != nil {
		t.Fatal(err)
	}
	srv.Wait(2)
	if got := e.waitEnded(t, 1); got[0] != "m1" {
		t.Fatalf("%v", got)
	}
}

// A message dropped while its row is being written is reported once, after the write.
func TestAMessageDroppedWhileItsRowIsWrittenIsReportedAfterTheWrite(t *testing.T) {
	s := mail.New(mail.Options{})
	s.Configure(mail.Settings{Enabled: true, Host: "127.0.0.1", Port: 1, Security: mail.None, From: "a@example.test"})
	var e ended
	s.SetEnded(e.add)
	inWrite, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { close(inWrite); <-release; return nil })
	}()
	<-inWrite
	s.Configure(mail.Settings{}) // drops it
	if len(e.list()) != 0 {
		t.Fatalf("reported before the row was written: %v", e.list())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := e.waitEnded(t, 1); got[0] != "m1" {
		t.Fatalf("%v", got)
	}
}
