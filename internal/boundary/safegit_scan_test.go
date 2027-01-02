package boundary

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// PetalBook never force-pushes, deletes or rewrites anything on a remote
// (docs/design/storage-and-sync.md in PetalBook-Core, 4.1). Every git command is
// started by Core's engine/gitstore, whose safegit.go alone builds or refuses
// the dangerous ones; gitstore's own tests prove that for Core's source. These
// are the same static checks over the server's non-test source: no dangerous
// word, no push command line, and no git started with os/exec.

// serverSources lists the Go files under cmd and internal that are not tests.
func serverSources(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				files = append(files, p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) < 20 {
		t.Fatalf("found only %d sources", len(files))
	}
	return files
}

func TestServerHasNoForcePush(t *testing.T) {
	t.Parallel()
	words := []string{"--force", "force-with-lease", "--mirror", "--delete", "--prune", "update-ref",
		`"-f"`, `"-d"`, `"-D"`, `"+refs`, `"+HEAD`, `"+"+`, "HEAD:refs/"}
	for _, f := range serverSources(t) {
		b, _ := os.ReadFile(f)
		for i, line := range strings.Split(string(b), "\n") {
			for _, w := range words {
				if strings.Contains(line, w) {
					t.Errorf("%s:%d mentions %q; only Core's engine/gitstore/safegit.go may build or refuse such commands", f, i+1, w)
				}
			}
		}
	}
}

// eventLine is a line about webhook events (Event, events), not a word that
// only contains the letters, such as "prevent".
var eventLine = regexp.MustCompile(`Event|\bevents?\b`)

func TestServerRunsNoGitAndBuildsNoPush(t *testing.T) {
	t.Parallel()
	for _, f := range serverSources(t) {
		src, _ := os.ReadFile(f)
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == "os/exec" && strings.Contains(string(src), `"git"`) {
				t.Errorf("%s runs git itself: git must only be started by Core's engine/gitstore runner", f)
			}
		}
		for i, line := range strings.Split(string(src), "\n") {
			// Not a command: a field of GitHub's repository answer (`json:"push"`),
			// a comment, a webhook event's name (a line about events), the mode
			// of a space's updates in the API (spaces.UpdatesPush), and how
			// many get a push notice of an announcement.
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") || eventLine.MatchString(line) || trimmed == `UpdatesPush = "push"` || trimmed == `line["push"] = reach.Push` {
				continue
			}
			if strings.Contains(strings.ReplaceAll(line, "`json:\"push\"`", ""), `"push"`) {
				t.Errorf("%s:%d: a push command line must be built by pushArgs in Core's engine/gitstore/safegit.go", f, i+1)
			}
		}
	}
}
