package api_test

import (
	"strconv"
	"strings"
	"sync"

	"petalbook.app/server/internal/auth"
)

// Usernames are made with a random number, which a test cannot write down. The
// fixture's accounts therefore get the ones their test names: a body that makes
// an account (or leads to one) may say "username", which the server does not
// read, and a person of a fake provider has their preferred_username. A test of
// the names themselves sets accOpts.realNames.
type testNames struct {
	mu    sync.Mutex
	names map[string]string // display name -> username
	idps  []*fakeIDP
	real  bool // from here on as the server makes them
}

// idpsByURL finds the fake provider a test adds by the address in its body.
var idpsByURL sync.Map

// noteBody reads the usernames a request's body asks for.
func (n *testNames) noteBody(method, path string, body any) {
	b, ok := body.(map[string]any)
	if !ok || method != "POST" {
		return
	}
	switch path {
	case "/api/setup", "/api/invites/accept", "/api/register", "/api/auth/email/signup":
		if u, ok := b["username"].(string); ok {
			name, _ := b["name"].(string)
			n.note(name, u)
		}
	}
	if o, ok := b["oidc"].(map[string]any); ok {
		if u, ok := o["issuer"].(string); ok {
			n.useIDP(u)
		}
	}
}

func (n *testNames) setReal() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.real = true
}

func (n *testNames) note(name, username string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.names == nil {
		n.names = map[string]string{}
	}
	n.names[strings.TrimSpace(name)] = username
}

func (n *testNames) useIDP(url string) {
	if f, ok := idpsByURL.Load(url); ok {
		n.mu.Lock()
		n.idps = append(n.idps, f.(*fakeIDP))
		n.mu.Unlock()
	}
}

// make is auth.Config.MakeUsername of a fixture.
func (n *testNames) make(name string, try int) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.real {
		return auth.MakeUsername(name, try)
	}
	base, ok := n.names[name]
	if name == "" {
		delete(n.names, name) // it was the last request's, and is nobody else's
	}
	for _, f := range n.idps {
		if ok {
			break
		}
		for _, c := range f.idp.Users {
			if v, _ := c["name"].(string); v != name {
				continue
			}
			if base, ok = c["preferred_username"].(string); ok {
				break
			}
		}
	}
	if !ok {
		base = name
	}
	base = testSlug(base)
	if try > 0 {
		suf := "-" + strconv.Itoa(try+1)
		base = base[:min(len(base), 32-len(suf))] + suf
	}
	return base
}

func testSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "._-")
	if len(out) < 2 {
		return "user"
	}
	return out[:min(len(out), 32)]
}
