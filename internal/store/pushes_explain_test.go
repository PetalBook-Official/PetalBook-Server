package store_test

import (
	"strings"
	"testing"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A delivery is one indexed read: on SQLite the planner uses a partial index
// only when the statement says what the index covers (hook_id <> ”, repo_id <> 0).
func TestADeliveryIsServedByItsPartialIndex(t *testing.T) {
	t.Parallel()
	st := storetest.Open(t, "sqlite")
	for name, c := range map[string]struct {
		sql  string
		args []any
		want string
	}{
		"the hook of a delivery":  {store.PushByHookSQL, []any{"x"}, "remote_pushes_hook"},
		"the followers of a push": {store.AppFollowersSQL, []any{int64(7), "github", "main"}, "remotes_repo"},
	} {
		plan := explain(t, st, st.Q(), c.sql, c.args...)
		if !strings.Contains(plan, "USING INDEX "+c.want) && !strings.Contains(plan, "USING COVERING INDEX "+c.want) {
			t.Errorf("%s: the plan does not use %s:\n%s", name, c.want, plan)
		}
	}
}
