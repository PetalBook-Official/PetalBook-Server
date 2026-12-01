package api_test

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
)

// The SSO rule's link takes its locks in the store's order (the personal
// home's usage row, then the organisation's, before the person's address):
// while another transaction holds the home's row, the link waits for it holding
// nothing else, so that transaction may still lock the person's address (here,
// with a lock_timeout, which a link holding the address's row first makes it
// run out).
func TestSSOAutoLinkLocksTheHomeRowBeforeTheAddress(t *testing.T) {
	t.Parallel()
	idp := autoLinkIDP(t)
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("SQLite has one writer: its transactions take turns anyway")
		}
		f := newAutoLinkFx(t, a, idp)
		vera := f.personal(t, "vera", "vera@acme.example", true, false)
		c := a.newClient("")
		at := idp.beginAt(t, c, "/api/auth/oidc/acme-sso/start", "/api/auth/oidc/acme-sso/callback", "vera", nil)
		ctx := context.Background()
		done := make(chan result, 1)
		err := a.st.Tx(ctx, func(q store.Q) error {
			if _, err := q.Exec(ctx, `INSERT INTO usage(kind, id, tenant_id) VALUES ('tenant', ?, ?)
				ON CONFLICT (kind, id, tenant_id) DO UPDATE SET people = usage.people`, store.DefaultTenantID, store.DefaultTenantID); err != nil {
				return err
			}
			go func() { done <- c.do("GET", at.cb, nil) }()
			select {
			case r := <-done:
				done <- r
				t.Errorf("the link did not wait for the home's row: %d %s", r.code, r.raw)
				return nil
			case <-time.After(300 * time.Millisecond):
			}
			if _, err := q.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
				return err
			}
			var one int
			return q.QueryRow(ctx, `SELECT 1 FROM user_emails WHERE user_id = ? FOR UPDATE`, vera).Scan(&one)
		})
		r := <-done
		if err != nil {
			t.Fatalf("the address was held by the waiting link: %v", err)
		}
		if r.code != 303 || signedInAs(t, c) != "vera" {
			t.Fatalf("the link after the wait: %d %s", r.code, r.raw)
		}
		if _, err := store.GetMembership(ctx, a.st.Q(), f.tenB, vera); err != nil {
			t.Fatal(err)
		}
	})
}
