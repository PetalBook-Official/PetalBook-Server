package api

import "testing"

func TestEditRoutesNameRealRoutes(t *testing.T) {
	t.Parallel()
	known := map[string]bool{}
	for _, rt := range routeTable {
		known[rt.method+" "+rt.pattern] = true
	}
	for k := range editRoutes {
		if !known[k] {
			t.Errorf("edit route %q is not a route", k)
		}
	}
	for _, k := range []string{"PUT /api/spaces/{space}/pages/{id}/draft", "DELETE /api/spaces/{space}/pages/{id}/draft", "PUT /api/spaces/{space}/views"} {
		if editRoutes[k] {
			t.Errorf("%s is counted as a change saved", k)
		}
	}
}
