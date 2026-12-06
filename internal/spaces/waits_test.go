package spaces

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"petalbook.app/server/internal/settings"
	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

// Milestone 3.5, part 3: the waits people see and the slowing of the reclaim
// they bring (docs/api.md, "Storage pressure", "Waits people see").

func (f *rm) opens(n, restores int) {
	for i := 0; i < n; i++ {
		f.m.wt.noteOpen(f.clk.Now(), "", i < restores)
	}
}

func TestAnOpenThatNeededARestoreIsCountedOnceWithItsWaitAndANormalOpenOncePerUse(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in := f.evictedFor("Cold", 40, seededRemote(t))
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		w := f.m.SiteWaits()
		if w.Opens != 1 || w.Restores != 1 || w.Share != 1 || w.Waits != 1 || w.P95 <= 0 || w.P95 > 30 {
			t.Fatalf("after an open that restored: %+v", w)
		}
		if tw := f.m.TenantWaits(store.DefaultTenantID); tw != w {
			t.Fatalf("the tenant's own: %+v, the site's %+v", tw, w)
		}
		if other := f.m.TenantWaits("TENOTHER01"); other.Opens != 0 {
			t.Fatalf("another tenant has opens: %+v", other)
		}
		// Requests of the same use are not opens.
		for i := 0; i < 5; i++ {
			h, err := f.m.Open(ctx, f.user, in.ID)
			if err != nil {
				t.Fatal(err)
			}
			h.Release()
		}
		if w := f.m.SiteWaits(); w.Opens != 1 {
			t.Fatalf("requests of one use counted as opens: %+v", w)
		}
		// After a pause, the next one is an open, and needed no restore.
		f.idle(time.Hour)
		h, err = f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		if w := f.m.SiteWaits(); w.Opens != 2 || w.Restores != 1 || w.Share != 0.5 {
			t.Fatalf("%+v", w)
		}
	})
}

func TestARestoreThatAPersonRetriesIsOneOpenAndOneWait(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st, func(o *Options) { o.RestoreWait = 50 * time.Millisecond })
		in := f.evictedFor("Cold", 40, seededRemote(t))
		release, entered := f.holdFetches()
		var re *RestoringError
		if _, err := f.m.Open(ctx, f.user, in.ID); !errors.As(err, &re) {
			t.Fatalf("the open should answer restoring: %v", err)
		}
		<-entered
		// The person asks again, and a second person with it.
		for i := 0; i < 3; i++ {
			if _, err := f.m.Open(ctx, f.user, in.ID); !errors.As(err, &re) {
				t.Fatalf("%v", err)
			}
		}
		if w := f.m.SiteWaits(); w.Opens != 1 || w.Restores != 1 || w.Waits != 0 {
			t.Fatalf("while it runs: %+v", w)
		}
		release()
		waitFor(t, func() bool { return f.m.SiteWaits().Waits == 1 })
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		if w := f.m.SiteWaits(); w.Opens != 1 || w.Restores != 1 || w.Waits != 1 {
			t.Fatalf("after it: %+v", w)
		}
	})
}

func TestAPrefetchIsNoOpenAndNoWaitUntilAPersonJoinsIt(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		in := f.evictedFor("Cold", 40, seededRemote(t))
		f.m.queuePrefetch(ctx, f.user.ID, f.clk.Now())
		f.m.pumpPrefetch()
		waitFor(t, func() bool {
			_, r := f.m.PrefetchQueued()
			return cacheOf(t, st, in.ID) != store.CacheEvicted && r == 0
		})
		if w := f.m.SiteWaits(); w.Opens != 0 || w.Waits != 0 {
			t.Fatalf("a prefetch counted: %+v", w)
		}
		// Opened afterwards: an open that needed no restore.
		h, err := f.m.Open(ctx, f.user, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
		if w := f.m.SiteWaits(); w.Opens != 1 || w.Restores != 0 {
			t.Fatalf("%+v", w)
		}
	})
}

