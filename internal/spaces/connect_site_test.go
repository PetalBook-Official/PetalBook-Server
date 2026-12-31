package spaces

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"petalbook.app/core/engine/page"
	"petalbook.app/core/engine/space"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A space in the site's storage organization goes to a repository of its owner's
// directly: the site's is followed until the new one has everything, and is let
// go like after any move.
func TestASpaceLeavesTheSitesOrganizationForARepositoryOfItsOwn(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		var cut atomic.Bool
		e := newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "connect:confirm" && cut.CompareAndSwap(true, false) {
				return errors.New("cut short")
			}
			return nil
		})
		e.f.AddOrg("site-org", "tang")
		install, now := e.f.Install("site-org", "all"), e.clk.Now()
		if err := store.ClaimGitHubInstallation(ctx, st.Q(), store.GitHubInstallation{Provider: "github", ID: install, Account: "site-org", AccountType: "Organization",
			OwnerTenant: store.DefaultTenantID, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TGSITE", Owner: store.SiteOwner, ProviderID: store.ProviderGitHub,
			InstallationID: install, Namespace: "site-org", App: "site", State: store.TargetOK, InUse: true, Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		e.runOn()
		j, err := e.m.StartStorageMove(ctx, MoveRequest{SpaceID: e.in.ID, To: ModeSite, By: e.user.ID, ByName: e.user.Username, Stay: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := jobEnded(t, e.m, j.ID); got.State != store.JobDone {
			t.Fatalf("%s %q", got.State, got.Error)
		}
		site := mustRemote(t, st, e.in.ID)
		if site.TargetID != "TGSITE" {
			t.Fatalf("%+v", site)
		}
		// The rule is in force: leaving the site's organization is the way it asks for.
		forceLevel(t, e.m, "", LevelNew)
		if _, err := e.m.PlanMove(ctx, e.in.ID, ModeOwn); err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, e.in.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Release()
		before := titles(t, h.Space)
		next := filterBare(t)
		req := fileTokenReq(next)
		req.UserID = e.user.ID
		cut.Store(true)
		if _, err := e.m.Connect(ctx, h, req); err == nil {
			t.Fatal("not cut")
		}
		if row := mustRemote(t, st, e.in.ID); row.URL != site.URL || row.TargetID != "TGSITE" {
			t.Fatalf("a connection cut short changed what the space follows: %+v", row)
		}
		mustWrite(t, h.Space, "Between")
		if repos, err := store.ListSiteSpaceRepos(ctx, st.Q(), e.in.ID); err != nil || len(repos) != 1 || repos[0].State != store.TargetRepoUsed {
			t.Fatalf("%+v %v", repos, err)
		}
		if _, err := e.m.Connect(ctx, h, req); err != nil {
			t.Fatal(err)
		}
		row := mustRemote(t, st, e.in.ID)
		if row.URL != "file://"+next || row.TargetID != "" || row.InstallationID != 0 {
			t.Fatalf("%+v", row)
		}
		if mode, target, err := store.GetSpaceMode(ctx, st.Q(), e.in.ID); err != nil || mode != ModeOwn || target != "" {
			t.Fatalf("%s %s %v", mode, target, err)
		}
		if got := titles(t, h.Space); !slices.Equal(got, append(slices.Clone(before), "Between")) && len(got) != len(before)+1 {
			t.Fatalf("%v, before %v", got, before)
		}
		var state string
		if err := st.Q().QueryRow(ctx, `SELECT state FROM storage_target_repos WHERE space_id = ?`, e.in.ID).Scan(&state); err != nil || state != store.TargetRepoBehind {
			t.Fatalf("the site's repository is not let go: %q %v", state, err)
		}
		mustWrite(t, h.Space, "After")
		// And there is no way back.
		var re *RequiredError
		if _, err := e.m.PlanMove(ctx, e.in.ID, ModeSite); !errors.As(err, &re) || re.Reason != ReasonOneWay {
			t.Fatalf("%v", err)
		}
	})
}

// Attachments in a repository of the site's would go with it: they come back first.
func TestASpaceWithAttachmentsInTheSitesRepositoryBringsThemBackFirst(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		in, err := e.m.Create(ctx, e.user.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []store.Remote{
			{SpaceID: in.ID, URL: "https://github.com/kazuhahub/notes.git", RepoID: 1},
			{SpaceID: in.ID, Role: store.RoleAssets, URL: "https://github.com/kazuhahub/notes-assets.git", RepoID: 2},
		} {
			r.Branch, r.State, r.CredType, r.Provider, r.Via, r.InstallationID, r.TargetID, r.Updated = "main", store.RemoteOK, CredConnection, "github", "app", e.kazuhub, e.site, e.clk.Now()
			if err := store.PutRemote(ctx, st.Q(), r); err != nil {
				t.Fatal(err)
			}
		}
		box, err := e.m.box()
		if err != nil {
			t.Fatal(err)
		}
		req := fileTokenReq(filterBare(t))
		to, err := e.m.connectTarget(ctx, in.ID, req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.m.connectAttempt(ctx, in.ID, req, to, box); !errors.Is(err, errSiteAttachments) {
			t.Fatalf("%v", err)
		}
		if _, err := e.m.PlanMove(ctx, in.ID, ModeOwn); !errors.Is(err, errSiteAttachments) {
			t.Fatalf("%v", err)
		}
	})
}

// Attachments in the files of a space's own repository do not go along to the
// site's organization while the site asks for an attachment repository.
func TestAttachmentsInOwnFilesDoNotGoToTheSitesOrganization(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		e := newSiteEnv(t, st)
		in, err := e.m.Create(ctx, e.user.ID, "Notes")
		if err != nil {
			t.Fatal(err)
		}
		h, err := e.m.Open(ctx, e.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		p, err := h.Space.Create(space.Author{}, space.CreateInput{Meta: page.Meta{{Key: "title", Value: "A"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Space.PutAsset(space.Author{}, p.ID, "a.txt", []byte("A")); err != nil {
			t.Fatal(err)
		}
		h.Release()
		if err := store.PutRemote(ctx, st.Q(), store.Remote{SpaceID: in.ID, URL: "https://github.com/kazuhak/notes.git", RepoID: 1,
			Branch: "main", State: store.RemoteOK, CredType: CredConnection, Provider: "github", Via: "app", Updated: e.clk.Now()}); err != nil {
			t.Fatal(err)
		}
		// What a measurement of the clone finds.
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET asset_size = 1, storage_mode = 'own' WHERE id = ?`, in.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.PutStorageTarget(ctx, st.Q(), store.StorageTarget{ID: "TGSITE", Owner: store.SiteOwner, ProviderID: store.ProviderGitHub,
			InstallationID: e.kazuhub, Namespace: "site-org", App: "site", State: store.TargetOK, InUse: true, Created: e.clk.Now(), Updated: e.clk.Now()}); err != nil {
			t.Fatal(err)
		}
		attachmentsAt(t, e.m, true, LevelAll)
		var re *RequiredError
		if _, err := e.m.PlanMove(ctx, in.ID, ModeSite); !errors.As(err, &re) || re.Reason != ReasonOneWay || re.About != AboutAssets {
			t.Fatalf("%v", err)
		}
	})
}
