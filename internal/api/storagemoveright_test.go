package api_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"petalbook.app/server/internal/store"
)

// A move that waits goes on only while the person who asked for it may still
// make it: it is asked when the move starts and again before the space is
// switched.
func TestAMoveEndsWhenItsPersonMayNoLongerMakeIt(t *testing.T) {
	t.Parallel()
	const gone = "may not move this space any more"
	probe := &moveProbe{}
	eachAccounts(t, moveOpts(probe), func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		first, second := mkServerSpace(t, f.memB, "First"), mkServerSpace(t, f.memB, "Second")
		owner, _, err := store.SpaceOwner(context.Background(), a.st.Q(), first)
		if err != nil || owner == nil {
			t.Fatal(owner, err)
		}
		person := owner.ID

		// The first holds the organization's slot; the second waits behind it.
		held, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		var mu sync.Mutex
		ran := map[string]bool{}
		probe.at("history", func(_ context.Context, space string) error {
			mu.Lock()
			ran[space] = true
			mu.Unlock()
			once.Do(func() { close(held); <-release })
			return nil
		})
		j1 := startMove(f.memB, first, "tenant").want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		<-held
		j2 := startMove(f.memB, second, "tenant").want(t, 202, "").body["job"].(map[string]any)["id"].(string)
		if _, err := a.st.Q().Exec(context.Background(), `UPDATE users SET disabled = ? WHERE id = ?`, 1, person); err != nil {
			t.Fatal(err)
		}
		close(release)
		// The first was running: it is asked again before the switch.
		for i, id := range []string{j1, j2} {
			j := waitJob(t, f.admB, id)
			if msg, _ := j["error"].(string); j["state"] != "failed" || !strings.Contains(msg, gone) {
				t.Fatalf("move %d: %v", i+1, j)
			}
		}
		if ran[second] {
			t.Fatal("the second move was begun")
		}
		for _, sid := range []string{first, second} {
			if mode, _, err := store.GetSpaceMode(context.Background(), a.st.Q(), sid); err != nil || mode != "server" {
				t.Fatalf("%s %v", mode, err)
			}
		}
	})
}
