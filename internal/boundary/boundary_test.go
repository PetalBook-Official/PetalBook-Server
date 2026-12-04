// Package boundary pins the engine/server import boundary described in
// docs/design/overview.md ("The boundary between the engine and the server"),
// and the client set above the engine that the client-only engine
// (cmd/petalbook-engine) is built from. It holds only these tests.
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
	"internal/space", "internal/gitstore", "internal/index", "internal/page",
	"internal/links",
	// Leaf helpers the engine uses; they carry no server concept either.
	"internal/langtag", "internal/sentence", "internal/icons", "internal/yamlfile",
}

// forbiddenExternal are import paths the engine may not reach: the server side
// of HTTP, mail, and server databases. An entry matches itself and everything
// below it. The embedded SQLite driver is allowed, since the index is a local
// SQLite file.
var forbiddenExternal = []string{
	"net/http", "net/smtp", "net/rpc",
	"github.com/jackc/pgx", "github.com/lib/pq",
}

// knownExceptions maps "enginePackage -> forbiddenImport" to a reason. Empty:
// the engine had no violations when this test was written.
var knownExceptions = map[string]string{}

type listed struct {
	ImportPath string
	Imports    []string
}

// importGraph is what each package under roots imports, from go list.
func importGraph(t *testing.T, roots []string) map[string][]string {
	t.Helper()
	args := []string{"list", "-deps", "-json"}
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
		graph[p.ImportPath] = p.Imports
	}
	return graph
}

func TestEngineDoesNotImportServer(t *testing.T) {
	readModule(t)
	graph := importGraph(t, enginePackages)

	engine := map[string]bool{}
	for _, p := range enginePackages {
		engine[module+p] = true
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
				if bad := violation(imp, engine); bad != "" {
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

// violation says why imp is not allowed under the engine, or "" if it is.
func violation(imp string, engine map[string]bool) string {
	if strings.HasPrefix(imp, module) {
		if !engine[imp] {
			return "a server-only package of this module"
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
// the import of Markdown, the web app and the command helpers.
// The server imports them too; they import nothing of the server. Keep in step
// with the design doc (overview.md §10, apps.md §5).
var clientPackages = []string{
	"cmd/petalbook-engine", "internal/localapi", "internal/userstate", "internal/localstate", "internal/drafts", "internal/importer", "internal/webui", "internal/cmdenv",
}

// clientForbiddenExternal are import paths the client set may not reach: mail,
// RPC and server databases, and, so that what the server alone needs does not
// creep back in, its sign-in, SAML, passkey, JOSE, OAuth and MCP libraries. An
// entry matches itself and everything below it. net/http is allowed (the
// client set serves the web app); so is the embedded SQLite driver.
var clientForbiddenExternal = []string{
	"net/smtp", "net/rpc",
	"github.com/jackc/pgx", "github.com/lib/pq",
	"github.com/KazuhaHub/authcore", "github.com/crewjam/saml", "github.com/go-webauthn",
	"github.com/go-jose", "golang.org/x/oauth2", "github.com/modelcontextprotocol/go-sdk",
}

// TestClientDoesNotImportServer walks everything the engine's command reaches:
// a package of this module must be of the engine set or the client set, and
// none of clientForbiddenExternal may be reached. Every package of
// clientPackages must be reached, so the list cannot hold one that is gone.
func TestClientDoesNotImportServer(t *testing.T) {
	readModule(t)
	const root = "cmd/petalbook-engine"
	graph := importGraph(t, []string{root})
	allowed := map[string]bool{}
	for _, p := range append(append([]string{}, enginePackages...), clientPackages...) {
		allowed[module+p] = true
	}
	start := module + root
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
			if bad := clientViolation(imp, allowed); bad != "" {
				if _, ok := knownExceptions[root+" -> "+imp]; ok {
					continue
				}
				t.Errorf("the engine's command reaches %s (%s):\n  %s", imp, bad, chain(parent, imp))
				continue
			}
			queue = append(queue, imp)
		}
	}
	for _, p := range clientPackages {
		if _, ok := parent[module+p]; !ok {
			t.Errorf("%s is listed as a client package, but %s does not reach it", p, root)
		}
	}
}

// clientViolation says why imp is not allowed under the engine's command, or
// "" if it is.
func clientViolation(imp string, allowed map[string]bool) string {
	if strings.HasPrefix(imp, module) {
		if !allowed[imp] {
			return "a server-only package of this module"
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
