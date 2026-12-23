package api_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// While the notice of changed terms fills the queue and the mail server hangs on it, what a person asks for goes out
// at once: a code to sign in, a link to reset the password, the notice that the password was changed.
func TestMailAPersonWaitsForPassesAStuckNotice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		srv.SetFate(func(to string) mailtest.Fate {
			if to != "tang@example.test" {
				return mailtest.Fate{Hold: release, Refuse: true, Drop: true}
			}
			return mailtest.Fate{}
		})
		for i := range 100 {
			m := mail.Render(mail.KindTermsChanged, "en", mail.Vars{Site: "notes.example.test"})
			m.To = fmt.Sprintf("n%d@example.test", i)
			if err := auth.QueueMail(a.auth, store0, mail.KindTermsChanged, m); err != nil {
				t.Fatal(err)
			}
		}
		for end := time.Now().Add(5 * time.Second); srv.Connections() == 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		codeBegin(a.newClient(""), "tang@example.test").want(t, 202, "")
		mailedCode(t, a, srv, "tang@example.test", 1)
		forgot(a.newClient(""), "tang@example.test").want(t, 202, "")
		a.auth.NoteAccount(context.Background(), userNamed(t, a, "tang"), mail.NoticePasswordChanged, "en")
		srv.Wait(3)
		if n := countTo(srv, "tang@example.test"); n != 3 {
			t.Fatalf("%d messages, want the code, the link and the notice", n)
		}
	})
}

// The server stops between the hand-over of a notice and the mail server's answer: nobody can say whether it was
// accepted, and the next start does not send it again. One that was refused before the stop is sent.
func TestANoticeHandedOverWhenTheServerStoppedIsNotSentAgain(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "vera", "vera@example.test")
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		handed := make(chan struct{}, 10)
		srv.SetFate(func(string) mailtest.Fate {
			handed <- struct{}{}
			return mailtest.Fate{Hold: release, Drop: true}
		})
		a.auth.NoteAccount(context.Background(), userNamed(t, a, "vera"), mail.NoticePasswordChanged, "en")
		select {
		case <-handed:
		case <-time.After(5 * time.Second):
			t.Fatal("the notice was not handed over")
		}
		// The stop: the first service never hears the answer. The second one starts on the same database.
		srv.SetFate(nil)
		if err := store.InsertMailOutbox(context.Background(), a.st.Q(), store.MailOutboxRow{ID: "zz", Kind: mail.KindEmailChanged, Security: true, To: "waits@example.test",
			Subject: "s", Text: "t", HTML: "<p>t</p>", Queued: a.clock.Now()}); err != nil {
			t.Fatal(err)
		}
		b := newAcc(t, a.st, accOpts{})
		if got := lastTo(t, srv, "waits@example.test"); got.To == "" {
			t.Fatal("the notice that was not handed over was not sent")
		}
		waitOutbox(t, b, 0)
		settle()
		if n := countTo(srv, "vera@example.test"); n != 0 {
			t.Fatalf("the notice was sent again (%d)", n)
		}
	})
}
