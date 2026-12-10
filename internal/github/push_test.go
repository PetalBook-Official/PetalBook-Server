package github_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"petalbook.app/server/internal/connections"
	"petalbook.app/server/internal/github"
	"petalbook.app/server/internal/githubapp"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// The App's events are read from GitHub when it is saved and again every day:
// `push` among them is what lets the spaces that follow through it be told.
func TestTheAppsEventsAreReadWhenSavedAndOnceADay(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		v := h.configure()
		if !v.PushEvents || len(v.Events) != 1 || v.Events[0] != "push" || !h.svc.PushOn(ctx) {
			t.Fatalf("%+v", v)
		}
		// The owner takes `push` away on GitHub: the daily look sees it.
		h.f.AppEvents = []string{"installation"}
		if !h.svc.PushOn(ctx) {
			t.Fatal("the change was known before the look")
		}
		if err := h.svc.RefreshEvents(ctx); err != nil {
			t.Fatal(err)
		}
		v, err := h.svc.View(ctx)
		if err != nil || v.PushEvents || h.svc.PushOn(ctx) {
			t.Fatalf("%+v %v", v, err)
		}
		a, _ := h.svc.AdminView(ctx)
		raw, _ := json.Marshal(a)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["pushEvents"] != false || len(m["events"].([]any)) != 1 {
			t.Fatalf("%s", raw)
		}
		// Without a webhook secret no delivery is believed, so pushes are not "on".
		h.f.AppEvents = []string{"push"}
		_ = h.svc.RefreshEvents(ctx)
		if !h.svc.PushOn(ctx) {
			t.Fatal("push events are back")
		}
	})
}

// A `push` event is believed only with the App's signature; what the server
// takes from it is the repository, the ref and the commit.
func TestAPushEventIsReadOnlyAfterItsSignatureIsChecked(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		h.configure()
		body := []byte(`{"ref":"refs/heads/main","after":"abc123","repository":{"id":881234567},"commits":[]}`)
		res, err := h.svc.Webhook(receiving(ctx), "push", githubapp.Sign(h.f.WebhookSecret, body), body)
		if err != nil || res.Push == nil || res.Push.RepoID != 881234567 || res.Push.Ref != "refs/heads/main" || res.Push.After != "abc123" {
			t.Fatalf("%+v %v", res, err)
		}
		for _, sig := range []string{"", "sha256=00", githubapp.Sign("another secret", body)} {
			_, err := h.svc.Webhook(receiving(ctx), "push", sig, body)
			if status(err) != http.StatusUnauthorized {
				t.Fatalf("%q: %v", sig, err)
			}
		}
		// Not JSON of a push: nothing to wake, and no error either.
		junk := []byte(`not json`)
		if res, err := h.svc.Webhook(receiving(ctx), "push", githubapp.Sign(h.f.WebhookSecret, junk), junk); err != nil || res.Push != nil {
			t.Fatalf("%+v %v", res, err)
		}
	})
}

// A person's own token puts a webhook on their repository, and takes it off;
// someone who cannot push there gets none, and says so.
func TestAPersonalTokenMakesAndDeletesARepositoryWebhook(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		repo := w.f.AddRepo("tang", "notes", true)
		w.space("S1", store.Remote{Provider: "github", Via: "user", CredUserID: "U1", RepoID: repo.ID})
		if err := store.AddMember(ctx, st.Q(), "S1", "U1", "owner", w.now); err != nil {
			t.Fatal(err)
		}
		r, err := store.GetRemote(ctx, st.Q(), "S1", store.RoleContent)
		if err != nil {
			t.Fatal(err)
		}
		r.URL = "https://github.com/tang/notes.git"
		var hk connections.Hooker = w.svc
		if hk.HookKind() != "github" {
			t.Fatal(hk.HookKind())
		}
		id, err := hk.CreateHook(ctx, r, connections.HookRequest{URL: publicURL + "/api/hooks/abc", Secret: "s3cret", Branch: "main"})
		if err != nil || id == "" {
			t.Fatalf("%q %v", id, err)
		}
		got := w.f.Hooks("tang/notes")
		if len(got) != 1 || got[0].URL != publicURL+"/api/hooks/abc" || got[0].Secret != "s3cret" || got[0].ContentType != "json" || len(got[0].Events) != 1 || got[0].Events[0] != "push" {
			t.Fatalf("%+v", got)
		}
		if err := hk.DeleteHook(ctx, r, id); err != nil || len(w.f.Hooks("tang/notes")) != 0 {
			t.Fatalf("%v", err)
		}
		if err := hk.DeleteHook(ctx, r, id); err != nil {
			t.Fatalf("a hook that is gone: %v", err)
		}
		// A repository the person cannot push to: no hook, and the reason.
		w.f.AddUser("other")
		other := w.f.AddRepo("other", "private", true)
		r2 := *r
		r2.URL, r2.RepoID = "https://github.com/other/private.git", other.ID
		if _, err := hk.CreateHook(ctx, &r2, connections.HookRequest{URL: publicURL + "/api/hooks/abd", Secret: "x"}); !errors.Is(err, connections.ErrNoHookPermission) {
			t.Fatalf("%v", err)
		}
		// The App's own token (via app) makes none: its webhook tells of pushes.
		r3 := *r
		r3.Via = "app"
		if _, err := hk.CreateHook(ctx, &r3, connections.HookRequest{URL: publicURL + "/api/hooks/abe", Secret: "x"}); !errors.Is(err, connections.ErrNoHookPermission) {
			t.Fatalf("%v", err)
		}
		_ = github.ProviderID
	})
}
