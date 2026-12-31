package api_test

import (
	"slices"
	"testing"

	"petalbook.app/core/client/localapi"
	"petalbook.app/server/internal/api"
)

// The routes localapi serves are exactly the routes the server serves in
// single-user mode: every one of them is a route of the server's table that is
// not for accounts mode, and every such route is one of them. A route that
// moves into localapi, or is added to single-user mode, changes both lists
// together or this fails.
func TestEngineServesExactlyTheSingleUserRoutes(t *testing.T) {
	t.Parallel()
	var want, got []string
	for _, r := range api.Routes() {
		if !r.AccountsOnly && !r.Device { // a device's need a token, which the engine has none of
			want = append(want, r.Method+" "+r.Pattern)
		}
	}
	for _, r := range localapi.LocalRoutes() {
		if !r.Absent {
			got = append(got, r.Method+" "+r.Pattern)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	for _, k := range want {
		if !slices.Contains(got, k) {
			t.Errorf("%s: the single-user server answers it, the engine does not", k)
		}
	}
	for _, k := range got {
		if !slices.Contains(want, k) {
			t.Errorf("%s: the engine answers it, the single-user server does not", k)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the engine has %d routes, the single-user server %d", len(got), len(want))
	}
}
