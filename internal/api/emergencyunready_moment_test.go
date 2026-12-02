package api_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/auth"
	"petalbook.app/server/internal/store"
)

// Two emergency accounts that stop being ready at the same moment are one notice to the other administrators,
// not one for each. The two changes are made together and each is held, after its own commit, until the other has
// made its change too: so each, asking whether another account is ready, finds none, as in the narrow window
// where two commits land before either looks.
func TestBothEmergencyAccountsLosingReadinessAtTheSameMomentAreOneNotice(t *testing.T) {
	t.Parallel()
	eachAccounts(t, providersOpts(), func(t *testing.T, a *acc) {
		if a.st.Dialect() != store.Postgres {
			t.Skip("SQLite has one writer: its transactions take turns anyway")
		}
		f := newEmFx(t, a)
		srv := fakeMail(t)
		enableMail(t, f.root, srv)
		if _, err := store.SetPrimaryEmail(context.Background(), a.st.Q(), f.ids["adm-b3"], "adm-b3@acme.example", true, "", store.PrimaryOpts{}); err != nil {
			t.Fatal(err)
		}
		a.auth.Forget(f.ids["adm-b3"])
		f.emergency(t, f.admB, "adm-b", true).want(t, 200, "")
		f.emergency(t, f.admB, "adm-b2", true).want(t, 200, "")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/signin.ssoOnly", map[string]any{"value": true}).want(t, 200, "")
		em := f.signIn(t, "adm-b")
		acct := em.do("GET", "/api/account", nil, tenantHeader, store.DefaultTenantID).want(t, 200, "")
		pk := acct.body["passkeys"].([]any)[0].(map[string]any)["id"].(string)
		// Both calls wait for each other once their own change is made.
		var arrived sync.WaitGroup
		arrived.Add(2)
		auth.OnEmergencyLost(a.auth, func(string) {
			arrived.Done()
			arrived.Wait()
		})
		done := make(chan result, 2)
		go func() { done <- em.do("DELETE", "/api/account/passkeys/"+pk, nil, tenantHeader, store.DefaultTenantID) }()
		go func() {
			done <- f.root.do("PATCH", "/api/users/"+f.ids["adm-b2"], map[string]any{"disabled": true})
		}()
		for range 2 {
			if r := <-done; r.code != 200 && r.code != 204 {
				t.Fatalf("%d %s", r.code, r.raw)
			}
		}
		if got := f.notices(t, "emergency_unready"); got["adm-b3"] != 1 {
			t.Fatalf("the notifications: %v", got)
		}
		lastTo(t, srv, "adm-b3@acme.example")
		srv.Quiet(300 * time.Millisecond)
		if n := countTo(srv, "adm-b3@acme.example"); n != 1 {
			t.Fatalf("%d mails", n)
		}
	})
}
