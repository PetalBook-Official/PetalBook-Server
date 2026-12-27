package backup

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
)

// Every table of the schema is decided once, and no list names one that is gone.
func TestEveryTableIsDecided(t *testing.T) {
	t.Parallel()
	tables, err := store.DumpTables()
	if err != nil {
		t.Fatal(err)
	}
	decided := map[string]int{}
	for _, n := range keptTables {
		decided[n]++
	}
	for n := range emptyTables {
		decided[n]++
	}
	for _, n := range tables {
		if decided[n] != 1 {
			t.Errorf("the table %s is in %d of the lists of internal/backup/decisions.go: decide whether a backup holds its rows", n, decided[n])
		}
		delete(decided, n)
	}
	for n := range decided {
		t.Errorf("internal/backup/decisions.go names the table %s, which the schema does not have", n)
	}
}

// Every name the program joins to the data directory is decided. The names are read
// from the sources: a first argument of filepath.Join that is a data directory, and
// a second that is a string or a constant.
func TestEveryFolderIsDecided(t *testing.T) {
	t.Parallel()
	found := map[string]string{} // name -> where
	consts := map[string]string{}
	type use struct {
		arg   ast.Expr
		where string
	}
	var uses []use
	fset := token.NewFileSet()
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.ValueSpec:
					for i, name := range x.Names {
						if i < len(x.Values) {
							if s, ok := literal(x.Values[i]); ok {
								consts[f.Name.Name+"."+name.Name] = s
							}
						}
					}
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Join" && len(x.Args) >= 2 && isDataDir(x.Args[0], f.Name.Name) {
						arg := x.Args[1]
						if id, ok := arg.(*ast.Ident); ok {
							arg = &ast.SelectorExpr{X: ast.NewIdent(f.Name.Name), Sel: id}
						}
						uses = append(uses, use{arg, fset.Position(x.Pos()).String()})
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range uses {
		if s, ok := literal(u.arg); ok {
			found[s] = u.where
		} else if sel, ok := u.arg.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && consts[pkg.Name+"."+sel.Sel.Name] != "" {
				found[consts[pkg.Name+"."+sel.Sel.Name]] = u.where
			}
		}
	}
	// The scan itself must see what is known to be there.
	for _, n := range []string{"spaces", "cache", "drop", "feedback", "reports", "avatars", "device-blobs", "ip-places", "published"} {
		if found[n] == "" {
			t.Errorf("the scan of the sources no longer finds %s", n)
		}
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if n == "." || strings.HasPrefix(n, ".petalbook-backup-tmp-") {
			continue
		}
		if !Decided(n) {
			t.Errorf("%s puts %q in the data directory: decide in internal/backup/decisions.go whether a backup holds it", found[n], n)
		}
	}
	for n := range keptFolders {
		if _, ok := leftFolders[n]; ok {
			t.Errorf("%s is both kept and left out", n)
		}
	}
	for n := range fileRoots {
		if _, ok := keptFolders[n]; !ok {
			t.Errorf("%s may be restored into and is not a kept folder", n)
		}
	}
}

func literal(e ast.Expr) (string, bool) {
	l, ok := e.(*ast.BasicLit)
	if !ok || l.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(l.Value)
	return s, err == nil && s != ""
}

// isDataDir says whether an expression is the data directory: something named
// DataDir or dataDir, the --data of a command, or the directory of avatar.Files.
func isDataDir(e ast.Expr, pkg string) bool {
	switch x := e.(type) {
	case *ast.CallExpr:
		return isDataDir(x.Fun, pkg)
	case *ast.Ident:
		return x.Name == "dataDir" || (pkg == "spaces" && x.Name == "abs")
	case *ast.SelectorExpr:
		return x.Sel.Name == "DataDir" || (pkg == "main" && x.Sel.Name == "data") || (pkg == "avatar" && x.Sel.Name == "Dir")
	}
	return false
}
