// Package coretree finds the files of Core (module petalbook.app/core) for the
// server's tests that read them: the web app's generated registries, its list of
// error codes and docs/api.md. Those files belong to Core; the server only
// checks that they agree with its own source.
package coretree

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// Env names a checkout of Core to use instead of the module the server builds
// with. Writing a file of Core (a test's -update-* flag) needs it, so that a
// regenerated file lands in a checkout that a Core change can carry.
const Env = "PETALBOOK_CORE_DIR"

var (
	listOnce sync.Once
	listDir  string
	listErr  error
)

// Dir is the root directory of Core: $PETALBOOK_CORE_DIR when that is set,
// otherwise the directory of the module petalbook.app/core the server builds
// with (go list -m).
func Dir(t testing.TB) string {
	t.Helper()
	if d := os.Getenv(Env); d != "" {
		return d
	}
	listOnce.Do(func() {
		var out []byte
		out, listErr = exec.Command("go", "list", "-m", "-f={{.Dir}}", "petalbook.app/core").Output()
		listDir = strings.TrimSpace(string(out))
	})
	if listErr != nil || listDir == "" {
		t.Fatalf("go list -m petalbook.app/core: %v", listErr)
	}
	return listDir
}

// WritableDir is the checkout of Core named by $PETALBOOK_CORE_DIR, for a test
// that writes a file of Core. It fails the test when the variable is not set:
// the module the server builds with may be a read-only copy.
func WritableDir(t testing.TB, flag string) string {
	t.Helper()
	d := os.Getenv(Env)
	if d == "" {
		t.Fatalf("-%s writes files of Core: set %s to the checkout of Core to write them to (in this repository: %s=$PWD/core)", flag, Env, Env)
	}
	return d
}
