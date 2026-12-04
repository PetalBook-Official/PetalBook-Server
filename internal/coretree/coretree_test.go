package coretree_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"petalbook.app/server/internal/coretree"
)

func TestDirIsCore(t *testing.T) {
	if os.Getenv(coretree.Env) != "" {
		t.Skipf("%s is set; Dir returns it as given", coretree.Env)
	}
	mod, err := os.ReadFile(filepath.Join(coretree.Dir(t), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(string(mod), "\n"); first != "module petalbook.app/core" {
		t.Errorf("the go.mod Dir found starts with %q", first)
	}
}

// fatalTB records the message of a Fatalf and ends the goroutine, as testing.T
// does, so a test can see WritableDir refuse.
type fatalTB struct {
	testing.TB
	msg string
}

func (f *fatalTB) Helper() {}

func (f *fatalTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// writableDir runs coretree.WritableDir with $PETALBOOK_CORE_DIR set to dir and
// returns what it returned, or the message it failed with.
func writableDir(t *testing.T, dir string) (got, failed string) {
	t.Setenv(coretree.Env, dir)
	tb := &fatalTB{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		got = coretree.WritableDir(tb, "update-x")
	}()
	<-done
	return got, tb.msg
}

// WritableDir writes only into a checkout of Core: a path that is relative
// (read from each test's own package directory) or that names anything but
// the root of module petalbook.app/core is refused with what was expected.
func TestWritableDirIsACheckoutOfCore(t *testing.T) {
	core := t.TempDir()
	if err := os.WriteFile(filepath.Join(core, "go.mod"), []byte("module petalbook.app/core\n\ngo 1.27\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "go.mod"), []byte("module petalbook.app/server\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, failed := writableDir(t, core); failed != "" || got != core {
		t.Errorf("a checkout of Core: got %q, failed with %q", got, failed)
	}
	for name, dir := range map[string]string{
		"relative":     "core",
		"no go.mod":    t.TempDir(),
		"other module": other,
		"missing":      filepath.Join(core, "typo"),
	} {
		_, failed := writableDir(t, dir)
		if !strings.Contains(failed, "petalbook.app/core") || !strings.Contains(failed, coretree.Env) {
			t.Errorf("%s (%s): failed with %q, want a message that names %s and module petalbook.app/core", name, dir, failed, coretree.Env)
		}
	}
	if _, failed := writableDir(t, "core"); !strings.Contains(failed, "absolute") {
		t.Errorf("a relative path failed with %q, want it to ask for an absolute one", failed)
	}
}

// A copy of Core in .core/ (make core-tree) is what make release builds and
// stamps with the pinned version: a generated file written there would ship
// as if it were that version's, so WritableDir refuses any path with a .core
// element, even when it holds a real go.mod of Core or is reached through a
// symbolic link.
func TestWritableDirIsNotACopyInDotCore(t *testing.T) {
	copyDir := filepath.Join(t.TempDir(), ".core", "v0.1.0")
	if err := os.MkdirAll(copyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, "go.mod"), []byte("module petalbook.app/core\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "core")
	if err := os.Symlink(copyDir, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{copyDir, copyDir + string(filepath.Separator), link} {
		got, failed := writableDir(t, dir)
		if !strings.Contains(failed, ".core") || !strings.Contains(failed, coretree.Env) {
			t.Errorf("%s: got %q, failed with %q, want a refusal that names .core and %s", dir, got, failed, coretree.Env)
		}
	}
}
