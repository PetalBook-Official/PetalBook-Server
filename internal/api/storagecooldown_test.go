package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
)

// A space is not moved again at once by the people who own it; an administrator
// acting for them is not held, and the site's administrators set how long.
func TestAMoveCooldown(t *testing.T) {
	t.Parallel()
	const key = "/api/admin/settings/storage.moveCooldownHours"
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.memB, "Theirs")
		if j := moved(t, f.memB, f.admB, sid, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		r := startMove(f.memB, sid, "server").want(t, 409, "move_cooldown")
		at, err := time.Parse(time.RFC3339, r.body["retryAt"].(string))
		if err != nil || at.Sub(a.clock.Now()) < 23*time.Hour || at.Sub(a.clock.Now()) > 24*time.Hour || r.resp.Header.Get("Retry-After") == "" {
			t.Fatalf("%s %v %q", r.raw, err, r.resp.Header.Get(http.CanonicalHeaderKey("Retry-After")))
		}
		// The owner reads it with the last move.
		if got := f.memB.do("GET", "/api/spaces/"+sid+"/storage/move", nil).want(t, 200, "").body["retryAt"]; got != r.body["retryAt"] {
			t.Fatalf("%v", got)
		}
		// An administrator who does not own the space may.
		if j := moved(t, f.admB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		// Not for a space of their own.
		own := mkServerSpace(t, f.admB, "Own")
		if j := moved(t, f.admB, f.admB, own, "tenant"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		startMove(f.admB, own, "server").want(t, 409, "move_cooldown")
		// The site's administrators set it, for the whole site, up to 720 hours.
		f.admB.do("PUT", key, map[string]any{"value": 0}).want(t, 403, "forbidden")
		f.root.do("PUT", key, map[string]any{"value": 721}).want(t, 400, "invalid")
		f.root.do("PUT", "/api/admin/tenants/"+f.tenB+"/settings/storage.moveCooldownHours", map[string]any{"siteRule": map[string]any{"value": 0}}).want(t, 404, "not_found")
		f.root.do("PUT", key, map[string]any{"value": 0}).want(t, 200, "")
		if j := moved(t, f.admB, f.admB, own, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
	})
}

// noCooldown lets a test move a space back and forth.
func noCooldown(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := settings.Of(st).SetSite(context.Background(), settings.StorageMoveCooldownHours, settings.Change{HasValue: true, Value: int64(0)}); err != nil {
		t.Fatal(err)
	}
}
