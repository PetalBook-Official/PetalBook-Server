package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/mail/mailtest"
	"petalbook.app/server/internal/store"
)

// fakeMail is the SMTP server of a test: in this process, on a loopback
// port. Nothing in these tests can reach any other mail server.
// fakeMail is a mail server that keeps all but the mail about a new device: a client that signs in may cause one beside
// the mails a test counts, at any moment after. The tests of that mail use fakeMailOfAll.
func fakeMail(t *testing.T) *mailtest.Server {
	return mailtest.New(t, mailtest.Options{Leave: aboutNewDevice})
}

func fakeMailOfAll(t *testing.T) *mailtest.Server { return mailtest.New(t, mailtest.Options{}) }

func aboutNewDevice(m mailtest.Message) bool {
	return m.Subject == "A new device signed in to your account" || m.Subject == "新设备登录了你的账号"
}

// enableMail points the server's mail at the fake and switches it on.
func enableMail(t *testing.T, root *client, srv *mailtest.Server) {
	t.Helper()
	root.do("PUT", "/api/admin/mail", map[string]any{"enabled": true, "host": srv.Host(), "port": srv.Port(), "security": "none",
		"from": "notes@example.test", "fromName": "Notes"}).want(t, 200, "")
}

// openRegistration enables mail and opens registration at the site.
func openRegistration(t *testing.T, root *client, srv *mailtest.Server) {
	t.Helper()
	enableMail(t, root, srv)
	root.do("PUT", "/api/admin/settings/registration.mode", map[string]any{"value": "open"}).want(t, 200, "")
}

// verifiedUser makes an account with a verified address and a password.
func verifiedUser(t *testing.T, a *acc, username, email string) {
	t.Helper()
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Role: "member", Password: pw, Email: email, EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
}

// lastTo is the last message to an address. The mail queue delivers after the
// request that queued it has been answered, so it waits (up to 5 seconds) for
// the address's first message; a caller that needs a later one waits for it
// first (srv.Wait).
func lastTo(t *testing.T, srv *mailtest.Server, to string) mailtest.Message {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var found *mailtest.Message
		for _, m := range srv.Messages() {
			m := m
			if m.To == to {
				found = &m
			}
		}
		if found != nil {
			return *found
		}
		if time.Now().After(end) {
			t.Fatalf("no message to %s", to)
		}
	}
}

func countTo(srv *mailtest.Server, to string) int {
	n := 0
	for _, m := range srv.Messages() {
		if m.To == to {
			n++
		}
	}
	return n
}

// settle waits a moment so a message that should not be sent has the time to be.
func settle() { time.Sleep(60 * time.Millisecond) }

func rowCount(t *testing.T, a *acc, query string, args ...any) int {
	t.Helper()
	var n int
	q := a.st.Q()
	if err := q.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func auditKinds(t *testing.T, root *client, kind string) []any {
	t.Helper()
	r := root.do("GET", "/api/admin/audit?kind="+kind, nil).want(t, 200, "")
	items, _ := r.body["items"].([]any)
	return items
}

func contains(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

var _ = store.DefaultTenantID

// unverifiedUser makes an account with an address it has not proved (what an
// administrator sets) and a password.
func unverifiedUser(t *testing.T, a *acc, username, email string) {
	t.Helper()
	if _, err := a.auth.CreateUser(context.Background(), auth.CreateParams{Username: username, Role: "member", Password: pw, Email: email}); err != nil {
		t.Fatal(err)
	}
}

// unproved gives the signed-in account of c a primary address it has not
// proved, as the legacy and administrators' ways leave one: a primary it holds
// stays as another address while it may have several. (A person's own typed
// address waits for its link.)
func (c *client) unproved(email string) {
	c.a.t.Helper()
	ctx := context.Background()
	u := c.do("GET", "/api/account", nil).want(c.a.t, 200, "").user()
	id := u["id"].(string)
	keep := u["emailVerified"] == true && c.a.auth.MultipleEmails(ctx, store.DefaultTenantID)
	if _, err := store.SetPrimaryEmail(ctx, c.a.st.Q(), id, email, false, "", store.PrimaryOpts{KeepOld: keep, Now: c.a.clock.Now()}); err != nil {
		c.a.t.Fatal(err)
	}
	c.a.auth.UserChanged(id)
}
