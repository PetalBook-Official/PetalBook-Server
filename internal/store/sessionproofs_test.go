package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The sweep of expired sessions goes by the account's own lifetimes, which are
// the personal home's: an organisation's lifetimes cap its proof (3.7), never
// the session, so a member of one is swept as anyone is. Site administrators
// go by the site's.
func TestExpiredSessionsGoByTheHomesCutoffs(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.UnixMilli(time.Now().UnixMilli()).UTC()
		const other = "T000000009"
		if err := st.CreateTenant(ctx, store.Tenant{ID: other, Slug: "acme", Name: "Acme", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		mkUser(t, st, "site", "site", "member")
		if err := store.InsertUser(ctx, st.Q(), store.User{ID: "boss", Username: "boss", Name: "boss", Role: "admin", SiteAdmin: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "own", Username: "own", Name: "own", Role: "member", Created: now}, other); err != nil {
			t.Fatal(err)
		}
		old := now.Add(-48 * time.Hour)
		seed := func() {
			for _, id := range []string{"site", "own", "boss"} {
				_ = store.DeleteSession(ctx, st.Q(), "s-"+id)
				if err := store.InsertSession(ctx, st.Q(), store.Session{ID: "s-" + id, UserID: id, Created: old, LastUsed: old}); err != nil {
					t.Fatal(err)
				}
			}
		}
		gone := func(id string) bool {
			_, _, err := store.LookupSession(ctx, st.Q(), "s-"+id)
			return errors.Is(err, store.ErrNotFound)
		}
		// The site lets a session sit idle 30 days and the home has no lifetimes of its own: nothing goes.
		seed()
		if n, err := store.DeleteExpiredSessions(ctx, st.Q(), now.Add(-30*24*time.Hour), now.Add(-90*24*time.Hour), now, nil); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		// The home's own cutoff is a day: everyone's goes, the organisation's member like the rest; a site
		// administrator keeps the site's.
		home := &store.SessionCutoff{IdleBefore: now.Add(-24 * time.Hour), CreatedBefore: now.Add(-90 * 24 * time.Hour)}
		if n, err := store.DeleteExpiredSessions(ctx, st.Q(), now.Add(-30*24*time.Hour), now.Add(-90*24*time.Hour), now, home); err != nil || n != 2 {
			t.Fatalf("%d %v", n, err)
		}
		if !gone("site") || !gone("own") || gone("boss") {
			t.Fatal("the home's cutoff is everyone's but a site administrator's")
		}
		if _, reason, _ := store.LookupSession(ctx, st.Q(), "s-own"); reason != store.EndExpired {
			t.Fatalf("own: %q", reason)
		}
		// The other way: the home lets its people sit idle longer than the site does.
		seed()
		home = &store.SessionCutoff{IdleBefore: now.Add(-60 * 24 * time.Hour), CreatedBefore: now.Add(-90 * 24 * time.Hour)}
		if n, err := store.DeleteExpiredSessions(ctx, st.Q(), now.Add(-24*time.Hour), now.Add(-90*24*time.Hour), now, home); err != nil || n != 1 {
			t.Fatalf("%d %v", n, err)
		}
		if gone("site") || gone("own") || !gone("boss") {
			t.Fatal("a longer lifetime of the home's was not kept")
		}
	})
}

// A session's proofs change one at a time, each change reading what is stored
// (never a copy that may be old), and removing or suspending a membership
// drops the proofs of that organisation from every session of the person, in
// its transaction.
func TestProofsChangeInPlaceAndGoWithTheMembership(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		now := time.UnixMilli(time.Now().UnixMilli()).UTC()
		const org, org2 = "T000000009", "T000000008"
		for _, id := range []string{org, org2} {
			if err := st.CreateTenant(ctx, store.Tenant{ID: id, Slug: "t" + id[9:], Name: id, Created: now, Updated: now}); err != nil {
				t.Fatal(err)
			}
		}
		if err := storetest.InsertUserIn(ctx, st.Q(), store.User{ID: "own", Username: "own", Name: "own", Role: "member", Created: now}, org); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMembership(ctx, st.Q(), store.NewMembership{Tenant: org2, User: "own", Role: "member", Via: store.ViaAdmin, Now: now}); err != nil {
			t.Fatal(err)
		}
		home := store.Proof{Method: "password", At: 1, Seen: 1}
		for _, id := range []string{"s1", "s2"} {
			if err := store.InsertSession(ctx, st.Q(), store.Session{ID: id, UserID: "own", Created: now, LastUsed: now, Proofs: map[string]store.Proof{store.DefaultTenantID: home}}); err != nil {
				t.Fatal(err)
			}
		}
		sso := store.Proof{Method: "sso", Provider: "acme", ProviderID: "P1", At: 5, Seen: 5}
		for _, tenant := range []string{org, org2} {
			got, err := store.ChangeSessionProofs(ctx, st.Q(), "s1", func(p map[string]store.Proof) { p[tenant] = sso })
			if err != nil || got[tenant] != sso || got[store.DefaultTenantID] != home {
				t.Fatalf("%v %v", got, err)
			}
		}
		if _, err := store.ChangeSessionProofs(ctx, st.Q(), "s2", func(p map[string]store.Proof) {
			h := p[store.DefaultTenantID]
			h.Passkey = 7
			p[store.DefaultTenantID] = h
			p[org] = sso
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ChangeSessionProofs(ctx, st.Q(), "nope", func(map[string]store.Proof) {}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a session that is not there: %v", err)
		}
		if err := store.RemoveMembership(ctx, st.Q(), org, "own"); err != nil {
			t.Fatal(err)
		}
		s1, _, err := store.LookupSession(ctx, st.Q(), "s1")
		if err != nil {
			t.Fatal(err)
		}
		s2, _, _ := store.LookupSession(ctx, st.Q(), "s2")
		if _, has := s1.Proofs[org]; has || s1.Proofs[org2] != sso || s1.Proofs[store.DefaultTenantID] != home {
			t.Fatalf("s1: %v", s1.Proofs)
		}
		if _, has := s2.Proofs[org]; has || s2.Proofs[store.DefaultTenantID].Passkey != 7 {
			t.Fatalf("s2: %v", s2.Proofs)
		}
		// Suspending a membership drops its proofs too: reinstated, it starts with none.
		if err := store.SetMembershipState(ctx, st.Q(), org2, "own", store.MemberSuspended); err != nil {
			t.Fatal(err)
		}
		if s1, _, _ = store.LookupSession(ctx, st.Q(), "s1"); len(s1.Proofs) != 1 || s1.Proofs[store.DefaultTenantID] != home {
			t.Fatalf("s1 after the suspension: %v", s1.Proofs)
		}
		if err := store.SetMembershipState(ctx, st.Q(), org2, "own", store.MemberActive); err != nil {
			t.Fatal(err)
		}
		if s1, _, _ = store.LookupSession(ctx, st.Q(), "s1"); len(s1.Proofs) != 1 {
			t.Fatalf("s1 after the reinstatement: %v", s1.Proofs)
		}
	})
}
