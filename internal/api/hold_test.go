package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/store"
)

func hold(t *testing.T, a *acc) time.Time {
	t.Helper()
	now := a.clock.Now()
	if err := a.st.StartHold(context.Background(), store.Hold{Since: now, Backup: now}); err != nil {
		t.Fatal(err)
	}
	return now
}

// A restored site does not send the notices that waited in the backup before it is
// released; it sends what it queued itself, once.
func TestARestoredSiteHoldsTheMailOfTheBackup(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		ctx := context.Background()
		queue := func(id string, at time.Time) {
			t.Helper()
			err := store.InsertMailOutbox(ctx, a.st.Q(), store.MailOutboxRow{ID: id, Kind: mail.KindEmailChanged, Security: true, To: id + "@example.test",
				Subject: "s", Text: "t", HTML: "<p>t</p>", Queued: at})
			if err != nil {
				t.Fatal(err)
			}
		}
		since := hold(t, a)
		queue("backup", since.Add(-time.Hour))
		queue("handed", since.Add(-time.Hour))
		queue("since", since)
		if err := store.SetMailOutboxHanded(ctx, a.st.Q(), "handed", true); err != nil {
			t.Fatal(err)
		}
		b := newAcc(t, a.st, accOpts{})
		if got := srv.Wait(1); got[0].To != "since@example.test" {
			t.Fatalf("sent to %s", got[0].To)
		}
		waitOutbox(t, b, 2)
		settle()
		if n := countTo(srv, "backup@example.test"); n != 0 {
			t.Fatal("a notice of the backup was sent by itself")
		}
		// An administrator lets it go, with its mail.
		if _, err := a.st.ReleaseHold(ctx, true, b.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if err := b.auth.ReleaseMail(ctx, since); err != nil {
			t.Fatal(err)
		}
		waitOutbox(t, b, 0)
		settle()
		for to, want := range map[string]int{"backup": 1, "since": 1, "handed": 0} {
			if n := countTo(srv, to+"@example.test"); n != want {
				t.Errorf("%d messages to %s, want %d", n, to, want)
			}
		}
	})
}

// A restored site pushes nothing to GitHub Pages before it is released, neither at its
// start nor for a change; afterwards what is missing is pushed.
func TestARestoredSiteDoesNotPublishBeforeItIsReleased(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pagesOpts(), func(t *testing.T, a *acc) {
		e := pagesSetup(t, a, false)
		e.enable(t, e.target(nil))
		e.publish(t, "First", "first\n")
		eventually(t, "the first page", func() bool { return settled(t, e) && len(e.files()) > 0 })
		before := len(e.commits())
		hold(t, a)
		a.restart(t)
		e.publish(t, "Second", "second\n")
		time.Sleep(200 * time.Millisecond)
		a.h.SweepPages()
		if n := len(e.commits()); n != before {
			t.Fatalf("%d commits, there were %d: a held site published", n, before)
		}
		if _, err := a.st.ReleaseHold(context.Background(), false, a.clock.Now()); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the push after the release", func() bool { return len(e.commits()) > before })
	})
}
