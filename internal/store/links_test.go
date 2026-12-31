package store_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func mkProvider(t *testing.T, st *store.Store, id, owner, issuer string) {
	t.Helper()
	now := time.Now()
	if err := store.InsertProvider(ctx, st.Q(), store.ProviderRow{ID: id, Owner: owner, Slug: id, Kind: "oidc", Name: id, Issuer: issuer, Config: "{}", Created: now, Updated: now}); err != nil {
		t.Fatal(err)
	}
}

// An account is found by the provider's own id and the subject. Two providers
// with the same issuer string (an organisation copied another's) and the same
// subject are two accounts, never one.
func TestTheSameIssuerAndSubjectAtTwoProvidersAreTwoLinkedAccounts(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		mkProvider(t, st, "site-sso", store.ProviderSite, "https://idp.example")
		mkProvider(t, st, "org-sso", store.DefaultTenantID, "https://idp.example")
		now := time.Now()
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L1", ProviderID: "site-sso", UserID: "U1", Subject: "same-sub", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L2", ProviderID: "org-sso", UserID: "U2", Subject: "same-sub", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		for provider, want := range map[string]string{"site-sso": "U1", "org-sso": "U2"} {
			l, err := store.FindLink(ctx, st.Q(), provider, "same-sub")
			if err != nil || l.UserID != want {
				t.Fatalf("%s: %+v %v, want %s", provider, l, err, want)
			}
		}
		// Neither is found through a provider that has no such account, whatever its issuer.
		mkProvider(t, st, "third", store.DefaultTenantID, "https://idp.example")
		if _, err := store.FindLink(ctx, st.Q(), "third", "same-sub"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

// One link per provider per person, one person per (provider, subject): the
// unique indexes decide, also between concurrent sign-ins.
func TestALinkIsUniquePerProviderAndPersonAndPerSubject(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkUser(t, st, "U2", "u2", "member")
		mkProvider(t, st, "p", store.ProviderSite, "")
		now := time.Now()
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L1", ProviderID: "p", UserID: "U1", Subject: "s1", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L2", ProviderID: "p", UserID: "U1", Subject: "s2", SignIn: true, Created: now}); !errors.Is(err, store.ErrLinkProviderTaken) {
			t.Fatalf("a second account of the same person at the provider: %v", err)
		}
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L3", ProviderID: "p", UserID: "U2", Subject: "s1", SignIn: true, Created: now}); !errors.Is(err, store.ErrLinkSubjectTaken) {
			t.Fatalf("the same account for another person: %v", err)
		}
		// Unlink, then link another: allowed.
		if _, err := store.DeleteLink(ctx, st.Q(), "L1", "U2", "any", time.Now()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("another person's link: %v", err)
		}
		if _, err := store.DeleteLink(ctx, st.Q(), "L1", "U1", "any", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L2", ProviderID: "p", UserID: "U1", Subject: "s2", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		// Deleting the provider takes the links with it.
		if err := store.DeleteProvider(ctx, st.Q(), "p"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FindLink(ctx, st.Q(), "p", "s2"); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestConcurrentLinksOfOnePersonOrOneSubjectHaveOneWinner(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const n = 8
		for i := range n {
			mkUser(t, st, fmt.Sprintf("U%d", i), fmt.Sprintf("u%d", i), "member")
		}
		mkProvider(t, st, "p", store.ProviderSite, "")
		now := time.Now()
		race := func(link func(i int) store.Link) (wins int, errs []error) {
			var mu sync.Mutex
			var wg sync.WaitGroup
			for i := range n {
				wg.Add(1)
				go func() {
					defer wg.Done()
					err := store.InsertLink(ctx, st.Q(), link(i))
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						wins++
					} else {
						errs = append(errs, err)
					}
				}()
			}
			wg.Wait()
			return
		}
		// One person, eight different accounts at the provider.
		wins, errs := race(func(i int) store.Link {
			return store.Link{ID: fmt.Sprintf("A%d", i), ProviderID: "p", UserID: "U0", Subject: fmt.Sprintf("sub-%d", i), SignIn: true, Created: now}
		})
		if wins != 1 {
			t.Fatalf("%d links of one person were made: %v", wins, errs)
		}
		for _, err := range errs {
			if !errors.Is(err, store.ErrLinkProviderTaken) {
				t.Fatalf("%v", err)
			}
		}
		// Eight people, one account at the provider.
		wins, errs = race(func(i int) store.Link {
			return store.Link{ID: fmt.Sprintf("B%d", i), ProviderID: "p", UserID: fmt.Sprintf("U%d", i), Subject: "shared", SignIn: true, Created: now}
		})
		// U0 already has a link there, so it cannot win: at most one of the others does.
		if wins != 1 {
			t.Fatalf("%d people took one account: %v", wins, errs)
		}
		for _, err := range errs {
			if !errors.Is(err, store.ErrLinkSubjectTaken) && !errors.Is(err, store.ErrLinkProviderTaken) {
				t.Fatalf("%v", err)
			}
		}
	})
}

