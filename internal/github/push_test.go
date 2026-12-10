package github_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"petalbook.app/server/internal/connections"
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

// GitHub has no webhook a person's token can make: the App's user-to-server
// token has only the App's permissions, which do not include webhooks, so GitHub
// answers 403 whoever the person is on the repository. The fake says the same.
func TestGitHubRefusesAWebhookMadeWithTheAppsUserToken(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AddRepo("tang", "notes", true)
		tok := w.f.AccessTokenOf("tang")
		req, _ := http.NewRequest("POST", w.f.URL+"/repos/tang/notes/hooks", strings.NewReader(`{"name":"web","config":{"url":"https://x.example.test/h"},"events":["push"]}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 || w.f.HookAttempts() != 1 {
			t.Fatalf("%d, %d attempts", resp.StatusCode, w.f.HookAttempts())
		}
		if _, ok := any(w.svc).(connections.Hooker); ok {
			t.Fatal("the GitHub provider offers per-space webhooks")
		}
	})
}

// A GitHub remote of a person's connection is covered by the App's push events
// where the App is installed on the repository, and not elsewhere; a remote
// through the App always is.
func TestAPersonsGitHubRemoteIsCoveredWhereTheAppIsInstalled(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		w := newWorld(t, st)
		w.f.AddRepo("tang", "mine", true)
		repo := w.f.AddRepo("kazuhahub", "notes", true)
		w.space("S1", store.Remote{Provider: "github", Via: "user", CredUserID: "U1", RepoID: repo.ID})
		r, err := store.GetRemote(ctx, st.Q(), "S1", store.RoleContent)
		if err != nil {
			t.Fatal(err)
		}
		var pc connections.PushCoverer = w.svc
		// kazuhahub has the App installed (all repositories).
		r.URL = "https://github.com/kazuhahub/notes.git"
		if ok, err := pc.PushCovered(ctx, r); err != nil || !ok {
			t.Fatalf("installed: %v %v", ok, err)
		}
		// tang has not.
		r.URL = "https://github.com/tang/mine.git"
		if ok, err := pc.PushCovered(ctx, r); err != nil || ok {
			t.Fatalf("not installed: %v %v", ok, err)
		}
		r.Via = "app"
		if ok, err := pc.PushCovered(ctx, r); err != nil || !ok {
			t.Fatalf("through the App: %v %v", ok, err)
		}
	})
}
