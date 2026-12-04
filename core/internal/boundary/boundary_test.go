// Package boundary pins the engine/server import boundary described in the
// server's docs/design/overview.md ("The boundary between the engine and the
// server"), and the client set above the engine that the client-only engine
// (cmd/petalbook-engine) is built from, and keeps role checks out of Core
// (authz_scan_test.go). It holds only these tests.
package boundary

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// module is this module's path plus "/", read from go.mod (never written out
// here, so moving the repository needs no change).
var (
	module     string
	moduleOnce sync.Once
	moduleErr  error
)

func readModule(t *testing.T) {
	t.Helper()
	moduleOnce.Do(func() {
		m, err := exec.Command("go", "list", "-m").Output()
		module, moduleErr = strings.TrimSpace(string(m))+"/", err
	})
	if moduleErr != nil {
		t.Fatalf("go list -m: %v", moduleErr)
	}
}

// enginePackages are the packages a single-user offline client embeds: pages,
// the index, git storage and one space. Keep in step with the design doc.
var enginePackages = []string{
	"engine/space", "engine/gitstore", "engine/index", "engine/page",
	"internal/links",
	// Leaf helpers the engine uses; they carry no server concept either.
	"engine/langtag", "engine/sentence", "internal/icons", "internal/yamlfile",
}

// forbiddenExternal are import paths the engine may not reach: the server
// (its module, which builds on Core), the server side of HTTP, mail, and
// server databases. An entry matches itself and everything below it. The
// embedded SQLite driver is allowed, since the index is a local SQLite file.
var forbiddenExternal = []string{
	"petalbook.app/server",
	"net/http", "net/smtp", "net/rpc",
	"github.com/jackc/pgx", "github.com/lib/pq",
}

// knownExceptions maps "enginePackage -> forbiddenImport" to a reason. Empty:
// the engine had no violations when this test was written.
var knownExceptions = map[string]string{}

// testSupportPackages are packages only tests of the engine and client sets
// may import. They move out with those sets, so a test using one still needs
// nothing of the server.
var testSupportPackages = []string{"testguard", "client/userstate/userstatetest"}

// testExternalOK are the standard-library paths the tests of the engine set
// may import although the engine itself may not: the git storage's tests serve
// a repository over HTTP.
var testExternalOK = []string{"net/http"}

type listed struct {
	ImportPath string
	Imports    []string
}

// importGraph is what each package under roots imports, from go list. With
// tests, it is also what their test files import: the in-package and the
// external test of a package are merged into the package, and the test binary
// ("p.test") too, so a test that reaches a server package shows as the package
// reaching it.
func importGraph(t *testing.T, roots []string, tests bool) map[string][]string {
	t.Helper()
	args := []string{"list", "-deps", "-json"}
	if tests {
		args = append(args, "-test")
	}
	for _, p := range roots {
		args = append(args, module+p)
	}
	cmd := exec.Command("go", args...)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	graph := map[string][]string{}
	dec := json.NewDecoder(&out)
	for dec.More() {
		var p listed
		if err := dec.Decode(&p); err != nil {
			t.Fatal(err)
		}
		key := plainPath(p.ImportPath)
		for _, imp := range p.Imports {
			graph[key] = append(graph[key], plainPath(imp))
		}
		if _, ok := graph[key]; !ok {
			graph[key] = nil
		}
	}
	return graph
}

// plainPath is an import path without go list's test decoration: the
// " [p.test]" of a package rebuilt for a test, the "_test" of an external test
// package and the ".test" of a test binary.
func plainPath(p string) string {
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[:i]
	}
	p = strings.TrimSuffix(p, ".test")
	return strings.TrimSuffix(p, "_test")
}

func TestEngineDoesNotImportServer(t *testing.T) { checkEngine(t, false) }

// The same for what the engine packages' tests import: a test file that
// reaches a server package would stop that package moving out with the engine.
func TestEngineTestsDoNotImportServer(t *testing.T) { checkEngine(t, true) }

