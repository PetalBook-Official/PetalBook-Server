package forge_test

import (
	"errors"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/forge/forgetest"
	"petalbook.app/server/internal/store"
)

// followRepo makes the space's remote follow tang-h's repository (its id, its
// path) as the user, who may be one of the people connected to the fake.
func (h *harness) followRepo(spaceID, userID string, repo *forgetest.Repo) *store.Remote {
	h.t.Helper()
	r := h.remote(spaceID)
	r.URL, r.RepoID, r.CredUserID = h.f.URL+"/"+repo.Owner+"/"+repo.Name+".git", repo.ID, userID
	if err := store.PutRemote(ctx, h.st.Q(), *r); err != nil {
		h.t.Fatal(err)
	}
	return h.remote(spaceID)
}

// A space's push webhook is made with the credential the space uses: for push
// events of its branch, with the secret it was given, and deleted again.
func TestAPushWebhookIsMadeAndDeletedWithTheSpacesCredential(t *testing.T) {
	each(t, func(t *testing.T, h *harness) {
		p := h.add("main")
		hk, ok := p.(connections.Hooker)
		if !ok || hk.HookKind() != h.kind {
			t.Fatalf("not a hooker of %s: %T", h.kind, p)
		}
		h.user("U1", "tang")
		h.f.AddUser("tang-h")
		h.connect(p, "U1", "tang-h")
		repo := h.f.AddRepo("tang-h", "notes", true)
		h.space("S1", "main", "U1", map[string]string{"U1": "owner"})
		r := h.followRepo("S1", "U1", repo)

		id, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/abc", Secret: "s3cret", Branch: "dev"})
		if err != nil || id == "" {
			t.Fatalf("%q %v", id, err)
		}
		got := h.f.Hooks("tang-h/notes")
		if len(got) != 1 || got[0].URL != publicURL+"/api/hooks/abc" || got[0].Secret != "s3cret" || got[0].Branch != "dev" || len(got[0].Events) != 1 || got[0].Events[0] != "push" {
			t.Fatalf("%+v", got)
		}
		if err := hk.DeleteHook(ctx, r, id); err != nil {
			t.Fatal(err)
		}
		if n := len(h.f.Hooks("tang-h/notes")); n != 0 {
			t.Fatalf("%d hooks left", n)
		}
		// A hook that is gone is not an error.
		if err := hk.DeleteHook(ctx, r, id); err != nil {
			t.Fatal(err)
		}
		h.mustNotLeak()
	})
}

// Someone who may push but not administer the repository gets no hook, and says
// so with ErrNoHookPermission; nothing is made.
func TestACredentialWithoutAdministrationMakesNoHook(t *testing.T) {
	each(t, func(t *testing.T, h *harness) {
		p := h.add("main")
		hk := p.(connections.Hooker)
		h.user("U1", "dev")
		h.f.AddUser("owner-h")
		h.f.AddUser("dev-h")
		h.connect(p, "U1", "dev-h")
		repo := h.f.AddRepo("owner-h", "notes", true)
		h.f.Collaborate("owner-h/notes", "dev-h", forgetest.Developer)
		h.space("S1", "main", "U1", map[string]string{"U1": "owner"})
		r := h.followRepo("S1", "U1", repo)
		if _, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/abc", Secret: "s", Branch: "main"}); !errors.Is(err, connections.ErrNoHookPermission) {
			t.Fatalf("%v", err)
		}
		if n := len(h.f.Hooks("owner-h/notes")); n != 0 {
			t.Fatalf("%d hooks", n)
		}
	})
}

// The host is asked to send a test delivery of a new hook (GitLab's
// test/push_events, Gitea's tests), so that the server sees it work.
func TestTheHostIsAskedForATestDeliveryOfANewHook(t *testing.T) {
	each(t, func(t *testing.T, h *harness) {
		p := h.add("main")
		hk := p.(connections.Hooker)
		h.user("U1", "tang")
		h.f.AddUser("tang-h")
		h.connect(p, "U1", "tang-h")
		repo := h.f.AddRepo("tang-h", "notes", true)
		h.space("S1", "main", "U1", map[string]string{"U1": "owner"})
		r := h.followRepo("S1", "U1", repo)
		id, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/abc", Secret: "s", Branch: "main"})
		if err != nil {
			t.Fatal(err)
		}
		if err := hk.TestHook(ctx, r, id); err != nil || h.f.HookTests() != 1 {
			t.Fatalf("%v, %d tests", err, h.f.HookTests())
		}
		// A hook that is not there: the host's refusal is passed on.
		if err := hk.TestHook(ctx, r, "999"); err == nil {
			t.Fatal("a test of a hook that is not there")
		}
	})
}

// A repository at its limit of hooks (422) is a refusal like any other: no hook,
// and the reason, which the manager tries again a day later.
func TestARepositoryAtItsLimitOfHooksIsARefusal(t *testing.T) {
	each(t, func(t *testing.T, h *harness) {
		p := h.add("main")
		hk := p.(connections.Hooker)
		h.user("U1", "tang")
		h.f.AddUser("tang-h")
		h.connect(p, "U1", "tang-h")
		repo := h.f.AddRepo("tang-h", "notes", true)
		h.space("S1", "main", "U1", map[string]string{"U1": "owner"})
		r := h.followRepo("S1", "U1", repo)
		h.f.HookLimit = 1
		if _, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/a", Secret: "s", Branch: "main"}); err != nil {
			t.Fatal(err)
		}
		if _, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/b", Secret: "s", Branch: "main"}); !errors.Is(err, connections.ErrNoHookPermission) {
			t.Fatalf("%v", err)
		}
		if n := len(h.f.Hooks("tang-h/notes")); n != 1 {
			t.Fatalf("%d hooks", n)
		}
	})
}
