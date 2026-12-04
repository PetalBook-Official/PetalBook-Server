package boundary

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"petalbook.app/server/internal/coretree"
)

// What a caller may do is asked of their permission keys, through one path
// (internal/authz, and allow/can in internal/api), never of the account's role
// name or site-administrator flag (docs/design/auth-and-permissions.md §16).
// Rules about the account acted on ask store.User (IsAdmin, IsSiteAdmin).
//
// This test reads the syntax of every Go file of the server outside those two
// packages, and of every Go file of Core (the server runs Core's handlers in
// accounts mode and hands them the caller's facts: Role, ViaAdmin, SiteAdmin),
// with no type checking: it parses, which takes a fraction of a second. It
// fails on:
//   - a comparison of a role with "admin" (x.Role == "admin", role != "admin");
//   - .SiteAdmin used as a condition: an operand of && or ||, negated, an if or
//     for condition, or compared with anything but nil. Copying the field
//     (SiteAdmin: req.SiteAdmin, a function argument) is not a condition;
//   - a switch on a role with a case "admin", and strings.EqualFold of a role
//     and "admin";
//   - a local the function reads .SiteAdmin into, used as such a condition;
//   - a call of isSiteAdmin, the helper this replaced.
//
// Core runs the same scan over its own source (its internal/boundary), so a
// role check written there fails before a server takes that version.
var authzScanAllowed = []string{"internal/authz/", "internal/store/"}

// coreScanDirs are the directories of Core that hold its Go source.
var coreScanDirs = []string{"cmd", "engine", "client", "internal", "testguard"}

func TestNoRoleChecksOutsideAuthz(t *testing.T) {
	found := scanRoleChecks(t, filepath.Join("..", ".."), []string{"internal", "cmd"}, authzScanAllowed)
	// Core is read where the server builds it from, which may be the
	// read-only module cache: the scan only reads.
	for _, f := range scanRoleChecks(t, coretree.Dir(t), coreScanDirs, nil) {
		found = append(found, "Core's "+f)
	}
	for _, f := range found {
		t.Errorf("%s: a check of a role name or the site-administrator flag; ask a permission key (authz, allow/can) for the caller, or store.User for the account acted on", f)
	}
}

// scanRoleChecks parses the non-test Go files under dirs of root, skipping the
// allowed directories (relative to root, with a trailing slash), and returns
// each role check as file:line relative to root.
func scanRoleChecks(t *testing.T, root string, dirs, allowed []string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var found []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				for _, a := range allowed {
					if rel+"/" == a {
						return filepath.SkipDir
					}
				}
				if d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, pos := range roleChecks(f) {
				p := fset.Position(pos)
				found = append(found, rel+":"+strconv.Itoa(p.Line))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return found
}

// The scanner is kept in two copies, rolechecks_test.go here and in Core's
// internal/boundary; they must be the same text after the package clause.
func TestRoleCheckScannerIsCoresCopy(t *testing.T) {
	const name = "rolechecks_test.go"
	ours := afterPackageClause(t, name)
	theirs := afterPackageClause(t, filepath.Join(coretree.Dir(t), "internal", "boundary", name))
	if !bytes.Equal(ours, theirs) {
		t.Errorf("internal/boundary/%s differs from Core's copy; make the same change in both", name)
	}
}

func afterPackageClause(t *testing.T, path string) []byte {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.PackageClauseOnly)
	if err != nil {
		t.Fatal(err)
	}
	return src[fset.Position(f.Name.End()).Offset:]
}
