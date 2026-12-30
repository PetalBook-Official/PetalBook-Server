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
		attachmentsFollowed(t, f.memB, sid)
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
		attachmentsFollowed(t, f.admB, own)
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

// The plan of many moves names a space that has to wait, and only one whose
// move would be refused: an administrator's own.
func TestTheBulkPlanNamesASpaceThatHasToWait(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		own := mkServerSpace(t, f.admB, "Own")
		theirs := mkServerSpace(t, f.memB, "Theirs")
		fresh := mkServerSpace(t, f.admB, "Fresh")
		for _, s := range []string{own, theirs} {
			if j := moved(t, f.admB, f.admB, s, "tenant"); j["state"] != "done" {
				t.Fatalf("%v", j)
			}
		}
		c := f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "move_storage", "spaces": []string{own, theirs, fresh}, "mode": "server"}).want(t, 200, "")
		var held []map[string]any
		for _, x := range c.body["blockers"].([]any) {
			if b := x.(map[string]any); b["reason"] == "move_cooldown" {
				held = append(held, b)
			}
		}
		if len(held) != 1 || held[0]["space"] != own || held[0]["message"] == "" {
			t.Fatalf("%s", c.raw)
		}
		if at, err := time.Parse(time.RFC3339, held[0]["retryAt"].(string)); err != nil || at.Sub(a.clock.Now()) < 23*time.Hour {
			t.Fatalf("%s %v", c.raw, err)
		}
		// The job says the same of it and moves the others (fresh is where it
		// is asked to go).
		b := f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": c.body["confirm"]}).want(t, 202, "")
		j := waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string))
		codes := map[any]any{}
		for _, x := range j["failed"].([]any) {
			codes[x.(map[string]any)["id"]] = x.(map[string]any)["code"]
		}
		if codes[own] != "move_cooldown" || codes[theirs] != nil || j["done"] != float64(1) {
			t.Fatalf("%v", j)
		}
	})
}

// Attachments are held as the notes are: the owner waits, an administrator who
// manages the space without owning it does not.
func TestAMoveOfAttachmentsHoldsTheOwnerAndNotAnAdministrator(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := f.memB.do("POST", "/api/spaces", map[string]any{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid
		role := mkSpaceRole(t, f.admB, f.tenB, "Steward", "space.read", "space.manage")
		f.memB.adds(t, base, "adm-b", role)
		pid := f.memB.do("GET", base+"/pages", nil).body["items"].([]any)[0].(map[string]any)["id"].(string)
		f.memB.upload(base, pid, "old.txt", []byte("OLD")).want(t, 201, "")
		f.memB.do("PUT", base+"/remote/assets", connectBody("file://"+filterRemote(t))).want(t, 200, "")
		f.memB.do("POST", base+"/remote/assets/move", nil).want(t, 202, "")
		eventually(t, "the move", func() bool {
			m, _ := f.memB.do("GET", base+"/remote/assets", nil).body["move"].(map[string]any)
			return m != nil && m["state"] == "done"
		})
		f.memB.do("POST", base+"/remote/assets/move-back", nil).want(t, 409, "move_cooldown")
		f.admB.do("POST", base+"/remote/assets/move-back", nil).want(t, 202, "")
	})
}
