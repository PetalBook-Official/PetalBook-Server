package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// deleteOwnPasskeys deletes every passkey of the session's account, as the person.
func deleteOwnPasskeys(t *testing.T, c *client) {
	t.Helper()
	acct := c.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
	for _, pk := range acct.body["passkeys"].([]any) {
		c.do("DELETE", "/api/account/passkeys/"+pk.(map[string]any)["id"].(string), nil, tenantHeader, store.DefaultTenantID).want(t, 204, "")
	}
}

// The organisation's other administrators are mailed that its emergency account
// stopped being ready once an hour at most for that account: an account that
// adds a passkey and deletes it again and again does not mail them each time.
// Each time is still written in the app (a notification) and in the audit.
func TestAnEmergencyAccountLosingReadinessAgainAndAgainMailsOnceAnHour(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		f := newEmFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), f.ids["adm-b2"], "adm-b2@acme.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.ids["adm-b2"])
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		mails := func() int {
			n := 0
			for _, m := range srv.Messages() {
				if m.To == "adm-b2@acme.example" {
					n++
				}
			}
			return n
		}
		deleteOwnPasskeys(t, em)
		lastTo(t, srv, "adm-b2@acme.example")
		for range 2 {
			em.register(t, newVKey(f.ids["adm-b"]), "again").want(t, 201, "")
			deleteOwnPasskeys(t, em)
		}
		srv.Quiet(300 * time.Millisecond)
		if n := mails(); n != 1 {
			t.Fatalf("%d mails in the hour", n)
		}
		if got := f.notices(t, "emergency_unready"); got["adm-b2"] != 3 {
			t.Fatalf("the notifications: %v", got)
		}
		// An hour on, the next one is mailed.
		a.clock.Advance(61 * time.Minute)
		em = f.signIn(t, "adm-b")
		em.register(t, newVKey(f.ids["adm-b"]), "again").want(t, 201, "")
		deleteOwnPasskeys(t, em)
		for end := time.Now().Add(5 * time.Second); mails() < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		}
		if n := mails(); n != 2 {
			t.Fatalf("%d mails after an hour", n)
		}
	})
}

// Both emergency accounts of an organisation stopping being ready at the same
// time are told: each change judged, before it was made, that the other was
// still ready, and the last to finish sees that none is. Here the person's own
// deletion of their passkey waits (on PostgreSQL, for a transaction that holds
// the row) while a site administrator disables the other emergency account.
func TestBothEmergencyAccountsLosingReadinessAtOnceIsTold(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("SQLite has one writer: its transactions take turns anyway")
		}
		f := newEmFx(t, a)
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		acct := em.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		pk := acct.body["passkeys"].([]any)[0].(map[string]any)["id"].(string)
		ctx := context.Background()
		done := make(chan result, 1)
		err := a.st.Tx(ctx, func(q store.Q) error {
			if _, err := q.Exec(ctx, `SELECT 1 FROM passkeys WHERE id = ? FOR UPDATE`, pk); err != nil {
				return err
			}
			go func() {
				done <- em.do("DELETE", "/api/account/passkeys/"+pk, nil, tenantHeader, store.DefaultTenantID)
			}()
			select {
			case r := <-done:
				done <- r
				t.Errorf("the deletion did not wait: %d %s", r.code, r.raw)
			case <-time.After(300 * time.Millisecond):
			}
			f.root.do("PATCH", "/api/users/"+f.ids["adm-b2"], map[string]any{"disabled": true}).want(t, 200, "")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		(<-done).want(t, 204, "")
		if got := f.notices(t, "emergency_unready"); got["adm-b3"] != 1 {
			t.Fatalf("the notifications: %v", got)
		}
	})
}
