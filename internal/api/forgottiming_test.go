package api_test

import (
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail"
)

// POST /api/password/forgot answers before it looks the account up, makes a
// link or queues a message: what it does for a known address happens after the
// answer, so the time to answer does not tell a known address from an unknown
// one. A mailer that blocks shows it: the answer comes while the message for a
// known account is held, and the message goes once it is let through.
func TestForgotAnswersBeforeAnyWorkForTheAccount(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		srv := fakeMail(t)
		root := a.setup("root", pw)
		enableMail(t, root, srv)
		verifiedUser(t, a, "tang", "tang@example.test")
		entered, release := make(chan struct{}, 1), make(chan struct{})
		auth.FailMail(a.auth, func(kind string) error {
			if kind == mail.KindReset {
				entered <- struct{}{}
				<-release
			}
			return nil
		})
		var once bool
		free := func() {
			if !once {
				once = true
				close(release)
			}
		}
		defer free()
		for _, login := range []string{"tang@example.test", "tang", "nobody@example.test", "nobody"} {
			done := make(chan int, 1)
			go func() {
				r := a.newClient("203.0.113.20").do("POST", "/api/password/forgot", map[string]any{"login": login, "lang": "en"})
				done <- r.code
			}()
			select {
			case code := <-done:
				if code != 202 {
					t.Fatalf("%s: %d", login, code)
				}
			case <-time.After(5 * time.Second):
				free()
				t.Fatalf("%s: the answer waited for the work of the account", login)
			}
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("no reset was queued for the known account")
		}
		free()
		srv.Wait(2) // both of tang's resets (the address and the username)
	})
}
