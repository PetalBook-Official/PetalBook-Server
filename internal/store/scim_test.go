package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func mkOrg(t *testing.T, st *store.Store, id string) {
	t.Helper()
	now := time.Now().UTC()
	if err := store.InsertTenant(ctx, st.Q(), store.Tenant{ID: id, Slug: id, Name: id, Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
}

// An organisation has five tokens at most, counted in the transaction of the insert: six made at once leave five.
func TestAnOrganisationHasAtMostFiveSCIMTokens(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkOrg(t, st, "ORG1")
		mkOrg(t, st, "ORG2")
		var wg sync.WaitGroup
		results := make([]error, 8)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = store.InsertSCIMToken(ctx, st.Q(), store.SCIMToken{ID: fmt.Sprint("T", i), TenantID: "ORG1", Name: "n", Prefix: "pbs_x", Hash: fmt.Sprint("h", i), Created: time.Now()})
			}()
		}
		wg.Wait()
		ok := 0
		for _, err := range results {
			if err == nil {
				ok++
			} else if err != store.ErrSCIMTokenLimit {
				t.Fatal(err)
			}
		}
		if ok != 5 {
			t.Fatalf("%d tokens were made", ok)
		}
		// Another organisation's count is its own, and its token is not reached through the first's.
		if err := store.InsertSCIMToken(ctx, st.Q(), store.SCIMToken{ID: "O2", TenantID: "ORG2", Name: "n", Prefix: "p", Hash: "ho2", Created: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RevokeSCIMToken(ctx, st.Q(), "ORG1", "O2"); err != store.ErrNotFound {
			t.Fatalf("revoked another organisation's token: %v", err)
		}
		if got, err := store.GetSCIMTokenByHash(ctx, st.Q(), "ho2"); err != nil || got.TenantID != "ORG2" {
			t.Fatalf("%+v %v", got, err)
		}
		if _, err := store.RevokeSCIMToken(ctx, st.Q(), "ORG2", "O2"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.GetSCIMTokenByHash(ctx, st.Q(), "ho2"); err != store.ErrNotFound {
			t.Fatalf("a revoked token is found: %v", err)
		}
	})
}

// Suspending ends the sessions made for the organisation alone (its single sign-on by the domain rule), and not the
// person's other sessions.
func TestSuspendingEndsTheSessionsThatAreForTheOrganisationAlone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkOrg(t, st, "ORG1")
		mkUser(t, st, "u1", "ada", "member")
		now := time.Now().UTC()
		proofs := func(only string) map[string]store.Proof {
			return map[string]store.Proof{store.DefaultTenantID: {Method: store.ProofSSO, At: now.UnixMilli(), Only: only}}
		}
		for id, only := range map[string]string{"scoped": "ORG1", "other-org": "ORG2", "own": ""} {
			if err := store.InsertSession(ctx, st.Q(), store.Session{ID: id, UserID: "u1", Created: now, LastUsed: now, Proofs: proofs(only)}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.EndSCIMCredentials(ctx, st.Q(), "ORG1", "u1", now); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]bool{"scoped": false, "other-org": true, "own": true} {
			s, reason, err := store.LookupSession(ctx, st.Q(), id)
			if live := err == nil && s != nil; live != want {
				t.Errorf("%s: live %v, want %v (%q)", id, live, want, reason)
			}
		}
		if _, reason, _ := store.LookupSession(ctx, st.Q(), "scoped"); reason != store.EndElsewhere {
			t.Errorf("the reason: %q", reason)
		}
	})
}

// The name SCIM wrote follows SCIM and no other: a name the person changed is theirs.
func TestSCIMRenamesOnlyAnAccountWhoseNameItWrote(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "u1", "ada", "member")
		if ok, err := store.SetSCIMName(ctx, st.Q(), "u1", "ada", "Ada L"); err != nil || !ok {
			t.Fatalf("%v %v", ok, err)
		}
		if ok, err := store.SetSCIMName(ctx, st.Q(), "u1", "ada", "Ada M"); err != nil || ok {
			t.Fatalf("renamed an account whose name is not the one written: %v %v", ok, err)
		}
		if ok, _ := store.SetSCIMName(ctx, st.Q(), "u1", "", "Anyone"); ok {
			t.Fatal("renamed with nothing written")
		}
		if u, _ := store.GetUser(ctx, st.Q(), store.AllTenants(), "u1"); u.Name != "Ada L" {
			t.Fatalf("%s", u.Name)
		}
	})
}
