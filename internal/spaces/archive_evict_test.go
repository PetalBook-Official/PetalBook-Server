package spaces

import (
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// A tenant's own, fewer evict days apply to its spaces, and an exempt space is
// never evicted by the controller.
func TestATenantsEvictDaysApplyToTheEvictionToo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		now := f.clk.Now()
		const ten = "TENEVICT01"
		if err := st.CreateTenant(ctx, store.Tenant{ID: ten, Slug: "evictions", Name: "Evictions", Created: now, Updated: now}); err != nil {
			t.Fatal(err)
		}
		f.m.Storage()
		if err := settings.Of(st).SetTenant(ctx, ten, settings.StorageEvictDays, settings.Change{HasValue: true, Value: int64(10)}); err != nil {
			t.Fatal(err)
		}
		mine, mh := f.connected("Mine", seededRemote(t))
		mh.Release()
		theirs, th := f.connected("Theirs", seededRemote(t))
		th.Release()
		exempt, eh := f.connected("Exempt", seededRemote(t))
		eh.Release()
		time.Sleep(100 * time.Millisecond)
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET tenant_id = ? WHERE id = ?`, ten, mine.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Q().Exec(ctx, `UPDATE spaces SET exempt = 1 WHERE id = ?`, exempt.ID); err != nil {
			t.Fatal(err)
		}
		f.idle(12 * 24 * time.Hour) // past the tenant's 10 days, short of the site's 30
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if exists(f.root(mine.ID)) {
			t.Error("a space of a tenant with 10 evict days, idle for 12, was kept")
		}
		if !exists(f.root(theirs.ID)) {
			t.Error("a space idle for 12 days was evicted with the site's 30")
		}
		f.idle(60 * 24 * time.Hour)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if !exists(f.root(exempt.ID)) {
			t.Error("an exempt space was evicted")
		}
		if exists(f.root(theirs.ID)) {
			t.Error("a space idle for 72 days was kept")
		}
	})
}
