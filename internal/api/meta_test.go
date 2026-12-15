package api_test

import (
	"slices"
	"sort"
	"strings"
	"testing"
)

// GET /api/meta tells the build version to a site administrator only: a visitor
// and every other account get no `version` field at all (it is not sent empty),
// and still get the limits and their spaces.
func TestMetaVersionIsForSiteAdmins(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		member := a.addUser("tang", pw, "member")
		viewer := a.addUser("wen", pw, "viewer")
		visitor := a.newClient("")

		r := admin.do("GET", "/api/meta", nil).want(t, 200, "")
		if r.body["version"] != "test-1" {
			t.Fatalf("a site administrator is told the version: %s", r.raw)
		}
		// Whatever else the answer carries is the same for all: only `version` differs.
		keys := func(m map[string]any) []string {
			var ks []string
			for k := range m {
				if k != "version" {
					ks = append(ks, k)
				}
			}
			sort.Strings(ks)
			return ks
		}
		want := keys(r.body)
		for name, c := range map[string]*client{"visitor": visitor, "member": member, "viewer": viewer} {
			r := c.do("GET", "/api/meta", nil).want(t, 200, "")
			if _, has := r.body["version"]; has || strings.Contains(r.raw, "test-1") || strings.Contains(r.raw, "version") {
				t.Errorf("%s is told the version: %s", name, r.raw)
			}
			if got := keys(r.body); !slices.Equal(got, want) {
				t.Errorf("%s: keys %v, an administrator has %v", name, got, want)
			}
		}
	})
}
