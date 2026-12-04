package localapi

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// codesFile is the list of every error code the server can send. The server
// keeps it equal to the codes in its source and Core's (its
// TestErrorCodesListIsCurrent writes it); here Core checks that every code its
// own source can send is on it, so that the web app has a text for each.
const codesFile = "../../web/src/i18n/errorCodes.json"

// The type names whose `Code` field is not an HTTP error code of the API: JSON-RPC
// and MCP tool errors are for agents, the notices and the problems of a file are shown by their own pages, and a
// sign-in's ssoError is the sso_error of the redirect that ends it (the sign-in page explains it).
var notAPICode = map[string]bool{"mcpError": true, "jsonrpc.Error": true, "Notice": true, "page.Problem": true, "ssoError": true}

// errorCodesInSource finds every error code in the non-test Go files under
// roots (a copy of the server's scanner, internal/api/errcodes_test.go, which
// reads the server's source and Core's together): the code argument of writeError and coded, the Error of an errorBody (in localapi, WriteError and ErrorBody),
// the code or Code of an error value (a TemplateError's first value too), and the Code* constants. It reads the source
// instead of running the server, so a code is found when it is added, whether or
// not a test reaches it.
func errorCodesInSource(t *testing.T, roots []string) []string {
	t.Helper()
	found := map[string]bool{}
	str := func(e ast.Expr) (string, bool) {
		lit, ok := e.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(lit.Value)
		return s, err == nil && s != ""
	}
	typeName := func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			if p, ok := x.X.(*ast.Ident); ok {
				return p.Name + "." + x.Sel.Name
			}
		case *ast.StarExpr:
			return ""
		}
		return ""
	}
	// statusLike: an HTTP status as the first argument (http.StatusX or a number).
	statusLike := func(e ast.Expr) bool {
		switch x := e.(type) {
		case *ast.BasicLit:
			return x.Kind == token.INT
		case *ast.SelectorExpr:
			p, ok := x.X.(*ast.Ident)
			return ok && p.Name == "http"
		}
		return false
	}
	fset := token.NewFileSet()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					var name string
					switch fn := x.Fun.(type) {
					case *ast.Ident:
						name = fn.Name
					case *ast.SelectorExpr:
						name = fn.Sel.Name
					}
					// The helpers that answer with a status and a code: where the code is.
					// (WriteError and ErrorBody are localapi's spellings of writeError and errorBody.)
					idx := map[string]int{"writeError": 2, "WriteError": 2, "coded": 1, "refuse": 1, "errf": 1, "Errorf": 2, "connError": 3, "err": 1}[name]
					if idx == 0 || len(x.Args) <= idx {
						break
					}
					// errf of the auth package takes a kind and a format, not a status and a code.
					if name == "errf" || name == "err" {
						if !statusLike(x.Args[0]) {
							break
						}
					}
					if s, ok := str(x.Args[idx]); ok {
						found[s] = true
					}
				case *ast.CompositeLit:
					// An anonymous struct written with positional values: the one whose
					// field is tagged json:"error" says the code.
					if st, ok := x.Type.(*ast.StructType); ok {
						i := 0
						for _, fld := range st.Fields.List {
							n := max(len(fld.Names), 1)
							if fld.Tag != nil && strings.Contains(fld.Tag.Value, `json:"error"`) && i < len(x.Elts) {
								if s, ok := str(x.Elts[i]); ok {
									found[s] = true
								}
							}
							i += n
						}
					}
					tn := typeName(x.Type)
					if notAPICode[tn] {
						break
					}
					// A TemplateError is written with positional values: its code first.
					if tn == "TemplateError" && len(x.Elts) > 0 {
						if s, ok := str(x.Elts[0]); ok {
							found[s] = true
						}
					}
					for _, el := range x.Elts {
						kv, ok := el.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						k, _ := kv.Key.(*ast.Ident)
						if k == nil {
							continue
						}
						switch k.Name {
						case "Code", "code":
							if s, ok := str(kv.Value); ok {
								found[s] = true
							}
						case "Error":
							if tn == "errorBody" || tn == "ErrorBody" || tn == "localapi.ErrorBody" {
								if s, ok := str(kv.Value); ok {
									found[s] = true
								}
							}
						}
					}
				case *ast.GenDecl:
					if x.Tok != token.CONST {
						break
					}
					for _, sp := range x.Specs {
						vs := sp.(*ast.ValueSpec)
						for i, name := range vs.Names {
							if strings.HasPrefix(strings.ToLower(name.Name), "code") && i < len(vs.Values) {
								if s, ok := str(vs.Values[i]); ok {
									found[s] = true
								}
							}
						}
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
	out := make([]string, 0, len(found))
	for c := range found {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// TestCoreErrorCodesAreListed: every error code in the source of Core (engine/,
// client/ and internal/) is on web/src/i18n/errorCodes.json. A new code fails
// here until the list has it (the server's -update-codes, run with
// PETALBOOK_CORE_DIR naming this checkout, writes the list), and then the web
// test fails until the code has a Chinese and an English text.
func TestCoreErrorCodesAreListed(t *testing.T) {
	t.Parallel()
	codes := errorCodesInSource(t, []string{"../../engine", "../../client", "../../internal"})
	if len(codes) == 0 {
		t.Fatal("the scan found no error codes: it no longer sees the source")
	}
	data, err := os.ReadFile(codesFile)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	if err := json.Unmarshal(data, &listed); err != nil {
		t.Fatal(err)
	}
	on := map[string]bool{}
	for _, c := range listed {
		on[c] = true
	}
	for _, c := range codes {
		if !on[c] {
			t.Errorf("error code %q is in the source and not on web/src/i18n/errorCodes.json", c)
		}
	}
}
