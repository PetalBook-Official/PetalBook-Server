package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

func outboxRows(t *testing.T, a *acc) int {
	return rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox`)
}

// waitOutbox waits until the table has n rows.
func waitOutbox(t *testing.T, a *acc, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if outboxRows(t, a) == n {
			return
		}
	}
	t.Fatalf("the outbox has %d rows, want %d", outboxRows(t, a), n)
}

func userNamed(t *testing.T, a *acc, name string) store.User {
	t.Helper()
	us, err := a.auth.Users(context.Background(), store.AllTenants())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range us {
		if u.Username == name {
			return u
		}
	}
	t.Fatalf("no user %s", name)
	return store.User{}
}

// A notice that waits while the mail server is down survives a restart (a new
// service on the same database) and is delivered once; a message that carries a
// link is never written to the database, so it does not; and the notice is not
// charged to the tenant's day a second time.
func TestANoticeSurvivesARestartAndAMessageWithALinkDoesNot(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := mailtest.New(t, mailtest.Options{FailData: "451 try later"})
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "vera", "vera@example.test")
		// A link mail (the verification of root's address) and a notice (the password was changed).
		root.do("PATCH", "/api/account", map[string]any{"email": "root@example.test"}).want(t, 200, "")
		root.do("POST", "/api/account/email/verify", map[string]any{}).want(t, 202, "")
		a.auth.NoteAccount(context.Background(), userNamed(t, a, "vera"), mail.NoticePasswordChanged, "en")
		for end := time.Now().Add(5 * time.Second); srv.Connections() < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		}
		if srv.Connections() < 2 {
			t.Fatalf("both were not tried: %d connections", srv.Connections())
		}
		if got := rowCount(t, a, `SELECT COUNT(*) FROM mail_outbox WHERE kind = 'account_notice'`); got != 1 {
			t.Fatalf("%d notices kept", got)
		}
		if got := outboxRows(t, a); got != 1 {
			t.Fatalf("%d rows, the message with a link must not be one", got)
		}
		if err := a.h.FlushUsage(context.Background()); err != nil {
			t.Fatal(err)
		}
		before := dayRows(t, a, store0)["mail"]
		if before < 2 {
			t.Fatalf("counted %d", before)
		}

		// The server restarts, and the mail server is back. (The first service is not asked to
		// stop: its retries wait for a minute of its own clock, which this test never moves.)
		srv.SetFailData("")
		b := newAcc(t, a.st, accOpts{})
		got := srv.Wait(1)
		if got[0].To != "vera@example.test" {
			t.Fatalf("sent to %s", got[0].To)
		}
		waitOutbox(t, b, 0)
		settle()
		if n := countTo(srv, "vera@example.test"); n != 1 {
			t.Fatalf("the notice was sent %d times", n)
		}
		if n := countTo(srv, "root@example.test"); n != 0 {
			t.Fatalf("a message with a link was sent after the restart")
		}
		if err := b.h.FlushUsage(context.Background()); err != nil {
			t.Fatal(err)
		}
		if after := dayRows(t, b, store0)["mail"]; after != before {
			t.Fatalf("counted %d before the restart and %d after: the notice was charged again", before, after)
		}
	})
}

// A notice queued a day or more before the restart is not sent, and its row is gone; a younger one is.
func TestANoticeOlderThanADayIsNotSentAfterARestart(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		ctx := context.Background()
		now := a.clock.Now()
		for _, r := range []struct {
			id, to string
			age    time.Duration
		}{{"old", "old@example.test", 25 * time.Hour}, {"new", "new@example.test", 23 * time.Hour}} {
			err := store.InsertMailOutbox(ctx, a.st.Q(), store.MailOutboxRow{ID: r.id, Kind: mail.KindEmailChanged, Security: true, To: r.to,
				Subject: "s", Text: "t", HTML: "<p>t</p>", Queued: now.Add(-r.age)})
			if err != nil {
				t.Fatal(err)
			}
		}
		b := newAcc(t, a.st, accOpts{})
		got := srv.Wait(1)
		if got[0].To != "new@example.test" {
			t.Fatalf("sent to %s", got[0].To)
		}
		waitOutbox(t, b, 0)
		settle()
		if n := countTo(srv, "old@example.test"); n != 0 {
			t.Fatal("a notice older than a day was sent")
		}
	})
}

// A notice whose mail was switched off meanwhile is dropped at the start, as the live queue drops it, and its row goes.
func TestANoticeIsDroppedAfterARestartWhenMailIsOff(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		root.do("PUT", "/api/admin/mail", map[string]any{"enabled": false}).want(t, 200, "")
		err := store.InsertMailOutbox(context.Background(), a.st.Q(), store.MailOutboxRow{ID: "n1", Kind: mail.KindEmailChanged, Security: true, To: "x@example.test",
			Subject: "s", Text: "t", HTML: "<p>t</p>", Queued: a.clock.Now()})
		if err != nil {
			t.Fatal(err)
		}
		b := newAcc(t, a.st, accOpts{})
		waitOutbox(t, b, 0)
		srv.Quiet(100 * time.Millisecond)
	})
}
