package api_test

import "testing"

// What the cap reserved for repositories that were never made is given back: a
// GitHub that fails before any repository does not spend the hour's burst.
func TestTheCapIsRefundedForRepositoriesThatWereNeverMade(t *testing.T) {
	t.Parallel()
	eachAccounts(t, ghOpts, func(t *testing.T, a *acc) {
		f, _ := targetFx(t, a, "")
		f.root.do("PUT", "/api/admin/settings/storage.target.createsPerHour", map[string]any{"value": 5}).want(t, 200, "")
		a.fake.Set(func() { a.fake.FailCreate = func(owner, name string) int { return 500 } })
		for range 4 { // 4 times the two it asks for is more than the burst of 5
			mkAtTarget(f.memB, "Down").want(t, 502, "storage_target_error")
		}
		a.fake.Set(func() { a.fake.FailCreate = nil })
		mkAtTarget(f.memB, "Up").want(t, 201, "")
		mkAtTarget(f.memB, "Up2").want(t, 201, "")
	})
}