func TestTheP95IsTheUpperBoundOfTheBucketOfTheNinetyFifthWait(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		if w := f.m.SiteWaits(); w.P95 != 0 || w.Waits != 0 {
			t.Fatalf("no waits: %+v", w)
		}
		for i := 0; i < 95; i++ {
			f.m.noteWaitAt("", 2*time.Second)
		}
		for i := 0; i < 5; i++ {
			f.m.noteWaitAt("", 40*time.Second)
		}
		// 95 of 100 are 2 seconds: the 95th is one of them.
		if w := f.m.SiteWaits(); w.Waits != 100 || w.P95 != 2 {
			t.Fatalf("%+v", w)
		}
		f.m.noteWaitAt("", 40*time.Second)
		// 95 of 101 is 2 seconds: the 96th wait is of 40 (the 45 second bucket).
		if w := f.m.SiteWaits(); w.P95 != 45 {
			t.Fatalf("%+v", w)
		}
		// Exactly the target is not above it: a wait of 30 is in the bucket whose bound is 30.
		g := f
		for i := 0; i < 30; i++ {
			g.m.noteWaitAt("TENONE0001", 30*time.Second)
		}
		if w := g.m.TenantWaits("TENONE0001"); w.P95 != 30 || waitsHigh(WaitsSummary{Waits: w.Waits, P95: w.P95}) {
			t.Fatalf("%+v", w)
		}
		// A wait of the longest bucket and beyond is reported as twice the last bound.
		for i := 0; i < 30; i++ {
			g.m.noteWaitAt("TENONE0001", time.Hour)
		}
		if w := g.m.TenantWaits("TENONE0001"); w.P95 != 600 {
			t.Fatalf("%+v", w)
		}
	})
}

func TestTheWindowIsThirtyDaysAndSlides(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.opens(10, 10) // day 0
		f.idle(20 * day)
		f.opens(30, 0) // day 20
		if w := f.m.SiteWaits(); w.Opens != 40 || w.Restores != 10 || w.Share != 0.25 {
			t.Fatalf("%+v", w)
		}
		f.idle(11 * day) // day 31: day 0 is out
		if w := f.m.SiteWaits(); w.Opens != 30 || w.Restores != 0 {
			t.Fatalf("%+v", w)
		}
		f.idle(30 * day)
		if w := f.m.SiteWaits(); w.Opens != 0 {
			t.Fatalf("%+v", w)
		}
		// A slot is used again by the day that follows by thirty: it starts empty.
		f.opens(3, 0)
		if w := f.m.SiteWaits(); w.Opens != 3 {
			t.Fatalf("%+v", w)
		}
	})
}

func TestTheWaitsSurviveARestartAndAClosedManager(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.opens(50, 7)
		f.m.wt.noteOpen(f.clk.Now(), "TENKEPT001", true)
		for i := 0; i < 10; i++ {
			f.m.noteWaitAt("TENKEPT001", 12*time.Second)
		}
		want, wantT := f.m.SiteWaits(), f.m.TenantWaits("TENKEPT001")
		// A round of the controller writes what changed.
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		recs, err := store.ListRecords(ctx, st.Q(), waitsRecord)
		if err != nil || len(recs) != 2 {
			t.Fatalf("records %v %v", recs, err)
		}
		m2 := f.open()
		m2.loadWaits(ctx)
		if got := m2.SiteWaits(); got != want {
			t.Fatalf("after a restart: %+v, was %+v", got, want)
		}
		if got := m2.TenantWaits("TENKEPT001"); got != wantT || got.Waits != 10 || got.P95 != 15 {
			t.Fatalf("the tenant's: %+v, was %+v", got, wantT)
		}
		// What is counted after the last round is written when the manager closes.
		f.opens(5, 0)
		if err := f.m.Close(); err != nil {
			t.Fatal(err)
		}
		m3 := f.open()
		m3.loadWaits(ctx)
		if got := m3.SiteWaits(); got.Opens != want.Opens+5 {
			t.Fatalf("what was counted after the last round is lost: %+v", got)
		}
		// Counted before the stored ones are read, they add up.
		m4 := f.open()
		m4.wt.noteOpen(f.clk.Now(), "", false)
		m4.loadWaits(ctx)
		if got := m4.SiteWaits(); got.Opens != want.Opens+6 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestASeriesWithNothingInTheWindowIsForgottenWithItsRecord(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.m.wt.noteOpen(f.clk.Now(), "TENGONE001", false)
		f.m.FlushWaits(ctx)
		if recs, _ := store.ListRecords(ctx, st.Q(), waitsRecord); len(recs) != 2 {
			t.Fatalf("%v", recs)
		}
		f.idle(31 * day)
		f.m.FlushWaits(ctx)
		if recs, _ := store.ListRecords(ctx, st.Q(), waitsRecord); len(recs) != 0 {
			t.Fatalf("%v", recs)
		}
		f.m.wt.mu.Lock()
		n := len(f.m.wt.series)
		f.m.wt.mu.Unlock()
		if n != 0 {
			t.Fatalf("%d series in memory", n)
		}
	})
}

