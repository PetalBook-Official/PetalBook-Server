package spaces

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// What a failed move says to people has nothing of what Git or a platform said,
// and a code to tell its cases apart.
func TestAFailedMoveSaysNothingThatGitSaid(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		const said = "SAID-BY-THE-PLATFORM-7f3a"
		var e *resumeEnv
		e = newResumeEnv(t, st, false, func(_ context.Context, _, step string) error {
			if step == "created" {
				hook := filepath.Join(e.f.BareDir("kazuhahub/notes"), "hooks", "pre-receive")
				if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(hook, []byte("#!/bin/sh\necho "+said+" >&2\nexit 1\n"), 0o755); err != nil {
					t.Error(err)
				}
			}
			return nil
		})
		e.runOn()
		j := e.start(ModeTenant)
		got := jobEnded(t, e.m, j.ID)
		if got.State != store.JobFailed || len(got.Failed) != 1 || got.Failed[0].Code != "remote_refused" || got.Failed[0].Error != got.Error {
			t.Fatalf("%s %q %+v", got.State, got.Error, got.Failed)
		}
		if strings.Contains(got.Error, said) || got.Error != "The repository refused the credential or the push." {
			t.Fatalf("%q", got.Error)
		}
		if !strings.Contains(e.logs.String(), said) {
			t.Fatal("what was said is not in the log")
		}
	})
}
