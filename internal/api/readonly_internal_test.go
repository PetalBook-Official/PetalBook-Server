package api

import (
	"strings"
	"testing"
)

// Every route of a space that is not a read is classified, in one of the two
// sets and not both, and each entry of the sets is a route that exists: a new
// write is refused over a quota until someone has decided that it is not.
func TestEveryWriteRouteOfASpaceIsClassifiedForReadOnly(t *testing.T) {
	t.Parallel()
	exists := map[string]bool{}
	for _, rt := range routeTable {
		key := rt.method + " " + rt.pattern
		exists[key] = true
		if rt.access.kind != kindSpace || rt.method == "GET" || rt.method == "HEAD" {
			if refusedOverQuota[key] || allowedOverQuota[key] {
				t.Errorf("%s is in a set of the routes of a read only space and is not a write of a space", key)
			}
			continue
		}
		if refusedOverQuota[key] == allowedOverQuota[key] {
			t.Errorf("%s changes a space and is %s", key, map[bool]string{true: "in both sets of read only", false: "in neither set of read only"}[refusedOverQuota[key]])
		}
	}
	for _, set := range []map[string]bool{refusedOverQuota, allowedOverQuota} {
		for key := range set {
			if !exists[key] {
				t.Errorf("%s is classified for read only and is no route", key)
			}
		}
	}
	// What is allowed adds nothing to the bytes of the space: none of these
	// is a page, a header, a folder or an attachment written.
	for key := range allowedOverQuota {
		for _, w := range []string{"/pages/batch", "/import", "/pages/{id}/assets", "/commit", "/folders/move"} {
			if strings.HasSuffix(key, w) {
				t.Errorf("%s adds to a space and is allowed while it is read only", key)
			}
		}
	}
}
