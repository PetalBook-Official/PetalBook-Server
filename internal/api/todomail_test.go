package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// queueReminder hands a reminder email to the mail queue as the scheduler does: its row first, then the message.
func queueReminder(t *testing.T, a *acc, to string) {
	t.Helper()
	ctx := context.Background()
	n, err := a.auth.PrepareMail(ctx, store0, mail.KindTodoReminder, "en-US", to, mail.Vars{Todo: &mail.TodoMail{
		List: a.public + "/todos", Items: []mail.TodoItem{{Title: "Water the plants", At: a.clock.Now(), Zone: "UTC", Link: a.public + "/todos"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if n.Row() == nil {
		t.Fatal("the reminder is not kept in the outbox")
	}
	if err := store.InsertMailOutbox(ctx, a.st.Q(), *n.Row()); err != nil {
		t.Fatal(err)
	}
	if err := n.Send(); err != nil {
		t.Fatal(err)
	}
}

func askForDeletion(t *testing.T, a *acc, name string) {
	t.Helper()
	now := a.clock.Now()
	if err := store.ScheduleAccountDeletion(context.Background(), a.st.Q(), userNamed(t, a, name).ID, now, now.Add(7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// refusedOnce waits until the mail server refused n messages and they wait for their next attempt.
func refusedOnce(t *testing.T, a *acc, n int) {
	t.Helper()
	var st mail.Stats
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		v, err := a.auth.GetMail(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st = v.Queue; st.FailedLastHour == n && st.Waiting == n {
			return
		}
	}
	t.Fatalf("the messages do not wait for another attempt: %+v", st)
}

// A reminder that waits for its next attempt when the person asks for their account to be deleted is dropped, and so
// is its row: its link leads to a sign-in, which would cancel the deletion. Another person's still goes, and so does
// a notice of another kind to the same person.
func TestAReminderInTheMailQueueIsDroppedOnceADeletionIsAskedFor(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{mod: func(c *auth.Config) { c.Mail.Backoff = [2]time.Duration{20 * time.Millisecond, 20 * time.Millisecond} }}, func(t *testing.T, a *acc) {
		srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "vera", "Vera@example.test")
		verifiedUser(t, a, "omar", "omar@example.test")
		queueReminder(t, a, "Vera@example.test")
		queueReminder(t, a, "omar@example.test")
		a.auth.NoteAccount(context.Background(), userNamed(t, a, "vera"), mail.NoticePasswordChanged, "en")
		refusedOnce(t, a, 3)
		askForDeletion(t, a, "vera")
		srv.SetFailData("")
		a.clock.Advance(time.Second)
		srv.Wait(2)
		waitOutbox(t, a, 0)
		settle()
		if v, o := countTo(srv, "Vera@example.test"), countTo(srv, "omar@example.test"); v != 1 || o != 1 {
			t.Fatalf("%d to the person who leaves (want the notice only), %d to the other", v, o)
		}
		for _, m := range srv.Messages() {
			if m.To == "Vera@example.test" && m.Subject == lastTo(t, srv, "omar@example.test").Subject {
				t.Fatalf("the reminder was sent: %s", m.Subject)
			}
		}
	})
}

// The same after a restart: a reminder kept in the outbox is not sent to a person whose deletion waits. One whose
// deletion was cancelled gets it.
func TestAKeptReminderIsNotSentAfterARestartWhileADeletionWaits(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "vera", "vera@example.test")
		verifiedUser(t, a, "omar", "omar@example.test")
		queueReminder(t, a, "vera@example.test")
		queueReminder(t, a, "omar@example.test")
		refusedOnce(t, a, 2)
		askForDeletion(t, a, "vera")
		askForDeletion(t, a, "omar")
		if _, ok, err := store.CancelAccountDeletion(context.Background(), a.st.Q(), userNamed(t, a, "omar").ID); !ok || err != nil {
			t.Fatalf("%v %v", ok, err)
		}
		// The first service is not asked to stop: its clock never moves, so it tries nothing again.
		srv.SetFailData("")
		b := newAcc(t, a.st, accOpts{})
		srv.Wait(1)
		waitOutbox(t, b, 0)
		settle()
		if v, o := countTo(srv, "vera@example.test"), countTo(srv, "omar@example.test"); v != 0 || o != 1 {
			t.Fatalf("%d to the person who leaves, %d to the one who came back", v, o)
		}
	})
}
