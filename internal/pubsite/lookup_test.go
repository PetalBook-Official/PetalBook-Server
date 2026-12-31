package pubsite

import (
	"context"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/spaces"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A lookup that began before a takedown must not put the row it read back in the cache.
func TestALookupInFlightDoesNotRestoreAPreTakedownRow(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		if err := store.InsertSpace(ctx, st.Q(), store.DefaultTenantID, "S1", "S1", "", "", store.AttachmentsGit, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := store.PutPublish(ctx, st.Q(), "S1", "h", true); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		m, err := spaces.NewAccounts(spaces.Options{Store: st, DataDir: dir, Committer: "Svc <svc@example.test>"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		s := New(Options{Store: st, Settings: settings.Of(st), Spaces: m, DataDir: dir})
		s.afterQuery = func() {
			s.afterQuery = nil
			if _, err := s.Takedown(ctx, "S1", "A", "why", ""); err != nil {
				t.Error(err)
			}
		}
		s.siteOf(ctx, "h")
		if _, ok := s.siteOf(ctx, "h"); ok {
			t.Fatal("the pre-takedown row was served after the takedown")
		}
	})
}
