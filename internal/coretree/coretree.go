// Package coretree finds the files of Core (module petalbook.app/core) for the
// server's tests that read them: the web app's generated registries, its list of
// error codes and docs/api.md. Those files belong to Core; the server only
// checks that they agree with its own source.
package coretree

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
// with (go list -m): the read-only copy in the module cache, or the checkout
// a go.work replaces it with. Tests only read it.
func Dir(t testing.TB) string {
	t.Helper()
	if d := os.Getenv(Env); d != "" {
		return d
	}
	listOnce.Do(func() {
		listDir, listErr = moduleDir()
		if listErr == nil && listDir == "" {
			// Not in the module cache yet (nothing built has needed it):
			// download it, then ask again.
			if out, err := exec.Command("go", "mod", "download", Module).CombinedOutput(); err != nil {
				listErr = fmt.Errorf("go mod download %s: %v: %s", Module, err, out)
				return
			}
			listDir, listErr = moduleDir()
		}
	})
	if listErr != nil || listDir == "" {
		t.Fatalf("go list -m %s: %v", Module, listErr)
	}
	return listDir
}

// moduleDir is the directory of Core that the server builds with, which is
// "" when the module is not in the module cache yet. It is read-only when it
// is in the module cache.
func moduleDir() (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f={{.Dir}}", Module).Output()
	if err != nil {
		return "", fmt.Errorf("go list -m %s: %w", Module, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Module is the module path of Core.
const Module = "petalbook.app/core"

// WritableDir is the checkout of Core named by $PETALBOOK_CORE_DIR, for a test
// that writes a file of Core. It fails the test when the variable is not set
// (the module the server builds with may be a read-only copy), and before
// anything is written when it is not an absolute path to a directory whose
// go.mod is module petalbook.app/core: a relative path would be read from each
// test's own package directory, and a typo would write files somewhere else.
// A path with a .core element is refused as well: that is a copy of a version
// of Core (make core-tree), which make release builds and stamps with that
// version, so a file written there would ship as that version's.
func WritableDir(t testing.TB, flag string) string {
	t.Helper()
	d := os.Getenv(Env)
	if d == "" {
		t.Fatalf("-%s writes files of Core: set %s to the checkout of Core to write them to (a clone of github.com/PetalBook-Official/PetalBook-Core; see CONTRIBUTING.md)", flag, Env)
	}
	want := fmt.Sprintf("%s must be the absolute path of a checkout of Core, whose go.mod is module %s", Env, Module)
	if !filepath.IsAbs(d) {
		t.Fatalf("-%s: %s is %q, which is not absolute; %s", flag, Env, d, want)
	}
	if hasDotCore(d) {
		t.Fatalf("-%s: %s is %q, a copy of Core in .core/ (make core-tree), which make release builds and stamps as the pinned version; %s, and outside .core/", flag, Env, d, want)
	}
	if real, err := filepath.EvalSymlinks(d); err == nil && hasDotCore(real) {
		t.Fatalf("-%s: %s is %q, which leads to %q, a copy of Core in .core/ (make core-tree), which make release builds and stamps as the pinned version; %s, and outside .core/", flag, Env, d, real, want)
	}
	mod, err := os.ReadFile(filepath.Join(d, "go.mod"))
	if err != nil {
		t.Fatalf("-%s: %s is %q: %v; %s", flag, Env, d, err, want)
	}
	if got := modulePath(mod); got != Module {
		t.Fatalf("-%s: %s is %q, whose go.mod is module %q; %s", flag, Env, d, got, want)
	}
	return d
}

// hasDotCore says whether a path has an element named .core.
func hasDotCore(p string) bool {
	for _, e := range strings.Split(filepath.ToSlash(p), "/") {
		if e == ".core" {
			return true
		}
	}
	return false
}

// modulePath is the path of the module directive of a go.mod, or "".
func modulePath(mod []byte) string {
	for _, line := range strings.Split(string(mod), "\n") {
		line, _, _ = strings.Cut(line, "//")
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "module" {
			return strings.Trim(f[1], "\"`")
		}
	}
	return ""
}
