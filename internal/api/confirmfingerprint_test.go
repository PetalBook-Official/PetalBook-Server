package api_test

import (
	"context"
	"testing"

	"petalbook.app/server/internal/store"
)

// The server records what a space's copy is by itself, for instance shortly
// after a move. A plan that says nothing of the copy stays good through that,
// and still goes stale on what a person changed.
func TestAConfirmationOutlivesTheRecordOfTheCopy(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkServerSpace(t, f.admB, "Notes")
		noCooldown(t, a.st)
		confirm := func(action string) any {
			req := map[string]any{"action": action, "spaces": []string{sid}}
			if action == "move_storage" {
				req["mode"] = "tenant"
			}
			return f.admB.do("POST", "/api/admin/confirm", req).want(t, 200, "").body["confirm"]
		}
		act := func(tok any) result {
			return f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok})
		}
		run := func(tok any) {
			t.Helper()
			b := act(tok).want(t, 202, "")
			waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string))
		}
		cache := func(state string) {
			t.Helper()
			if err := store.SetSpaceCache(context.Background(), a.st.Q(), sid, state); err != nil {
				t.Fatal(err)
			}
		}
		// A server space has no remote, so nothing but the test writes its
		// record.
		for _, action := range []string{"pin", "unpin", "evict", "export", "disable_spaces", "enable_spaces", "move_storage"} {
			cache("")
			tok := confirm(action)
			cache(store.CacheEvicted)
			if r := act(tok); r.resp.StatusCode != 202 {
				t.Fatalf("%s: %s", action, r.raw)
			} else {
				waitJob(t, f.admB, r.body["job"].(map[string]any)["id"].(string))
			}
			cache("")
		}
		// The bulk job queues each move as a job of its own.
		eventually(t, "the move", func() bool {
			j, ok := f.admB.do("GET", "/api/spaces/"+sid+"/storage/move", nil).body["job"].(map[string]any)
			return ok && j["state"] == "done"
		})
		// The move above took it to the organization's target.
		for _, action := range []string{"pin", "move_storage", "delete_spaces"} {
			tok := confirm(action)
			f.admB.do("POST", "/api/spaces/"+sid+"/members", map[string]any{"username": "mem-b", "role": "editor"}).want(t, 201, "")
			act(tok).want(t, 409, "confirm_stale")
			f.admB.do("DELETE", "/api/spaces/"+sid+"/members/"+f.userB, nil).want(t, 204, "")
		}
		tok := confirm("pin")
		run(confirm("disable_spaces"))
		act(tok).want(t, 409, "confirm_stale")
		run(confirm("enable_spaces"))
		// Where it is stored.
		tok = confirm("evict")
		if j := moved(t, f.admB, f.admB, sid, "server"); j["state"] != "done" {
			t.Fatalf("%v", j)
		}
		act(tok).want(t, 409, "confirm_stale")
	})
}

// Deleting says what the server holds and whether an export is possible, so a
// change of either makes the confirmation stale; a record that says the same as
// before does not.
func TestADeletionConfirmationKeepsWhatItSaidOfTheCopy(t *testing.T) {
	t.Parallel()
	eachAccounts(t, moveOpts(&moveProbe{}), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		sid := mkAtTarget(f.admB, "Notes").want(t, 201, "").body["id"].(string)
		ctx := context.Background()
		cache := func(state string) {
			t.Helper()
			if err := store.SetSpaceCache(ctx, a.st.Q(), sid, state); err != nil {
				t.Fatal(err)
			}
		}
		confirm := func() any {
			return f.admB.do("POST", "/api/admin/confirm", map[string]any{"action": "delete_spaces", "spaces": []string{sid}}).want(t, 200, "").body["confirm"]
		}
		act := func(tok any) result {
			return f.admB.do("POST", "/api/admin/bulk", map[string]any{"confirm": tok})
		}
		// Evicted is never written over by the record of an open clone.
		tok := confirm()
		cache(store.CacheEvicted)
		act(tok).want(t, 409, "confirm_stale")
		// Still evicted, but its remote cannot be reached: no export any more.
		tok = confirm()
		if _, err := a.st.Q().Exec(ctx, `UPDATE remotes SET state = 'error' WHERE space_id = ? AND role = 'content'`, sid); err != nil {
			t.Fatal(err)
		}
		act(tok).want(t, 409, "confirm_stale")
		// Unknown and full are said alike.
		cache("")
		tok = confirm()
		cache(store.CacheFull)
		b := act(tok).want(t, 202, "")
		waitJob(t, f.admB, b.body["job"].(map[string]any)["id"].(string))
	})
}