// Touching a link writes the sign-in's time every time, with the address, its
// trust and the label as the provider gave them.
func TestTouchLinkWritesEverySignIn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		mkProvider(t, st, "p", store.ProviderSite, "")
		now := time.Now().Truncate(time.Millisecond)
		if err := store.InsertLink(ctx, st.Q(), store.Link{ID: "L1", ProviderID: "p", UserID: "U1", Subject: "s", Email: "a@x.test", Label: "a", SignIn: true, Created: now, LastUsed: now}); err != nil {
			t.Fatal(err)
		}
		l, err := store.FindLink(ctx, st.Q(), "p", "s")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.TouchLink(ctx, st.Q(), l, "a@x.test", false, "a", "", now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		// An unchanged link still records the sign-in: the list of sign-in methods says when each was last used.
		if l2, _ := store.FindLink(ctx, st.Q(), "p", "s"); !l2.LastUsed.Equal(now.Add(time.Hour)) {
			t.Fatalf("the use of an unchanged link was not written: %v", l2.LastUsed)
		}
		if err := store.TouchLink(ctx, st.Q(), l, "b@x.test", true, "b", "", now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		l2, _ := store.FindLink(ctx, st.Q(), "p", "s")
		if l2.Email != "b@x.test" || !l2.EmailTrusted || l2.Label != "b" || !l2.LastUsed.After(l.LastUsed) {
			t.Fatalf("%+v", l2)
		}
	})
}

// SigninSince is when a link became a way to sign in to the whole account, whenever the link itself was made.
func TestALinkKeepsWhenItBecameAWayToSignIn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkUser(t, st, "U1", "u1", "member")
		for _, p := range []string{"sso", "org", "repo"} {
			mkProvider(t, st, p, store.ProviderSite, "")
		}
		made := time.Now().Truncate(time.Millisecond)
		since := func(provider, subject string, want time.Time) {
			t.Helper()
			l, err := store.FindLink(ctx, st.Q(), provider, subject)
			if err != nil || !l.SigninSince.Equal(want) {
				t.Fatalf("%s: %+v %v, want %v", provider, l, err, want)
			}
		}
		do := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		repo := func(subject string, at time.Time) {
			t.Helper()
			_, err := store.PutRepoLink(ctx, st.Q(), store.RepoLink{ID: "L3", ProviderID: "repo", UserID: "U1", Subject: subject, AccessEnc: "x", State: "ok", Connected: at, Updated: at})
			do(err)
		}
		do(store.InsertLink(ctx, st.Q(), store.Link{ID: "L1", ProviderID: "sso", UserID: "U1", Subject: "s", SignIn: true, Created: made}))
		since("sso", "s", made)

		// One that an organization's rule made is none until the person makes it theirs.
		do(store.InsertLink(ctx, st.Q(), store.Link{ID: "L2", ProviderID: "org", UserID: "U1", Subject: "s", SignIn: true, Created: made}))
		do(store.MarkLinkScoped(ctx, st.Q(), "L2"))
		since("org", "s", time.Time{})
		do(store.ClearLinkScoped(ctx, st.Q(), "L2", "U1", made.Add(time.Hour)))
		since("org", "s", made.Add(time.Hour))

		repo("a", made)
		since("repo", "a", time.Time{})
		do(store.EnableLinkSignin(ctx, st.Q(), "L3", "U1", "", false, "", made.Add(2*time.Hour)))
		since("repo", "a", made.Add(2*time.Hour))
		repo("a", made.Add(3*time.Hour)) // connected again: it signed in before
		since("repo", "a", made.Add(2*time.Hour))
		repo("b", made.Add(4*time.Hour)) // another account, which does not sign in
		since("repo", "b", time.Time{})
	})
}