func checkEngine(t *testing.T, tests bool) {
	readModule(t)
	graph := importGraph(t, enginePackages, tests)

	engine := map[string]bool{}
	for _, p := range enginePackages {
		engine[module+p] = true
	}
	if tests {
		for _, p := range testSupportPackages {
			engine[module+p] = true
		}
	}

	for _, root := range enginePackages {
		start := module + root
		// Breadth-first, so the reported chain is a shortest one.
		parent := map[string]string{start: ""}
		queue := []string{start}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, imp := range graph[cur] {
				if _, seen := parent[imp]; seen {
					continue
				}
				parent[imp] = cur
				if bad := violation(imp, engine); bad != "" && !(tests && testAllowed(imp)) {
					// Report the first hit and do not descend into it, so
					// its own imports do not add noise.
					if _, ok := knownExceptions[root+" -> "+imp]; ok {
						continue
					}
					t.Errorf("engine package %s reaches %s (%s):\n  %s",
						root, imp, bad, chain(parent, imp))
					continue
				}
				queue = append(queue, imp)
			}
		}
	}
}

// testAllowed says whether imp is one of testExternalOK or below one.
func testAllowed(imp string) bool {
	for _, p := range testExternalOK {
		if imp == p || strings.HasPrefix(imp, p+"/") {
			return true
		}
	}
	return false
}

// violation says why imp is not allowed under the engine, or "" if it is.
func violation(imp string, engine map[string]bool) string {
	if strings.HasPrefix(imp, module) {
		if !engine[imp] {
			return "a package of this module outside the allowed sets"
		}
		return ""
	}
	for _, f := range forbiddenExternal {
		if imp == f || strings.HasPrefix(imp, f+"/") {
			return "a server-side or database-server dependency"
		}
	}
	return ""
}

func chain(parent map[string]string, to string) string {
	var path []string
	for p := to; p != ""; p = parent[p] {
		path = append([]string{strings.TrimPrefix(p, module)}, path...)
	}
	return strings.Join(path, " -> ")
}

// clientPackages are the packages the client-only engine is built from above
// the engine set: the command, the HTTP layer of one person's spaces, the
// drafts, the statements of a person's own state and the file that keeps it,
// the import of Markdown, the web app (webui and its embedded build, webdist) and the command helpers.
// The server imports them too; they import nothing of the server. Keep in step
// with the design doc (overview.md §10, apps.md §5).
var clientPackages = []string{
	"cmd/petalbook-engine", "client/localapi", "client/userstate", "client/localstate", "client/drafts", "internal/importer", "client/webui", "internal/webdist", "client/cmdenv",
}

// clientForbiddenExternal are import paths the client set may not reach: the
// server (its module, which builds on Core), mail, RPC and server databases,
// and, so that what the server alone needs does not creep back in, its
// sign-in, SAML, passkey, JOSE, OAuth and MCP libraries. An entry matches
// itself and everything below it. net/http is allowed (the client set serves
// the web app); so is the embedded SQLite driver.
var clientForbiddenExternal = []string{
	"petalbook.app/server",
	"net/smtp", "net/rpc",
	"github.com/jackc/pgx", "github.com/lib/pq",
	"github.com/KazuhaHub/authcore", "github.com/crewjam/saml", "github.com/go-webauthn",
	"github.com/go-jose", "golang.org/x/oauth2", "github.com/modelcontextprotocol/go-sdk",
}

// TestClientDoesNotImportServer walks everything the packages of the engine set
// and the client set reach, whether or not the engine's command reaches them: a
// package of this module must be of one of those sets, and none of
// clientForbiddenExternal may be reached. Every package of clientPackages must
// be reached from the command, since the client set is what it is built from.
func TestClientDoesNotImportServer(t *testing.T) { checkClient(t, false) }

// The same for what the tests of the engine set and of the client set import,
// and the test-support packages, so that none of them needs the server to run
// once those packages have moved.
func TestClientTestsDoNotImportServer(t *testing.T) { checkClient(t, true) }

