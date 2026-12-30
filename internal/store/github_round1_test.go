package store_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// An App on one GitHub host never takes over a sign-in row people linked on
// another: the links are keyed by GitHub's numeric ids, which an account of
// the App's host could share. Without links the row is taken over; on the
// same host it always is.
func TestAGitHubAppNeverTakesOverARowLinkedOnAnotherHost(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
		mkUser(t, st, "U1", "u1", "member")
		ghe := store.ProviderRow{ID: store.ProviderGitHub, Owner: store.ProviderSite, Slug: "github", Kind: "github", Name: "GHE", Enabled: true,
			Config: `{"clientId":"own","baseUrl":"https://ghe.example.test"}`, SecretEnc: "sealed", Created: now, Updated: now}
		if err := store.InsertProvider(ctx, q, ghe); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertLink(ctx, q, store.Link{ID: "L1", ProviderID: store.ProviderGitHub, UserID: "U1", Subject: "42", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		app := store.GitHubApp{ID: "github", App: `{"appId":"1"}`, ClientID: "Iv1.x", BaseURL: "https://github.com"}
		var he *store.GitHubHostError
		if err := store.PutGitHubApp(ctx, q, app, now); !errors.As(err, &he) || he.Links != 1 || he.Have != "https://ghe.example.test" {
			t.Fatalf("%v", err)
		}
		got, _ := store.GetProvider(ctx, q, store.ProviderGitHub)
		if got.Repos || got.SecretEnc != "sealed" || got.Config != ghe.Config {
			t.Fatalf("a refused takeover changed the row: %+v", got)
		}
		// The same host, written differently, is the same GitHub.
		if err := store.PutGitHubApp(ctx, q, store.GitHubApp{ID: "github", App: `{"appId":"1"}`, ClientID: "Iv1.x", BaseURL: "https://GHE.example.test"}, now); err != nil {
			t.Fatal(err)
		}
		// Without links, another host's App takes the row.
		if err := store.DeleteGitHubProvider(ctx, q, "github"); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertProvider(ctx, q, ghe); err != nil {
			t.Fatal(err)
		}
		if err := store.PutGitHubApp(ctx, q, app, now); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.GetProvider(ctx, q, store.ProviderGitHub); !got.Repos {
			t.Fatalf("%+v", got)
		}
	})
}

func TestSameGitHubHost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"", "https://github.com", true},
		{"https://github.com/", "https://GitHub.com", true},
		{"https://ghe.test", "https://github.com", false},
		{"https://ghe.test:8443", "https://ghe.test", false},
		{"http://ghe.test", "https://ghe.test", false},
	} {
		if got := store.SameGitHubHost(c.a, c.b); got != c.want {
			t.Errorf("%q %q: %v", c.a, c.b, got)
		}
	}
}

// A provider is deleted only when no space syncs through it, counted in the
// deleting transaction: a remote put on it since an earlier count keeps it,
// whichever way it is deleted (as the sign-in provider or as GitHub).
func TestAProviderWithASpaceOnItIsNeverDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://github.com/o/s1.git", Branch: "main", State: "ok", Updated: now,
			CredType: "connection", Provider: store.ProviderGitHub, Via: "app", InstallationID: 1, RepoID: 1}); err != nil {
			t.Fatal(err)
		}
		var iu *store.ProviderInUseError
		if err := store.DeleteGitHubProvider(ctx, q, "github"); !errors.As(err, &iu) || iu.Spaces != 1 {
			t.Fatalf("%v", err)
		}
		if err := store.DeleteProvider(ctx, q, store.ProviderGitHub); !errors.As(err, &iu) || iu.Spaces != 1 {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetProvider(ctx, q, store.ProviderGitHub); err != nil {
			t.Fatalf("the row went: %v", err)
		}
		if err := store.DeleteRemote(ctx, q, "S1", store.RoleContent); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteProvider(ctx, q, store.ProviderGitHub); err != nil {
			t.Fatal(err)
		}
	})
}

// A GitHub sign-in row's base URL moves to another host only while nobody is
// linked to it, whoever writes it (here the sign-in side's UpdateProvider):
// the links are GitHub's numeric ids of the host they were made on.
func TestAGitHubRowNeverMovesHostWhileAccountsAreLinked(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
		mkUser(t, st, "U1", "u1", "member")
		row := store.ProviderRow{ID: "ghe", Owner: store.ProviderSite, Slug: "ghe", Kind: "github", Name: "GHE", Enabled: true,
			Config: `{"clientId":"c","baseUrl":"https://ghe.example.test"}`, Created: now, Updated: now}
		if err := store.InsertProvider(ctx, q, row); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertLink(ctx, q, store.Link{ID: "L1", ProviderID: "ghe", UserID: "U1", Subject: "42", SignIn: true, Created: now}); err != nil {
			t.Fatal(err)
		}
		moved := row
		moved.Config = `{"clientId":"c","baseUrl":"https://github.com"}`
		var he *store.GitHubHostError
		if err := store.UpdateProvider(ctx, q, moved); !errors.As(err, &he) || he.Links != 1 || he.Want != "https://github.com" {
			t.Fatalf("%v", err)
		}
		if got, _ := store.GetProvider(ctx, q, "ghe"); got.Config != row.Config {
			t.Fatalf("a refused move was written: %s", got.Config)
		}
		// Other changes, and the same host written otherwise, are written.
		same := row
		same.Name, same.Config = "GHE 2", `{"clientId":"c","baseUrl":"https://GHE.example.test/"}`
		if err := store.UpdateProvider(ctx, q, same); err != nil {
			t.Fatal(err)
		}
		// Without links it moves.
		if _, err := q.Exec(ctx, `DELETE FROM linked_accounts WHERE provider_id = 'ghe'`); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateProvider(ctx, q, moved); err != nil {
			t.Fatal(err)
		}
	})
}

