package mail_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
)

// waitStats waits until so many deliveries went well and so many failed in the last hour.
func waitStats(t *testing.T, s *mail.Service, sent, failed int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		st := s.Stats()
		if st.SentLastHour == sent && st.FailedLastHour == failed {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%+v, want %d sent and %d failed", st, sent, failed)
		}
	}
}

// How often a message goes out follows from what the server said at its end: once it has been accepted nothing makes
// it go again, and neither does an end nobody heard; a refusal is tried again.
func TestAMessageGoesAgainOnlyWhenTheServerDidNotTakeIt(t *testing.T) {
	for _, c := range []struct {
		name         string
		fate         mailtest.Fate
		sent, failed int
		copies       int
	}{
		{"accepted, QUIT refused", mailtest.Fate{Quit: "421 too busy to say goodbye"}, 1, 0, 1},
		{"accepted, connection closed at QUIT", mailtest.Fate{DropQuit: true}, 1, 0, 1},
		{"accepted with another code of success", mailtest.Fate{Reply: "251 will forward"}, 1, 0, 1},
		{"accepted, the answer lost", mailtest.Fate{Drop: true}, 0, 1, 1},
		{"accepted, the answer not one", mailtest.Fate{Reply: "what?"}, 0, 1, 1},
		{"refused for now", mailtest.Fate{Refuse: true, Reply: "451 try later"}, 0, 3, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := mailtest.New(t, mailtest.Options{})
			srv.SetFate(func(string) mailtest.Fate { return c.fate })
			s := mail.New(mail.Options{Backoff: [2]time.Duration{5 * time.Millisecond, 5 * time.Millisecond}})
			s.Configure(settings(srv, mail.None))
			var e ended
			s.SetEnded(e.add)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go s.Run(ctx)
			if err := s.EnqueueDurable("", "", true, durable("a@example.test", "m1"), func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			if got := e.waitEnded(t, 1); got[0] != "m1" {
				t.Fatalf("%v", got)
			}
			waitStats(t, s, c.sent, c.failed)
			if n := len(srv.Messages()); n != c.copies || s.Waiting() != 0 {
				t.Fatalf("%d copies went out, %d wait; want %d and none", n, s.Waiting(), c.copies)
			}
		})
	}
}

// A test message whose goodbye fails was sent.
func TestATestMessageThatWasAcceptedIsASuccess(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	srv.SetFate(func(string) mailtest.Fate { return mailtest.Fate{DropQuit: true} })
	s := mail.New(mail.Options{})
	if err := s.Test(context.Background(), settings(srv, mail.None), msg("a@example.test")); err != nil {
		t.Fatal(err)
	}
	if st := s.LastStatus(); !st.OK {
		t.Fatalf("%+v", st)
	}
	srv.SetFate(func(string) mailtest.Fate { return mailtest.Fate{Drop: true} })
	if err := s.Test(context.Background(), settings(srv, mail.None), msg("a@example.test")); err == nil {
		t.Fatal("an end nobody heard counts as sent")
	}
	if st := s.LastStatus(); st.OK || !strings.Contains(st.Message, "accepted") {
		t.Fatalf("%+v", st)
	}
}