func checkClient(t *testing.T, tests bool) {
	readModule(t)
	const root = "cmd/petalbook-engine"
	roots := append(append([]string{root}, enginePackages...), clientPackages...)
	if tests {
		roots = append(roots, testSupportPackages...)
	}
	graph := importGraph(t, roots, tests)
	allowed := map[string]bool{}
	for _, p := range append(append([]string{}, enginePackages...), clientPackages...) {
		allowed[module+p] = true
	}
	if tests {
		for _, p := range testSupportPackages {
			allowed[module+p] = true
		}
	}
	parent := map[string]string{}
	var queue []string
	for _, r := range roots {
		if _, dup := parent[module+r]; !dup {
			parent[module+r] = ""
			queue = append(queue, module+r)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, imp := range graph[cur] {
			if _, seen := parent[imp]; seen {
				continue
			}
			parent[imp] = cur
			if bad := clientViolation(imp, allowed); bad != "" {
				if _, ok := knownExceptions[root+" -> "+imp]; ok {
					continue
				}
				t.Errorf("a package of the engine or client set, or a test of one, reaches %s (%s):\n  %s", imp, bad, chain(parent, imp))
				continue
			}
			queue = append(queue, imp)
		}
	}
	reached := map[string]bool{module + root: true}
	queue = []string{module + root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, imp := range graph[cur] {
			if !reached[imp] {
				reached[imp] = true
				queue = append(queue, imp)
			}
		}
	}
	for _, p := range clientPackages {
		if !reached[module+p] {
			t.Errorf("%s is listed as a client package, but %s does not reach it", p, root)
		}
	}
}

// clientViolation says why imp is not allowed under the engine and client sets, or
// "" if it is.
func clientViolation(imp string, allowed map[string]bool) string {
	if strings.HasPrefix(imp, module) {
		if !allowed[imp] {
			return "a package of this module outside the allowed sets"
		}
		return ""
	}
	for _, f := range clientForbiddenExternal {
		if imp == f || strings.HasPrefix(imp, f+"/") {
			return "a dependency only the server may have"
		}
	}
	return ""
}

// outsideTheSets are the packages of this module that belong to no set: this
// package (tests only), and the tools under scripts/, which are run by hand and
// built into nothing. spikes/ is not listed: go list does not see it (each
// spike is a module of its own or holds no Go package of this one).
var outsideTheSets = []string{"internal/boundary"}

const outsideTheSetsPrefix = "scripts/"

// TestEveryPackageIsInASet: every package of this module is of the engine set,
// the client set or the test-support packages, or listed in outsideTheSets, so
// a new package cannot sit outside the rules above.
func TestEveryPackageIsInASet(t *testing.T) {
	readModule(t)
	out, err := exec.Command("go", "list", module+"...").Output()
	if err != nil {
		t.Fatalf("go list %s...: %v", module, err)
	}
	known := map[string]bool{}
	for _, set := range [][]string{enginePackages, clientPackages, testSupportPackages, outsideTheSets} {
		for _, p := range set {
			known[p] = true
		}
	}
	for _, line := range strings.Fields(string(out)) {
		p := strings.TrimPrefix(line, module)
		if known[p] || strings.HasPrefix(p, outsideTheSetsPrefix) {
			continue
		}
		t.Errorf("%s is in no set: add it to enginePackages or clientPackages (or testSupportPackages), with the design doc", p)
	}
}

// The server's module is named in both sets' forbidden lists, so the rule is
// stated here and not only implied by go.mod (which does not require it): no
// package of Core, and no test of one, may import a package of the server.
func TestServerModuleIsForbidden(t *testing.T) {
	readModule(t)
	for _, imp := range []string{"petalbook.app/server", "petalbook.app/server/internal/store"} {
		if violation(imp, nil) == "" || testAllowed(imp) {
			t.Errorf("the engine set may import %s", imp)
		}
		if clientViolation(imp, nil) == "" {
			t.Errorf("the client set may import %s", imp)
		}
	}
}
