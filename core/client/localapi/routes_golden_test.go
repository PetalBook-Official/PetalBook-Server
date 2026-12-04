package localapi_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"petalbook.app/core/client/localapi"
)

// The engine's route table as LocalRoutes describes it, pinned in a golden
// file, so that a change to which routes the engine answers, or to what each
// asks of its caller, shows in review as a diff of it. The server keeps a
// golden of its own table and checks the engine's against it (its route-set
// test); this one makes the change visible in Core's own change. A deliberate
// change rewrites the file:
//
//	go test ./client/localapi -run TestLocalRoutesGolden -update-routes

var updateRoutes = flag.Bool("update-routes", false, "rewrite testdata/routes.json")

const routesGolden = "testdata/routes.json"

func TestLocalRoutesGolden(t *testing.T) {
	t.Parallel()
	// One route to a line, so a change to one shows as one line of the diff.
	routes := localapi.LocalRoutes()
	got := []byte("[\n")
	for i, r := range routes {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, b...)
		if i < len(routes)-1 {
			got = append(got, ',')
		}
		got = append(got, '\n')
	}
	got = append(got, "]\n"...)
	if *updateRoutes {
		if err := os.WriteFile(routesGolden, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(routesGolden)
	if err != nil {
		t.Fatalf("%v (write it with -update-routes)", err)
	}
	if bytes.Equal(got, want) {
		return
	}
	var was, now []localapi.LocalRoute
	if err := json.Unmarshal(want, &was); err != nil {
		t.Fatalf("%s: %v", routesGolden, err)
	}
	if err := json.Unmarshal(got, &now); err != nil {
		t.Fatal(err)
	}
	// Name the routes that differ, so the failure says more than "not equal".
	key := func(r localapi.LocalRoute) string { return r.Method + " " + r.Pattern }
	old := map[string]string{}
	for _, r := range was {
		b, _ := json.Marshal(r)
		old[key(r)] = string(b)
	}
	for _, r := range now {
		b, _ := json.Marshal(r)
		if prev, ok := old[key(r)]; !ok {
			t.Errorf("%s: a new route", key(r))
		} else if prev != string(b) {
			t.Errorf("%s:\nwas %s\nnow %s", key(r), prev, b)
		}
		delete(old, key(r))
	}
	for k := range old {
		t.Errorf("%s: in the golden file, but no route any more", k)
	}
	if !t.Failed() {
		t.Errorf("%s: the routes are the same but in another order", routesGolden)
	}
}
