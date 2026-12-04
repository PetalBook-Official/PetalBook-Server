package coretree_test

import (
	"os"
	"path/filepath"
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