// --- the slowing --------------------------------------------------------------------------

type alertLog struct {
	mu sync.Mutex
	l  []StorageAlert
}

func (a *alertLog) add(x StorageAlert) { a.mu.Lock(); a.l = append(a.l, x); a.mu.Unlock() }
func (a *alertLog) n() int             { a.mu.Lock(); defer a.mu.Unlock(); return len(a.l) }

func (f *rm) alerts() *alertLog {
	a := &alertLog{}
	f.m.SetSiteAlert(func(_ context.Context, x StorageAlert) { a.add(x) })
	return a
}

func TestRestoreWaitsSlowTheReclaimAfterAnHourAndEndWhenTheyFallBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		alerts := f.alerts()
		step := func() bool { return f.m.updateSlowed(ctx, f.clk.Now()) }
		f.opens(100, 10) // 10% needed a restore: over the 5% target
		if step() {
			t.Fatal("slowed at once")
		}
		f.idle(59 * time.Minute)
		if step() {
			t.Fatal("slowed before the hour")
		}
		f.idle(2 * time.Minute)
		if !step() || !f.m.Slowed() {
			t.Fatal("not slowed after an hour above the target")
		}
		rows := auditRows(t, st, "storage_waits_high")
		if len(rows) != 1 || rows[0]["slowed"] != true || rows[0]["restoreShare"] != 0.1 || rows[0]["p95"] != float64(0) {
			t.Fatalf("audit rows: %v", rows)
		}
		if alerts.n() != 1 || !alerts.l[0].Waits || alerts.l[0].RestoreShare != 0.1 {
			t.Fatalf("alerts: %+v", alerts.l)
		}
		// Measured again while it lasts: no new row, no new alert.
		f.idle(10 * time.Minute)
		if !step() || len(auditRows(t, st, "storage_waits_high")) != 1 || alerts.n() != 1 {
			t.Fatal("a measurement that changed nothing was written or alerted")
		}
		// The waits fall back (2000 more opens that needed nothing: 0.5%).
		f.opens(1900, 0)
		if step() || f.m.Slowed() {
			t.Fatal("still slowed with the waits back under the targets")
		}
		rows = auditRows(t, st, "storage_waits_high")
		if len(rows) != 2 || rows[1]["slowed"] != false {
			t.Fatalf("audit rows: %v", rows)
		}
		if alerts.n() != 1 {
			t.Fatal("the end of the slowing alerted")
		}
		// High again within the day: slowed after its hour, a row, but the site's administrators are not told twice in 24 hours.
		f.opens(200, 200)
		step()
		f.idle(61 * time.Minute)
		if !step() || len(auditRows(t, st, "storage_waits_high")) != 3 {
			t.Fatal("not slowed again")
		}
		if alerts.n() != 1 {
			t.Fatalf("told twice in a day: %d", alerts.n())
		}
		// And after the day they are told again.
		f.opens(20000, 0)
		if step() {
			t.Fatal("still slowed")
		}
		f.idle(25 * time.Hour)
		f.opens(5000, 5000)
		step()
		f.idle(61 * time.Minute)
		if !step() || alerts.n() != 2 {
			t.Fatalf("alerts %d", alerts.n())
		}
	})
}

func TestTheHourOfSlowedWaitsMustBeUnbroken(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		step := func() bool { return f.m.updateSlowed(ctx, f.clk.Now()) }
		f.opens(100, 10)
		step() // the hour begins
		f.idle(40 * time.Minute)
		f.opens(3000, 0) // under the target: a break
		if step() {
			t.Fatal("slowed")
		}
		f.idle(10 * time.Minute)
		f.opens(500, 500) // above it again: the hour begins afresh
		step()
		f.idle(55 * time.Minute) // an hour since the first measure, but 55 minutes since the break
		if step() {
			t.Fatal("the hour was not broken by the dip")
		}
		f.idle(6 * time.Minute)
		if !step() {
			t.Fatal("not slowed after an unbroken hour")
		}
	})
}

