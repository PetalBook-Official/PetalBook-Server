package api

import "testing"

// Every confirmed action names its single twin, and every twin is a route: a bulk action asks for a fresh session
// exactly when its twin does (bulkHighRisk), so the two cannot drift apart.
func TestEveryConfirmedActionHasASingleTwin(t *testing.T) {
	t.Parallel()
	routes := map[string]bool{}
	for _, r := range routeTable {
		routes[r.method+" "+r.pattern] = true
	}
	for action := range confirmActions {
		twin, ok := bulkTwins[action]
		if !ok {
			t.Errorf("%s: no single twin in bulkTwins", action)
			continue
		}
		if !routes[twin] {
			t.Errorf("%s: its twin %q is not a route", action, twin)
		}
	}
	for action := range bulkTwins {
		if _, ok := confirmActions[action]; !ok {
			t.Errorf("%s: a twin of no confirmed action", action)
		}
	}
	for _, action := range []string{"delete_users", "disable_users", "enable_users", "set_emergency"} {
		if !bulkHighRisk(action) {
			t.Errorf("%s does not ask, and its twin does", action)
		}
	}
}
