package coretree_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"petalbook.app/server/internal/coretree"
)

// scripts/core-tree.sh replaces a copy of Core in .core/<version> that is not
// whole. What it removes must be that directory and nothing else: with a
// symbolic link at that name, and the name given with a trailing slash (what
// tab completion writes), "rm -rf" on the given name emptied the directory the
// link pointed to, a checkout of Core or a home directory.
//
// The test runs the real script in a root of its own (the server's go.mod and
// go.sum, so the script sees the pinned version) and never in this checkout.
func TestCoreTreeNeverDeletesThroughALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the script is run by make with bash; symbolic links need rights there")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"go.mod", "go.sum", "scripts/core-tree.sh"} {
		b, err := os.ReadFile(filepath.Join("..", "..", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	list := exec.Command("go", "list", "-m", "-f", "{{with .Replace}}{{.Version}}{{end}}", coretree.Module)
	list.Dir = root
	list.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := list.Output()
	version := strings.TrimSpace(string(out))
	if err != nil || version == "" {
		t.Skipf("Core is not pinned to a version here (a go.work replaces it?): %q, %v", version, err)
	}

	// Something that is not the script's copy, with a file worth keeping, and
	// that looks enough like Core to pass every check but the marker.
	victim := t.TempDir()
	precious := filepath.Join(victim, "precious.txt")
	for name, body := range map[string]string{precious: "keep\n", filepath.Join(victim, "go.mod"): "module " + coretree.Module + "\n"} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, ".core"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, ".core", version)
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}

	for _, arg := range []string{".core/" + version + "/", ".core/" + version, link + "/"} {
		cmd := exec.Command("bash", "scripts/core-tree.sh", arg)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
		msg, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 {
			t.Errorf("%s: want the script to refuse with status 2, got %v\n%s", arg, err, msg)
		}
		if _, err := os.Stat(precious); err != nil {
			t.Fatalf("%s: the script removed a file of the directory the link points to: %v\n%s", arg, err, msg)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s: the link itself is gone or replaced: %v", arg, err)
		}
	}
}