func TestTheP95AboveThirtySecondsSlowsToo(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		step := func() bool { return f.m.updateSlowed(ctx, f.clk.Now()) }
		f.opens(1000, 1) // a share of 0.1%: fine
		for i := 0; i < 100; i++ {
			f.m.noteWaitAt("", 31*time.Second)
		}
		step()
		f.idle(time.Hour)
		if !step() {
			t.Fatal("a p95 of 45 seconds did not slow")
		}
		rows := auditRows(t, st, "storage_waits_high")
		if len(rows) != 1 || rows[0]["p95"] != float64(45) {
			t.Fatalf("%v", rows)
		}
	})
}

func TestTooFewOpensOrWaitsSayNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f := remoteManager(t, st)
		f.opens(3, 2) // two of three: a new site
		for i := 0; i < 5; i++ {
			f.m.noteWaitAt("", 100*time.Second)
		}
		f.m.updateSlowed(ctx, f.clk.Now())
		f.idle(2 * time.Hour)
		if f.m.updateSlowed(ctx, f.clk.Now()) || len(auditRows(t, st, "storage_waits_high")) != 0 {
			t.Fatal("slowed by three opens")
		}
	})
}

func TestTheControllersRoundShowsTheSlowing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		f.opens(100, 50)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if p := f.m.Pressure(); p.Slowed {
			t.Fatal("slowed in the first round")
		}
		f.idle(time.Hour + time.Minute)
		if err := f.m.PressureRound(ctx); err != nil {
			t.Fatal(err)
		}
		if p := f.m.Pressure(); !p.Slowed {
			t.Fatal("the round does not say it is slowed")
		}
	})
}

func TestSlowingDoublesTheDaysAndStopsArchivingBelowTheHighBand(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		// Eviction: 30 days in the normal band, 60 when slowed.
		in, h := f.connected("Idle", seededRemote(t))
		h.Release()
		time.Sleep(50 * time.Millisecond)
		f.idle(40 * day)
		f.m.pr.slowed.Store(true)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, in.ID) == store.CacheEvicted {
			t.Fatal("evicted at 40 days with the days doubled to 60")
		}
		f.idle(25 * day)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, in.ID) != store.CacheEvicted {
			t.Fatal("not evicted at 65 days")
		}
		f.m.pr.slowed.Store(false)
		in2, h2 := f.connected("Idle2", seededRemote(t))
		h2.Release()
		time.Sleep(50 * time.Millisecond)
		f.idle(40 * day)
		if err := f.m.EvictRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, in2.ID) != store.CacheEvicted {
			t.Fatal("the control: not evicted at 40 days with 30")
		}
	})
}

func TestSlowingArchivesNothingBelowHighAndAtTwiceTheHighBandsDaysFromThere(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		f, _ := pressured(t, st, gib)
		if err := putSetting(f.m, settings.StorageAdvMinArchiveBytes, int64(0)); err != nil {
			t.Fatal(err)
		}
		cold := f.evictedFor("Cold", 0, seededRemote(t))
		f.idle(400 * day) // idle for more than the 180 days of the lower bands
		f.m.pr.slowed.Store(true)
		for _, b := range []Band{BandNormal, BandElevated} {
			f.setBand(b)
			if err := f.m.ArchiveRound(ctx); err != nil {
				t.Fatal(err)
			}
			if cacheOf(t, st, cold.ID) == store.CacheArchived {
				t.Fatalf("archived in the %s band while slowed", b)
			}
		}
		// The high band: 90 days doubled is 180, and the space has been idle for 400.
		f.setBand(BandHigh)
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, cold.ID) != store.CacheArchived {
			t.Fatal("not archived at 400 days in the high band")
		}
		// 100 days is past 90 but not past 180: not while slowed, yes after.
		mid := f.evictedFor("Mid", 100, seededRemote(t))
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, mid.ID) == store.CacheArchived {
			t.Fatal("archived at 100 days with the high band's 90 doubled")
		}
		f.m.pr.slowed.Store(false)
		if err := f.m.ArchiveRound(ctx); err != nil {
			t.Fatal(err)
		}
		if cacheOf(t, st, mid.ID) != store.CacheArchived {
			t.Fatal("the control: not archived at 100 days in the high band")
		}
	})
}
