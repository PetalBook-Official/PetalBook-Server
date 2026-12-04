package api

import (
	"testing"

	"petalbook.app/server/internal/localapi"
)

// The engine refuses a token on a route as the server's rule says
// (tokenAllowed): it has no tokens, so the only question is which refusal.
func TestEngineRoutesTakeTokensAsTheServerDoes(t *testing.T) {
	t.Parallel()
	routes := map[string]route{}
	for _, rt := range routeTable {
		routes[rt.method+" "+rt.pattern] = rt
	}
	for _, r := range localapi.LocalRoutes() {
		k := r.Method + " " + r.Pattern
		rt, ok := routes[k]
		if !ok {
			t.Errorf("%s: the server has no such route", k)
			continue
		}
		if tokenAllowed(rt) != r.Token {
			t.Errorf("%s: the engine says a token may use it: %v; the server: %v", k, r.Token, tokenAllowed(rt))
		}
	}
}
