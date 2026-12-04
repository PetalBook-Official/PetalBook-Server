package boundary

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Core has no roles: a host tells its handlers what the caller may do
// (client/localapi's Call and Opened: CanManage, ViaAdmin, and the host's own
// checks). A server runs those handlers in accounts mode and hands them the
// caller's facts, so a check of a role name or of the site-administrator flag
// written in Core would decide access in that server unseen. This test parses
// every non-test Go file of Core and fails on any check rolechecks_test.go
// finds; unlike a server's scan, no directory is allowed one. The server runs
// the same scan over Core too.
func TestNoRoleChecksInCore(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	for _, dir := range coreScanDirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			for _, pos := range roleChecks(f) {
				t.Errorf("%s:%s: a check of a role name or the site-administrator flag; Core has no roles: let the host decide and say what the caller may do",
					filepath.ToSlash(rel), strconv.Itoa(fset.Position(pos).Line))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// A package of Core outside the directories the scan walks would never be
// read by it, here or in a server. Every package is in a set (see
// TestEveryPackageIsInASet), so it is enough that every package of the sets
// lies under one of those directories.
func TestRoleScanReachesEveryPackageOfTheSets(t *testing.T) {
	walked := map[string]bool{}
	for _, d := range coreScanDirs {
		walked[d] = true
	}
	for _, set := range [][]string{enginePackages, clientPackages, testSupportPackages} {
		for _, p := range set {
			top, _, _ := strings.Cut(p, "/")
			if !walked[top] {
				t.Errorf("%s is under %s/, which the role-check scan does not walk: add the directory to coreScanDirs (rolechecks_test.go, in Core and in the server)", p, top)
			}
		}
	}
}
