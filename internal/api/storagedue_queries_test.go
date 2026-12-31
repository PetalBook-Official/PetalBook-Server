package api_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// The lists of spaces ask the database as often for many spaces as for a few,
// also while the spaces are asked for repositories.
func TestTheListsOfSpacesDoNotAskOncePerSpace(t *testing.T) {
	t.Parallel()
	eachAccounts(t, pubOpts(), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		root.putSetting("quota.spacesPerPerson", 100).want(t, 200, "")
		paths := []string{"/api/spaces", "/api/meta", "/api/session", "/api/admin/spaces?limit=100", "/api/account/storage/spaces", "/api/account/usage/spaces"}
		made := 1 // the personal space
		grow := func(to int) {
			t.Helper()
			for ; made < to; made++ {
				root.do("POST", "/api/spaces", map[string]any{"name": fmt.Sprint("S", made)}).want(t, 201, "")
			}
		}
		count := func(path string) map[string]int {
			t.Helper()
			root.do("GET", path, nil).want(t, 200, "") // the caches are warm
			var mu sync.Mutex
			seen := map[string]int{}
			a.st.ObserveQueries(func(q string) {
				mu.Lock()
				defer mu.Unlock()
				seen[strings.Join(strings.Fields(q), " ")]++
			})
			defer a.st.ObserveQueries(nil)
			root.do("GET", path, nil).want(t, 200, "")
			a.st.ObserveQueries(nil)
			return seen
		}
		askRepositories(t, a, "all", 30)
		few := map[string]map[string]int{}
		grow(3)
		for _, p := range paths {
			few[p] = count(p)
		}
		grow(60)
		// A statement of many spaces at once runs once; none runs more often for more spaces.
		for _, p := range paths {
			for q, n := range count(p) {
				if n > max(few[p][q], 1) {
					t.Errorf("%s: %d times for 3 spaces, %d for 60: %.200s", p, few[p][q], n, q)
				}
			}
		}
	})
}