// A remote names a provider whose row is there: one deleted meanwhile takes
// none (its deletion counted no space and left nothing to hold it).
func TestARemoteIsRefusedOnAProviderThatIsGone(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		r := store.Remote{SpaceID: "S1", URL: "https://gitlab.example.test/o/s1.git", Branch: "main", State: "ok", Updated: now,
			CredType: "connection", Provider: "gone", Via: "user", CredUserID: "U1"}
		if err := store.PutRemote(ctx, q, r); !errors.Is(err, store.ErrProviderGone) {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetRemote(ctx, q, "S1", store.RoleContent); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the remote was written: %v", err)
		}
		// A plain address names no provider row.
		r.Provider, r.CredType = store.ProviderGit, "token"
		if err := store.PutRemote(ctx, q, r); err != nil {
			t.Fatal(err)
		}
	})
}

// A host's provider is deleted only while nobody is connected and no space
// syncs through it, counted in the deleting transaction.
func TestAHostInUseIsNeverDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
		if err := store.InsertConnProviderRow(ctx, q, store.ConnProviderRow{ID: "gl", Type: "gitlab", Host: "gitlab.example.test", Scheme: "https", Name: "GL", Owner: store.ConnProviderSite, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertSpace(ctx, q, store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, now); err != nil {
			t.Fatal(err)
		}
		if err := store.PutRemote(ctx, q, store.Remote{SpaceID: "S1", URL: "https://gitlab.example.test/o/s1.git", Branch: "main", State: "ok", Updated: now,
			CredType: "connection", Provider: "gl", Via: "user", CredUserID: "U1"}); err != nil {
			t.Fatal(err)
		}
		var iu *store.ProviderInUseError
		if err := store.DeleteUnusedConnProviderRow(ctx, q, "gl"); !errors.As(err, &iu) || iu.Spaces != 1 {
			t.Fatalf("%v", err)
		}
		if err := store.DeleteRemote(ctx, q, "S1", store.RoleContent); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteUnusedConnProviderRow(ctx, q, "gl"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteUnusedConnProviderRow(ctx, q, "gl"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})
}

// A storage target made at a provider keeps it too, counted in the deleting
// transaction: the targets cascade with the row, so one made after an earlier
// count would be deleted silently.
func TestAProviderWithAStorageTargetIsNeverDeleted(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		mkGitHubRow(t, st, now)
		if err := store.PutStorageTarget(ctx, q, store.StorageTarget{ID: "T1", Owner: store.SiteOwner, ProviderID: "github", InstallationID: 7, Namespace: "acme",
			App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		var iu *store.ProviderInUseError
		if err := store.DeleteGitHubProvider(ctx, q, "github"); !errors.As(err, &iu) || iu.StorageTargets != 1 {
			t.Fatalf("%v", err)
		}
		if err := store.DeleteProvider(ctx, q, "github"); !errors.As(err, &iu) || iu.StorageTargets != 1 {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetStorageTarget(ctx, q, "T1"); err != nil {
			t.Fatalf("the target went: %v", err)
		}
		if err := store.DeleteStorageTarget(ctx, q, "T1"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteGitHubProvider(ctx, q, "github"); err != nil {
			t.Fatal(err)
		}
	})
}

// A storage target written while its provider is being deleted is never
// cascaded away after the write said it was made: the write locks the
// provider's row first, so one of the two waits for the other and the loser
// is told (the deletion: in use; the write: the provider is gone).
func TestAStorageTargetIsNeverCascadedAwayAfterItWasWritten(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		q := st.Q()
		now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
		for i := 0; i < 40; i++ {
			mkGitHubRow(t, st, now)
			errs := storetest.Race(t, st, 2, func(n int) error {
				if n == 0 {
					return store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "T1", Owner: store.SiteOwner, ProviderID: "github", InstallationID: 7, Namespace: "acme",
						App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now})
				}
				return store.DeleteGitHubProvider(ctx, st.Q(), "github")
			})
			_, terr := store.GetStorageTarget(ctx, q, "T1")
			var iu *store.ProviderInUseError
			switch {
			case errs[0] == nil && terr != nil:
				t.Fatalf("round %d: the write said it made the target and it is gone: %v (deletion: %v)", i, terr, errs[1])
			case errs[0] != nil && !errors.Is(errs[0], store.ErrProviderGone):
				t.Fatalf("round %d: write: %v", i, errs[0])
			case errs[1] != nil && !errors.As(errs[1], &iu) && !errors.Is(errs[1], store.ErrNotFound):
				t.Fatalf("round %d: deletion: %v", i, errs[1])
			}
			if terr == nil {
				if err := store.DeleteStorageTarget(ctx, q, "T1"); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.DeleteGitHubProvider(ctx, q, "github"); err != nil && !errors.Is(err, store.ErrNotFound) {
				t.Fatal(err)
			}
		}
	})
}

// LockProviders takes each provider once, whatever order and repeats the ids
// come in, and says when one has no row.
func TestLockProvidersTakesEachOnceAndNamesAGoneOne(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		mkGitHubRow(t, st, time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC))
		err := st.Tx(ctx, func(q store.Q) error {
			return store.LockProviders(ctx, q, "github", "", "github")
		})
		if err != nil {
			t.Fatal(err)
		}
		err = st.Tx(ctx, func(q store.Q) error {
			return store.LockProviders(ctx, q, "github", "gone")
		})
		if !errors.Is(err, store.ErrProviderGone) {
			t.Fatalf("%v", err)
		}
		if err := st.Tx(ctx, func(q store.Q) error { return store.LockProviders(ctx, q) }); err != nil {
			t.Fatal(err)
		}
	})
}
